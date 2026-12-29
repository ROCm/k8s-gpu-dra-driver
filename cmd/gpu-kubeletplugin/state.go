/*
 * Copyright 2023 The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the \"License\");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an \"AS IS\" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	configapi "github.com/ROCm/k8s-gpu-dra-driver/api/amd.com/resource/gpu/v1alpha1"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/kmm"
	"golang.org/x/sys/unix"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	klog "k8s.io/klog/v2"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	checkpointerrors "k8s.io/kubernetes/pkg/kubelet/checkpointmanager/errors"

	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

type PreparedDevices []*PreparedDevice
type PreparedClaims map[string]PreparedDevices
type PerDeviceCDIContainerEdits map[string]*cdiapi.ContainerEdits

type OpaqueDeviceConfig struct {
	Requests []string
	Config   runtime.Object
}

type PreparedDevice struct {
	drapbv1.Device
	ContainerEdits *cdiapi.ContainerEdits

	// PartitionSlot is the partition slot this share was assigned on its GPU, for
	// synthetic-partition devices. nil for regular GPU and VFIO devices. It is
	// persisted so Unprepare rebuilds the same CDI device name that Prepare wrote.
	PartitionSlot *int `json:"partitionSlot,omitempty"`

	// ShareKey identifies the allocation share this device represents (see
	// ShareKey). Persisted so Unprepare releases the exact slot that was reserved.
	ShareKey string `json:"shareKey,omitempty"`

	// BootID is the node boot this device was prepared in. Its device numbers,
	// VFIO binding, and partition mode do not outlive that boot.
	BootID string `json:"bootID,omitempty"`

	// Identity is the device the name referred to when it was prepared (see
	// AllocatableDevice.Identity).
	Identity string `json:"identity,omitempty"`

	// GPUShareID is the allocation's ShareID when it holds part of a shared full
	// GPU's memory (see isGPUShare), and empty when it holds the device alone.
	// Persisted so a later claim can tell a share from exclusive use.
	GPUShareID string `json:"gpuShareID,omitempty"`
}

func (pds PreparedDevices) GetDevices() []*drapbv1.Device {
	var devices []*drapbv1.Device
	for _, pd := range pds {
		devices = append(devices, &pd.Device)
	}
	return devices
}

type DeviceState struct {
	sync.Mutex
	cdi                *CDIHandler
	allocatable        AllocatableDevices
	checkpointManager  checkpointmanager.CheckpointManager
	vfioManager        *VfioPciManager
	vfioConversions    map[string]map[string]*AmdGpuInfo // claimUID -> device -> original GPU; see vfio_conversions.go
	partitionState     *PartitionState
	driver             *driver // back-reference for re-publishing resources
	syntheticPartition bool    // whether synthetic-partition mode is enabled
	nodeName           string  // this node's name, matched against allocation results' Pool
	bootID             string  // the running boot's /proc/sys/kernel/random/boot_id
}

func NewDeviceState(config *Config) (*DeviceState, error) {
	autoPartition := featuregates.Enabled(featuregates.AutoPartition)
	// Read the marker before discovery: sysfs and SMI may both be unavailable
	// if the plugin restarted while KMM was replacing the driver.
	checkpointManager, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
	if err != nil {
		return nil, fmt.Errorf("unable to create checkpoint manager: %v", err)
	}
	checkpoint := newCheckpoint()
	checkpointErr := checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, checkpoint)
	var recovered *Checkpoint
	if checkpointErr == nil {
		recovered = checkpoint
	}

	allocatable, gpuPCIAddresses, partitionableGPUs, err := discoverStartupDevices(autoPartition, recovered, checkpointManager)
	if err != nil {
		return nil, fmt.Errorf("error enumerating devices: %v", err)
	}

	cdi, err := NewCDIHandler(config)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %v", err)
	}

	err = cdi.CreateCommonSpecFile()
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for common edits: %v", err)
	}

	var vfioMgr *VfioPciManager
	if featuregates.Enabled(featuregates.VFIOPassthrough) {
		var err2 error
		vfioMgr, err2 = NewVfioPciManager()
		if err2 != nil {
			klog.Warningf("VFIO manager initialization failed (VFIO passthrough unavailable): %v", err2)
			vfioMgr = nil
			for name, dev := range allocatable {
				if dev.Type() == consts.VfioDeviceType {
					delete(allocatable, name)
				}
			}
		}
	}

	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, fmt.Errorf("unable to read boot ID: %v", err)
	}

	state := &DeviceState{
		cdi:                cdi,
		allocatable:        allocatable,
		vfioManager:        vfioMgr,
		checkpointManager:  checkpointManager,
		syntheticPartition: autoPartition,
		nodeName:           config.flags.nodeName,
		bootID:             strings.TrimSpace(string(bootID)),
	}

	// Set up partition state for synthetic-partition mode
	if autoPartition {
		kmmEnabled := kmm.IsDriverEnabled()
		var recoverer *kmm.Recoverer
		if kmmEnabled {
			if config.dynamicClient != nil {
				recoverer = kmm.NewRecoverer(config.dynamicClient, config.flags.nodeName)
			} else {
				klog.Warningf("KMM driver enabled but no dynamic client available; KMM reload recovery will fail")
			}
		}
		state.partitionState = NewPartitionState(gpuPCIAddresses, partitionableGPUs, allocatable, kmmEnabled, recoverer)
	}

	if errors.Is(checkpointErr, checkpointerrors.ErrCheckpointNotFound) {
		if err := checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
			return nil, fmt.Errorf("unable to sync to checkpoint: %v", err)
		}
		return state, nil
	}
	if checkpointErr != nil {
		klog.Warningf("Failed to read checkpoint for state recovery: %v", checkpointErr)
		return state, nil
	}

	// Recover partition state from checkpoint if synthetic-partition is enabled
	if autoPartition && state.partitionState != nil {
		state.partitionState.RecoverFromCheckpoint(
			checkpoint.V1.ActiveMemoryMode,
			checkpoint.V1.GPUComputeModes,
			checkpoint.V1.MemoryReload,
			checkpoint.V1.PreparedClaims,
			checkpoint.V1.AssignedSlots,
		)
	}
	changed := state.recoverVfioConversions(checkpoint.V1.VfioConversions)
	if changed {
		state.saveVfioConversions(checkpoint)
	}
	if state.recordCurrentBoot(checkpoint.V1.PreparedClaims) {
		changed = true
	}
	if changed {
		if err := state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
			klog.Warningf("Failed to update the checkpoint after recovery: %v", err)
		}
	}
	return state, nil
}

func (s *DeviceState) Prepare(claim *resourceapi.ResourceClaim) (_ []*drapbv1.Device, err error) {
	s.Lock()
	defer s.Unlock()

	claimUID := string(claim.UID)

	checkpoint := newCheckpoint()
	if err := s.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync from checkpoint: %v", err)
	}
	preparedClaims := checkpoint.V1.PreparedClaims

	// An expired reload may leave a reserved GPU absent. Reject the whole
	// Prepare before returning cached CDI devices or rolling back other shares.
	if s.partitionState != nil && len(checkpoint.V1.GPUPCIAddresses) > 0 && claim.Status.Allocation != nil {
		for _, result := range claim.Status.Allocation.Devices.Results {
			if result.Driver != consts.DriverName || result.Pool != s.nodeName {
				continue
			}
			idx, _, _, err := parseSyntheticPartitionDeviceName(result.Device)
			addr := checkpoint.V1.GPUPCIAddresses[idx]
			if err == nil && addr != "" && s.partitionState.gpuPCIAddresses[idx] != addr {
				return nil, fmt.Errorf("reserved GPU %d (%s) is unavailable", idx, addr)
			}
		}
	}

	if prepared := preparedClaims[claimUID]; prepared != nil {
		thisBoot, err := s.preparedThisBoot(claimUID, prepared)
		if err != nil {
			return nil, fmt.Errorf("unable to check CDI spec file for claim: %v", err)
		}
		if thisBoot {
			return s.restoreClaimSpecFile(claimUID, prepared)
		}
		// The checkpoint outlives a reboot but the prepared state does not:
		// prepare the claim again from the devices as they are now.
		for _, device := range prepared {
			current := ""
			if allocDev := s.allocatable[device.DeviceName]; allocDev != nil {
				current = allocDev.Identity()
			}
			if device.Identity != "" && current != device.Identity {
				return nil, fmt.Errorf("device %s of claim %s was %s before the node rebooted, and is now %q", device.DeviceName, claimUID, device.Identity, current)
			}
		}
		klog.Infof("Claim %s was prepared before the node rebooted; preparing it again", claimUID)
	}

	if err := s.validateNoOverlappingPreparedDevices(claim, preparedClaims); err != nil {
		return nil, err
	}

	// A failed Prepare may leave devices it converted to VFIO but could not
	// rebind; persist those records so a restart can still return them.
	defer func() {
		if err != nil {
			s.persistVfioConversionsAfterFailure(checkpoint, claimUID)
		}
	}()

	// Finish returning any devices an earlier, failed Prepare of this claim
	// left on vfio-pci before converting anything again.
	if err := s.releaseStrandedVfio(claimUID); err != nil {
		return nil, fmt.Errorf("devices from a previous failed prepare of claim %s are still bound to vfio-pci: %w", claimUID, err)
	}

	// If synthetic-partition mode is enabled, set up partitions in two phases so
	// that memory-mode conflict taints are published to the API server BEFORE the
	// slow hardware reconfiguration (driver reload) runs. This lets the scheduler
	// and taint-eviction controller react during the reload window instead of
	// after it. On any failure we roll back the in-memory reservation (and taints)
	// and fail the Prepare; the kubelet re-drives it and ApplyPartition reconciles
	// against sysfs idempotently.
	// Populated inside the synthetic-partition branch below and consulted by every
	// error path from here to the end of Prepare, so that a failure after a
	// successful reservation always rolls the reservation back rather than
	// leaking it (see partitionShares' use after prepareDevices/CreateClaimSpecFile/
	// CreateCheckpoint below).
	var partitionShares []PartitionShare
	if s.syntheticPartition && s.partitionState != nil && claim.Status.Allocation != nil {
		// The partition shares for this claim are derivable from the allocation
		// results on every call, so we rebuild the list each time Prepare is
		// re-driven (kubelet retries it while an async memory reload converges).
		// One entry per result, not per device: a claim may hold several shares of
		// the same device, each of which needs its own partition slot.
		partitionShares = partitionSharesForClaim(claim, s.allocatable, s.nodeName)

		// Phase 1: reserve modes and stamp taints (fast, in-memory only). This is
		// idempotent per claim: on a retry the claim is already reserved, so counts
		// are not re-incremented and taintsChanged is false.
		taintsChanged, err := s.partitionState.ReserveClaim(claimUID, partitionShares)
		if err != nil {
			return nil, fmt.Errorf("error reserving partition for claim %s: %v", claimUID, err)
		}

		// Phase 1.5: publish taints before the slow apply. If this fails we have no
		// scheduler-visible protection for the reload window, so roll back and fail.
		if taintsChanged && s.driver != nil {
			if err := s.driver.republishResources(context.TODO()); err != nil {
				s.rollbackPartitions(claimUID, partitionShares)
				return nil, fmt.Errorf("failed to publish partition taints before apply: %v", err)
			}
		}

		// Phase 2: apply the hardware partition (slow: compute set + memory reload).
		// Applying is per physical device, so shares of the same device collapse to
		// a single apply; ApplyPartition is idempotent against sysfs regardless.
		for _, deviceName := range uniqueShareDevices(partitionShares) {
			if err := s.partitionState.ApplyPartition(deviceName); err != nil {
				// On a KMM node the reload is asynchronous: ApplyPartition reports
				// errReloadInProgress until sysfs converges. This is NOT a failure —
				// keep the reservation and taints, persist the in-flight reload marker
				// so a restart resumes polling, and return a retryable error so the
				// kubelet re-drives Prepare (which re-enters ApplyPartition to poll).
				if IsReloadInProgress(err) {
					s.savePartitionCheckpoint(checkpoint)
					s.saveVfioConversions(checkpoint)
					if cperr := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); cperr != nil {
						klog.Warningf("failed to checkpoint in-flight KMM reload marker: %v", cperr)
					}
					return nil, fmt.Errorf("partition apply for device %s pending: %w", deviceName, err)
				}
				s.rollbackPartitions(claimUID, partitionShares)
				return nil, fmt.Errorf("error applying partition for device %s: %v", deviceName, err)
			}
		}
	}

	preparedDevices, err := s.prepareDevicesWithCheckpoint(claim, checkpoint)
	if err != nil {
		if s.syntheticPartition && s.partitionState != nil {
			s.rollbackPartitions(claimUID, partitionShares)
		}
		return nil, fmt.Errorf("prepare failed: %v", err)
	}

	if err = s.cdi.CreateClaimSpecFile(claimUID, preparedDevices); err != nil {
		err = fmt.Errorf("unable to create CDI spec file for claim: %v", err)
		if rbErr := s.releaseClaimVfio(claimUID, preparedDeviceNames(preparedDevices)); rbErr != nil {
			err = errors.Join(err, fmt.Errorf("VFIO rollback incomplete: %w", rbErr))
		}
		if s.syntheticPartition && s.partitionState != nil {
			s.rollbackPartitions(claimUID, partitionShares)
		}
		return nil, err
	}

	preparedClaims[claimUID] = preparedDevices

	// Save partition state to checkpoint if synthetic-partition mode is enabled
	s.savePartitionCheckpoint(checkpoint)
	s.saveVfioConversions(checkpoint)

	if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		// The CDI spec file was already written for this claim; without deleting it
		// here, a claim we're about to roll back (and which kubelet will not learn
		// succeeded) would leave an orphaned spec no Unprepare call is coming to clean up.
		if delErr := s.cdi.DeleteClaimSpecFile(claimUID); delErr != nil {
			klog.Warningf("failed to delete orphaned CDI spec file for claim %s after checkpoint failure: %v", claimUID, delErr)
		}
		err = fmt.Errorf("unable to sync to checkpoint: %v", err)
		if rbErr := s.releaseClaimVfio(claimUID, preparedDeviceNames(preparedDevices)); rbErr != nil {
			err = errors.Join(err, fmt.Errorf("VFIO rollback incomplete: %w", rbErr))
		}
		if s.syntheticPartition && s.partitionState != nil {
			s.rollbackPartitions(claimUID, partitionShares)
		}
		return nil, err
	}

	// Note: memory-mode conflict taints were already published in Phase 1.5 above,
	// before the hardware apply, so no re-publish is needed here.

	return preparedClaims[claimUID].GetDevices(), nil
}

// preparedThisBoot reports whether a checkpointed claim was prepared in the
// running boot. Claims checkpointed before boot IDs were recorded count as this
// boot while their CDI spec, which lives on tmpfs, is still on disk.
func (s *DeviceState) preparedThisBoot(claimUID string, devices PreparedDevices) (bool, error) {
	for _, device := range devices {
		if device.BootID != "" {
			return device.BootID == s.bootID, nil
		}
	}
	return s.cdi.ClaimSpecFileExists(claimUID)
}

// recordCurrentBoot fills in the boot ID and identity of claims checkpointed
// by a driver that didn't record them, when their CDI spec shows they were
// prepared in this boot, so their device names haven't moved. A later reboot
// then checks them like any other claim. It reports whether any claim changed.
func (s *DeviceState) recordCurrentBoot(claims PreparedClaims) bool {
	changed := false
	for claimUID, devices := range claims {
		if len(devices) == 0 || slices.ContainsFunc(devices, func(d *PreparedDevice) bool { return d.BootID != "" }) {
			continue
		}
		thisBoot, err := s.cdi.ClaimSpecFileExists(claimUID)
		if err != nil {
			klog.Warningf("Unable to check the CDI spec file of claim %s: %v", claimUID, err)
			continue
		}
		if !thisBoot {
			continue
		}
		for _, device := range devices {
			device.BootID = s.bootID
			if allocDev := s.allocatable[device.DeviceName]; allocDev != nil {
				device.Identity = allocDev.Identity()
			}
		}
		changed = true
	}
	return changed
}

// restoreClaimSpecFile returns the devices of a claim prepared in this boot,
// rewriting its CDI spec if it has gone missing. An existing spec is left as
// is: it was written with the device IDs stored next to it.
func (s *DeviceState) restoreClaimSpecFile(claimUID string, devices PreparedDevices) ([]*drapbv1.Device, error) {
	exists, err := s.cdi.ClaimSpecFileExists(claimUID)
	if err != nil {
		return nil, fmt.Errorf("unable to check CDI spec file for claim: %v", err)
	}
	if exists {
		return devices.GetDevices(), nil
	}
	for _, device := range devices {
		device.CdiDeviceIds = s.cdi.GetClaimDevices(claimUID, []*PreparedDevice{device})
	}
	if err := s.cdi.CreateClaimSpecFile(claimUID, devices); err != nil {
		return nil, fmt.Errorf("unable to recreate CDI spec file for claim from checkpoint: %v", err)
	}
	return devices.GetDevices(), nil
}

// validateNoOverlappingPreparedDevices rejects a claim that names an exclusive
// device already prepared for a different claim. The scheduler should never
// allocate one, but it can: e.g. a force-deleted pod frees its claim in the API
// while its container still runs on the node.
//
// Shares of synthetic-partition devices are kept apart by partition slot
// accounting instead (see ReservePartition). A share of a full GPU (see
// isGPUShare) may sit beside other shares of that GPU, but not beside a claim
// that holds the GPU alone.
func (s *DeviceState) validateNoOverlappingPreparedDevices(claim *resourceapi.ResourceClaim, preparedClaims PreparedClaims) error {
	if claim.Status.Allocation == nil {
		return nil
	}
	type poolDevice struct{ pool, device string }
	// The value is true when every result for the device is a full-GPU share.
	requested := make(map[poolDevice]bool)
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		if dev := s.allocatable[result.Device]; result.ShareID != nil && dev != nil && dev.SyntheticPartition != nil {
			continue
		}
		key := poolDevice{result.Pool, result.Device}
		share, seen := requested[key]
		requested[key] = s.isGPUShare(&result) && (share || !seen)
	}
	if len(requested) == 0 {
		return nil
	}

	claimUID := string(claim.UID)
	for otherUID, devices := range preparedClaims {
		if otherUID == claimUID {
			continue
		}
		for _, d := range devices {
			share, found := requested[poolDevice{d.PoolName, d.DeviceName}]
			if found && (!share || d.GPUShareID == "") {
				return fmt.Errorf("device %s/%s is already prepared for claim %s", d.PoolName, d.DeviceName, otherUID)
			}
		}
	}
	return nil
}

// isGPUShare reports whether result holds part of a shared full GPU: the GPU is
// published for sharing and the result consumed less than all of its memory. A
// result that consumed all of it holds the GPU alone, as it would without
// sharing, so it gets the same exclusive checks.
func (s *DeviceState) isGPUShare(result *resourceapi.DeviceRequestAllocationResult) bool {
	dev := s.allocatable[result.Device]
	if result.ShareID == nil || dev == nil || dev.AmdGpu == nil || !dev.AmdGpu.AllowSharing {
		return false
	}
	consumed, ok := result.ConsumedCapacity["memory"]
	return ok && consumed.CmpInt64(dev.AmdGpu.SharedMemoryBytes()) < 0
}

// partitionSharesForClaim returns one PartitionShare per allocation result that
// refers to a synthetic-partition device, in allocation order.
//
// There is one entry per result rather than per device name: DRA allows a claim
// to hold several concurrent shares of the same device (AllowMultipleAllocations),
// distinguished only by ShareID, and each share needs its own partition slot.
func partitionSharesForClaim(claim *resourceapi.ResourceClaim, allocatable AllocatableDevices, nodeName string) []PartitionShare {
	if claim.Status.Allocation == nil {
		return nil
	}
	claimUID := string(claim.UID)
	var shares []PartitionShare
	for _, result := range claim.Status.Allocation.Devices.Results {
		// A DRA device is identified by (driver, pool, device), not device name
		// alone. Without this check, a same-named device published by another
		// driver instance or another pool (e.g. a different gpu.amd.com pool on
		// a different node reusing the checkpoint, or another driver entirely)
		// would be treated as a local partition device and reserved/repartitioned
		// against this node's hardware.
		if result.Driver != consts.DriverName || result.Pool != nodeName {
			continue
		}
		device, exists := allocatable[result.Device]
		if !exists || device.SyntheticPartition == nil {
			continue
		}
		shares = append(shares, PartitionShare{
			DeviceName: result.Device,
			ShareKey:   allocationResultKey(claimUID, &result),
		})
	}
	return shares
}

// allocationResultKey returns the share key for one allocation result. Both the
// reservation path (partitionSharesForClaim) and the device-node resolution path
// (applyConfig) go through here, so the slot reserved for a share is the one
// looked up for it.
func allocationResultKey(claimUID string, result *resourceapi.DeviceRequestAllocationResult) string {
	var shareID *string
	if result.ShareID != nil {
		s := string(*result.ShareID)
		shareID = &s
	}
	return ShareKey(claimUID, result.Request, result.Device, shareID)
}

// uniqueShareDevices returns the distinct device names across the given shares,
// preserving first-seen order.
func uniqueShareDevices(shares []PartitionShare) []string {
	seen := make(map[string]bool, len(shares))
	var names []string
	for _, share := range shares {
		if seen[share.DeviceName] {
			continue
		}
		seen[share.DeviceName] = true
		names = append(names, share.DeviceName)
	}
	return names
}

// savePartitionCheckpoint writes the current partition state (active memory mode,
// per-GPU compute modes, any in-flight KMM reload marker, and the per-share slot
// assignments) into the checkpoint. No-op when synthetic-partition mode is disabled.
func (s *DeviceState) savePartitionCheckpoint(checkpoint *Checkpoint) {
	if !s.syntheticPartition || s.partitionState == nil {
		return
	}
	checkpoint.V1.ActiveMemoryMode = s.partitionState.GetActiveMemoryMode()
	checkpoint.V1.GPUComputeModes = s.partitionState.GetGPUComputeModes()
	checkpoint.V1.MemoryReload = s.partitionState.GetMemoryReloadMarker()
	checkpoint.V1.AssignedSlots = s.partitionState.GetAssignedSlots()
	if len(checkpoint.V1.GPUComputeModes) == 0 {
		checkpoint.V1.GPUPCIAddresses = nil
		return
	}
	// Retain missing GPUs across checkpoint writes until all reservations
	// are released. Only present GPUs have a current AMD SMI binding.
	if checkpoint.V1.GPUPCIAddresses == nil {
		checkpoint.V1.GPUPCIAddresses = make(map[int]string)
	}
	maps.Copy(checkpoint.V1.GPUPCIAddresses, s.partitionState.gpuPCIAddresses)
}

// rollbackPartitions releases the reservation for the given claim (in-memory
// only) and, if that cleared the node memory mode, re-publishes resources to
// drop the now-stale taints. Used to undo a two-phase Prepare when a later phase
// fails. It is idempotent per claim (see ReleaseClaim). The hardware partition
// state is intentionally not reverted; see ReleasePartition.
func (s *DeviceState) rollbackPartitions(claimUID string, shares []PartitionShare) {
	if s.partitionState == nil {
		return
	}
	taintsChanged, err := s.partitionState.ReleaseClaim(claimUID, shares)
	if err != nil {
		klog.Warningf("Error rolling back partition reservation for claim %s: %v", claimUID, err)
	}
	if taintsChanged && s.driver != nil {
		if err := s.driver.republishResources(context.TODO()); err != nil {
			klog.Warningf("Failed to re-publish resources after partition rollback: %v", err)
		}
	}
}

func (s *DeviceState) Unprepare(claimUID string) error {
	s.Lock()
	defer s.Unlock()

	checkpoint := newCheckpoint()
	if err := s.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to sync from checkpoint: %v", err)
	}
	preparedClaims := checkpoint.V1.PreparedClaims

	if preparedClaims[claimUID] == nil {
		// A claim whose Prepare failed may still own devices it converted to
		// VFIO but could not rebind; kubelet's Unprepare is the last chance to
		// return them.
		if len(s.vfioConversions[claimUID]) > 0 {
			releaseErr := s.releaseStrandedVfio(claimUID)
			s.saveVfioConversions(checkpoint)
			if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
				return fmt.Errorf("unable to sync to checkpoint: %v", err)
			}
			if releaseErr != nil {
				return fmt.Errorf("unprepare failed: %w", releaseErr)
			}
		}
		// A claim can hold a live partition reservation without ever having been
		// recorded as prepared: the errReloadInProgress path in Prepare persists
		// AssignedSlots and returns before preparedClaims[claimUID] is set. Without
		// this check, kubelet's Unprepare call for such a claim (e.g. the pod was
		// deleted while the reload was still converging) would return here and
		// strand the reservation, taints, and mutex counters permanently.
		if !s.syntheticPartition || s.partitionState == nil || !s.partitionState.HasReservation(claimUID) {
			return nil
		}
		shares := s.partitionState.PartitionSharesFromAssignedSlots(claimUID)
		changed, err := s.partitionState.ReleaseClaim(claimUID, shares)
		if err != nil {
			klog.Warningf("Error releasing partition for never-fully-prepared claim %s: %v", claimUID, err)
		}
		if changed && s.driver != nil {
			if err := s.driver.republishResources(context.TODO()); err != nil {
				klog.Warningf("Failed to re-publish resources after unprepare of never-fully-prepared claim %s: %v", claimUID, err)
			}
		}
		s.savePartitionCheckpoint(checkpoint)
		s.saveVfioConversions(checkpoint)
		if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
			return fmt.Errorf("unable to sync to checkpoint: %v", err)
		}
		return nil
	}

	// Track whether taints changed for re-publishing
	taintsChanged := false

	// If synthetic-partition mode, handle partition cleanup via the idempotent
	// claim-scoped release so the per-GPU/total allocation counts balance the
	// reservation exactly once, regardless of retries.
	if s.syntheticPartition && s.partitionState != nil {
		// Release the exact shares that were reserved, using the share keys stored
		// at Prepare time. Rebuilding them from device names would collapse several
		// shares of one device into a single release and strand their slots.
		var partitionShares []PartitionShare
		for i, device := range preparedClaims[claimUID] {
			// Match checkpoint recovery even if discovery no longer advertises this profile.
			if _, _, _, err := parseSyntheticPartitionDeviceName(device.DeviceName); err != nil {
				continue
			}
			shareKey := device.ShareKey
			if shareKey == "" {
				// Checkpoint written before share keys were persisted: fall back to
				// the positional key used by RecoverFromCheckpoint for such entries.
				shareKey = ShareKey(claimUID, strconv.Itoa(i), device.DeviceName, nil)
			}
			partitionShares = append(partitionShares, PartitionShare{
				DeviceName: device.DeviceName,
				ShareKey:   shareKey,
			})
		}
		changed, err := s.partitionState.ReleaseClaim(claimUID, partitionShares)
		if err != nil {
			klog.Warningf("Error releasing partition for claim %s: %v", claimUID, err)
		}
		taintsChanged = changed
	}

	if err := s.unprepareDevices(claimUID, preparedClaims[claimUID]); err != nil {
		// Some devices may have been returned; record that before failing so
		// the checkpoint matches the hardware. kubelet retries Unprepare.
		s.saveVfioConversions(checkpoint)
		if cpErr := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); cpErr != nil {
			klog.Warningf("failed to checkpoint VFIO conversions after partial unprepare of claim %s: %v", claimUID, cpErr)
		}
		return fmt.Errorf("unprepare failed: %v", err)
	}

	err := s.cdi.DeleteClaimSpecFile(claimUID)
	if err != nil {
		return fmt.Errorf("unable to delete CDI spec file for claim: %v", err)
	}

	delete(preparedClaims, claimUID)

	// Save partition state to checkpoint if synthetic-partition mode is enabled
	s.savePartitionCheckpoint(checkpoint)
	s.saveVfioConversions(checkpoint)

	if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		return fmt.Errorf("unable to sync to checkpoint: %v", err)
	}

	// Re-publish resources if taints changed (all allocations released)
	if taintsChanged && s.driver != nil {
		if err := s.driver.republishResources(context.TODO()); err != nil {
			klog.Warningf("Failed to re-publish resources after partition unprepare: %v", err)
		}
	}

	return nil
}

func (s *DeviceState) prepareDevices(claim *resourceapi.ResourceClaim) (PreparedDevices, error) {
	return s.prepareDevicesWithCheckpoint(claim, nil)
}

func (s *DeviceState) prepareDevicesWithCheckpoint(claim *resourceapi.ResourceClaim, checkpoint *Checkpoint) (_ PreparedDevices, err error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}

	// Retrieve the full set of device configs for the driver.
	configs, err := GetOpaqueDeviceConfigs(
		configapi.Decoder,
		consts.DriverName,
		claim.Status.Allocation.Devices.Config,
	)
	if err != nil {
		return nil, fmt.Errorf("error getting opaque device configs: %v", err)
	}
	klog.V(2).Infof("Decoded %d opaque configs for driver %s", len(configs), consts.DriverName)

	// Add a default GPU config at the front with lowest precedence. No
	// default VfioDeviceConfig — VFIO conversion requires an explicit config
	// in the claim to avoid accidentally routing regular GPUs into vfio-pci.
	configs = slices.Insert(configs, 0,
		&OpaqueDeviceConfig{Requests: []string{}, Config: configapi.DefaultGpuConfig()},
	)

	// On any failure below, undo every VFIO bind and GPU->VFIO conversion made
	// for this claim, so a rejected claim never leaves devices converted. A
	// device whose rebind fails stays converted and recorded (see
	// vfio_conversions.go), and the cleanup error is returned with err.
	claimUID := string(claim.UID)
	var configuredVfio []string
	defer func() {
		if err != nil {
			if rbErr := s.releaseClaimVfio(claimUID, configuredVfio); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("VFIO rollback incomplete: %w", rbErr))
			}
		}
	}()

	// Look through the configs and figure out which one will be applied to
	// each device allocation result based on their order of precedence.
	configResultsMap := make(map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult)
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		allocDev, exists := s.allocatable[result.Device]
		if !exists {
			return nil, fmt.Errorf("requested GPU is not allocatable: %v", result.Device)
		}
		isVFIO := allocDev.Type() == consts.VfioDeviceType
		for _, c := range slices.Backward(configs) {
			if len(c.Requests) != 0 && !slices.Contains(c.Requests, result.Request) {
				continue
			}
			switch c.Config.(type) {
			case *configapi.VfioDeviceConfig:
				if !featuregates.Enabled(featuregates.VFIOPassthrough) {
					continue
				}
				if !isVFIO {
					if s.isGPUShare(&result) {
						return nil, fmt.Errorf("device %s is shared with other claims and cannot be converted to VFIO; do not set a memory request to use it alone", result.Device)
					}
					if allocDev.AmdGpu != nil {
						physfn := filepath.Join(amdgpu.PCIDevicePath, allocDev.AmdGpu.PCIAddress, "physfn")
						_, physfnErr := os.Lstat(physfn)
						isVF := physfnErr == nil

						klog.Infof("Converting GPU %s to VFIO device (isVF=%v, VfioDeviceConfig present)", allocDev.AmdGpu.PCIAddress, isVF)
						vfioInfo := &AmdGpuVFIOInfo{
							PCIAddress:         allocDev.AmdGpu.PCIAddress,
							DeviceID:           allocDev.AmdGpu.DeviceID,
							VendorID:           consts.AMDVendorID,
							ProductName:        allocDev.AmdGpu.ProductName,
							NumaNode:           allocDev.AmdGpu.NumaNode,
							IsVF:               isVF,
							pciBusIDAttr:       allocDev.AmdGpu.pciBusIDAttr,
							pcieRootAttr:       allocDev.AmdGpu.pcieRootAttr,
							numaNodeAttr:       allocDev.AmdGpu.numaNodeAttr,
							preConfigureDriver: "amdgpu",
							convertedFrom:      allocDev.AmdGpu,
						}
						iommuGroup, _ := amdgpu.GetIOMMUGroup(allocDev.AmdGpu.PCIAddress)
						vfioInfo.IOMMUGroup = iommuGroup
						s.recordVfioConversion(claimUID, result.Device, allocDev.AmdGpu)
						allocDev.Vfio = vfioInfo
						allocDev.AmdGpu = nil
						isVFIO = true
					}
					if !isVFIO {
						continue
					}
				}
			case *configapi.GpuConfig:
				if isVFIO {
					continue
				}
			}
			configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
			break
		}
	}

	// Persist conversion intent before the first hardware bind. If the process
	// stops after Configure, startup recovery can still identify the original
	// allocated device and return it to the claim.
	if checkpoint != nil && len(s.vfioConversions[claimUID]) != 0 {
		s.saveVfioConversions(checkpoint)
		if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
			return nil, fmt.Errorf("unable to checkpoint VFIO conversion intent: %w", err)
		}
	}

	// Normalize, validate, and apply all configs associated with devices that
	// need to be prepared. Track container edits generated from applying the
	// config to the set of device allocation results.
	perDeviceCDIContainerEdits := make(PerDeviceCDIContainerEdits)
	for c, results := range configResultsMap {
		switch castConfig := c.(type) {
		case *configapi.GpuConfig:
			if err := castConfig.Normalize(); err != nil {
				return nil, fmt.Errorf("error normalizing GPU config: %w", err)
			}
			if err := castConfig.Validate(); err != nil {
				return nil, fmt.Errorf("error validating GPU config: %w", err)
			}
			containerEdits, err := s.applyConfig(string(claim.UID), castConfig, results)
			if err != nil {
				return nil, fmt.Errorf("error applying GPU config: %w", err)
			}
			for k, v := range containerEdits {
				perDeviceCDIContainerEdits[k] = v
			}
		case *configapi.VfioDeviceConfig:
			if err := castConfig.Normalize(); err != nil {
				return nil, fmt.Errorf("error normalizing VFIO config: %w", err)
			}
			if err := castConfig.Validate(); err != nil {
				return nil, fmt.Errorf("error validating VFIO config: %w", err)
			}
			for _, result := range results {
				// Record before applying: a failed Configure may have
				// partially bound the device, so rollback must visit it.
				configuredVfio = append(configuredVfio, result.Device)
				edits, err := s.applyVFIOConfig(result, castConfig)
				if err != nil {
					return nil, fmt.Errorf("error applying VFIO config for %s: %w", result.Device, err)
				}
				perDeviceCDIContainerEdits[allocationResultKey(string(claim.UID), result)] = edits
			}
		default:
			return nil, fmt.Errorf("runtime object is not a recognized configuration")
		}
	}

	// Walk through each config and its associated device allocation results
	// and construct the list of prepared devices to return.
	var preparedDevices PreparedDevices
	for _, results := range configResultsMap {
		for _, result := range results {
			key := allocationResultKey(claimUID, result)
			device := &PreparedDevice{
				Device: drapbv1.Device{
					RequestNames: []string{result.Request},
					PoolName:     result.Pool,
					DeviceName:   result.Device,
				},
				ContainerEdits: perDeviceCDIContainerEdits[key],
				ShareKey:       key,
				BootID:         s.bootID,
			}
			if allocDev := s.allocatable[result.Device]; allocDev != nil {
				device.Identity = allocDev.Identity()
			}
			if s.isGPUShare(result) {
				device.GPUShareID = string(*result.ShareID)
			}

			// Record the partition slot so the CDI device name is unique per share
			// and can be rebuilt identically on unprepare.
			if allocDev := s.allocatable[result.Device]; allocDev != nil && allocDev.SyntheticPartition != nil && s.partitionState != nil {
				gpuIndex := allocDev.SyntheticPartition.GPUIndex
				if slot, ok := s.partitionState.GetAssignedSlot(gpuIndex, key); ok {
					device.PartitionSlot = &slot
				}
			}

			// Built after PartitionSlot is set: the CDI device name embeds the slot.
			device.CdiDeviceIds = s.cdi.GetClaimDevices(claimUID, []*PreparedDevice{device})
			preparedDevices = append(preparedDevices, device)
		}
	}

	return preparedDevices, nil
}

func (s *DeviceState) unprepareDevices(claimUID string, devices PreparedDevices) error {
	var errs []error
	for _, device := range devices {
		allocDev, exists := s.allocatable[device.DeviceName]
		if !exists {
			continue
		}
		// After a reboot the name can belong to another GPU, which this claim
		// must not touch; the GPU it held was reset by the reboot.
		if device.Identity != "" && allocDev.Identity() != device.Identity {
			klog.Infof("Skipping teardown of %s for claim %s: it was %s and is now %s", device.DeviceName, claimUID, device.Identity, allocDev.Identity())
			continue
		}
		if allocDev.Type() == consts.VfioDeviceType && allocDev.Vfio != nil {
			if err := s.returnToOriginalDriver(allocDev.Vfio); err != nil {
				errs = append(errs, fmt.Errorf("failed to unconfigure VFIO device %s: %w", device.DeviceName, err))
			} else {
				s.restoreFromVfio(claimUID, device.DeviceName)
			}
		}
	}
	return errors.Join(errs...)
}

// preparedDeviceNames returns the device names of a set of prepared devices.
func preparedDeviceNames(devices PreparedDevices) []string {
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		names = append(names, d.DeviceName)
	}
	return names
}

// persistVfioConversionsAfterFailure writes the conversion records after a
// failed Prepare when this claim has, or had, records on disk, so devices left
// converted by an incomplete rollback survive a restart. The claim itself is
// not recorded as prepared, and partition state is re-read from memory, which
// already reflects any rollback.
func (s *DeviceState) persistVfioConversionsAfterFailure(checkpoint *Checkpoint, claimUID string) {
	if len(s.vfioConversions[claimUID]) == 0 && len(checkpoint.V1.VfioConversions[claimUID]) == 0 {
		return
	}
	delete(checkpoint.V1.PreparedClaims, claimUID)
	s.savePartitionCheckpoint(checkpoint)
	s.saveVfioConversions(checkpoint)
	if err := s.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, checkpoint); err != nil {
		klog.Warningf("failed to checkpoint VFIO conversions after failed prepare of claim %s: %v", claimUID, err)
	}
}

// getDeviceAttrs gets the major, minor, type, and permissions for a given device path.
func getDeviceAttrs(path string) (major, minor int64, devType, permissions string, err error) {
	fileInfo, err := os.Stat(path)
	if err != nil {
		return 0, 0, "", "", fmt.Errorf("failed to stat device %s: %w", path, err)
	}

	stat, ok := fileInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, "", "", fmt.Errorf("failed to get syscall.Stat_t for %s", path)
	}

	major = int64(unix.Major(uint64(stat.Rdev)))
	minor = int64(unix.Minor(uint64(stat.Rdev)))

	if (fileInfo.Mode() & os.ModeCharDevice) != 0 {
		devType = "c"
	} else if (fileInfo.Mode() & os.ModeDevice) != 0 {
		devType = "b"
	} else {
		return 0, 0, "", "", fmt.Errorf("unsupported file type for device %s: %v", path, fileInfo.Mode())
	}

	permissions = "rwm"

	return major, minor, devType, permissions, nil
}

// applyConfig applies a configuration to a set of device allocation results.
//
// Results are keyed by share key rather than device name: a claim may hold
// several shares of one synthetic-partition device, and each resolves to a
// different physical partition, so keying by name would collapse them onto one
// set of container edits.
func (s *DeviceState) applyConfig(claimUID string, config *configapi.GpuConfig, results []*resourceapi.DeviceRequestAllocationResult) (PerDeviceCDIContainerEdits, error) {
	perDeviceEdits := make(PerDeviceCDIContainerEdits)

	for _, result := range results {
		klog.Infof("received allocation result: %+v", result)

		var card, renderD int
		var err error

		device, exists := s.allocatable[result.Device]
		if !exists {
			return nil, fmt.Errorf("requested device is not allocatable: %v", result.Device)
		}

		key := allocationResultKey(claimUID, result)

		if device.SyntheticPartition != nil {
			// Synthetic-partition device: discover card/renderD by re-reading sysfs
			// after GPU has been partitioned by ApplyPartition
			card, renderD, err = s.discoverPartitionDeviceNodes(device.SyntheticPartition, key)
			if err != nil {
				return nil, fmt.Errorf("error discovering device nodes for synthetic-partition device %s: %w", result.Device, err)
			}
		} else {
			card, renderD, err = parseDeviceName(result.Device)
			if err != nil {
				return nil, fmt.Errorf("error parsing device name %s: %w", result.Device, err)
			}
		}

		// TODO implement GPU sharing config when it is available
		//switch {
		//case config.Sharing.IsTimeSlicing():
		//	// TODO implement time slicing config when it is available
		//case config.Sharing.IsSpacePartitioning():
		//	// TODO implement space partitioning config when it is available
		//}

		edits, err := s.buildDeviceCDIEdits(card, renderD)
		if err != nil {
			return nil, fmt.Errorf("error building CDI edits for device %s (card=%d, renderD=%d): %w",
				result.Device, card, renderD, err)
		}

		perDeviceEdits[key] = &cdiapi.ContainerEdits{ContainerEdits: edits}
	}

	return perDeviceEdits, nil
}

// buildDeviceCDIEdits creates CDI container edits for a specific card/renderD pair.
func (s *DeviceState) buildDeviceCDIEdits(card, renderD int) (*cdispec.ContainerEdits, error) {
	cardPath := fmt.Sprintf("/dev/dri/card%d", card)
	renderDPath := fmt.Sprintf("/dev/dri/renderD%d", renderD)
	kfdPath := "/dev/kfd"

	cardMajor, cardMinor, cardDevType, cardPermission, err := getDeviceAttrs(cardPath)
	if err != nil {
		return nil, fmt.Errorf("error getting device attrs for %s: %w", cardPath, err)
	}
	renderDMajor, renderDMinor, renderDDevType, renderDPermission, err := getDeviceAttrs(renderDPath)
	if err != nil {
		return nil, fmt.Errorf("error getting device attrs for %s: %w", renderDPath, err)
	}
	kfdMajor, kfdMinor, kfdDevType, kfdPermission, err := getDeviceAttrs(kfdPath)
	if err != nil {
		return nil, fmt.Errorf("error getting device attrs for %s: %w", kfdPath, err)
	}

	return &cdispec.ContainerEdits{
		DeviceNodes: []*cdispec.DeviceNode{
			{
				Path:        "/dev/kfd",
				HostPath:    "/dev/kfd",
				Type:        kfdDevType,
				Major:       kfdMajor,
				Minor:       kfdMinor,
				Permissions: kfdPermission,
			},
			{
				Path:        fmt.Sprintf("/dev/dri/card%d", card),
				HostPath:    fmt.Sprintf("/dev/dri/card%d", card),
				Type:        cardDevType,
				Major:       cardMajor,
				Minor:       cardMinor,
				Permissions: cardPermission,
			},
			{
				Path:        fmt.Sprintf("/dev/dri/renderD%d", renderD),
				HostPath:    fmt.Sprintf("/dev/dri/renderD%d", renderD),
				Type:        renderDDevType,
				Major:       renderDMajor,
				Minor:       renderDMinor,
				Permissions: renderDPermission,
			},
		},
	}, nil
}

type partitionDev struct {
	card    int
	renderD int
}

// readPartitionNodes validates one sysfs snapshot before assigning any slots.
func readPartitionNodes(device *SyntheticPartitionDevice) ([]partitionDev, error) {
	gpuIndex, gpuPCIAddr, computeMode := device.GPUIndex, device.PCIAddress, device.ComputePartition

	// GetAMDGPUs re-reads current_compute_partition after ApplyPartition.
	// A successful write alone does not prove that the requested mode took effect.
	allGPUs := getAMDGPUs()
	parent, ok := allGPUs[gpuPCIAddr]
	if !ok {
		return nil, fmt.Errorf("parent GPU %d (%s) missing during readback of compute mode %q", gpuIndex, gpuPCIAddr, computeMode)
	}
	actual, _ := parent["computePartitionType"].(string)
	if actual == "" {
		return nil, fmt.Errorf("GPU %d (%s) requested compute mode %q, current_compute_partition unreadable", gpuIndex, gpuPCIAddr, computeMode)
	}
	if actual != computeMode {
		return nil, fmt.Errorf("GPU %d (%s) requested compute mode %q, observed %q", gpuIndex, gpuPCIAddr, computeMode, actual)
	}
	if computeMode == consts.ComputePartitionSPX {
		return []partitionDev{{card: parent["card"].(int), renderD: parent["renderD"].(int)}}, nil
	}

	// Collect partitions belonging to this GPU
	var partitions []partitionDev

	for _, gpuInfoMap := range allGPUs {
		pciAddr := gpuInfoMap["pciAddr"].(string)
		cpt := gpuInfoMap["computePartitionType"].(string)
		if pciAddr == gpuPCIAddr && cpt == computeMode {
			partitions = append(partitions, partitionDev{
				card:    gpuInfoMap["card"].(int),
				renderD: gpuInfoMap["renderD"].(int),
			})
		}
	}

	// A missing card shifts subsequent slots even when the requested slot is in bounds.
	if len(partitions) != device.PartitionCount {
		return nil, fmt.Errorf("GPU %d (%s) in %s mode expected %d partitions, found %d",
			gpuIndex, gpuPCIAddr, computeMode, device.PartitionCount, len(partitions))
	}

	return partitions, nil
}

// discoverPartitionDeviceNodes re-reads sysfs to find the card/renderD indices
// for a synthetic-partition device after GPU partitioning has been applied.
// For SPX (full GPU), it uses the parent GPU's card/renderD.
// For partitioned modes, it reads XCP platform devices from sysfs and selects the
// one matching the partition slot reserved for shareKey.
func (s *DeviceState) discoverPartitionDeviceNodes(device *SyntheticPartitionDevice, shareKey string) (card, renderD int, err error) {
	if s.partitionState == nil {
		return 0, 0, fmt.Errorf("partition state not available for partition device discovery")
	}
	// The compute mode and XCP nodes may appear at different times after
	// ApplyPartition. Keep the reservation while waiting, but bound the time
	// spent holding the DeviceState lock. Never accept a partial snapshot.
	deadline := time.Now().Add(time.Second)
	partitions, err := readPartitionNodes(device)
	for err != nil && time.Now().Before(deadline) {
		time.Sleep(min(100*time.Millisecond, time.Until(deadline)))
		partitions, err = readPartitionNodes(device)
	}
	if err != nil {
		return 0, 0, err
	}
	if device.ComputePartition == consts.ComputePartitionSPX {
		return partitions[0].card, partitions[0].renderD, nil
	}
	gpuIndex, gpuPCIAddr, computeMode := device.GPUIndex, device.PCIAddress, device.ComputePartition

	// Sort partitions by card index for deterministic assignment
	sort.Slice(partitions, func(i, j int) bool {
		return partitions[i].card < partitions[j].card
	})

	// Use the slot assigned to this share at reservation time. It is looked up,
	// not derived from the allocation count: several shares of one device see the
	// same count, and releases need not be LIFO, so a count cannot say which
	// partition this particular share owns.
	slot, ok := s.partitionState.GetAssignedSlot(gpuIndex, shareKey)
	if !ok {
		return 0, 0, fmt.Errorf("no partition slot reserved for share %q on GPU %d", shareKey, gpuIndex)
	}

	if slot < 0 || slot >= len(partitions) {
		return 0, 0, fmt.Errorf("partition slot %d unavailable for GPU %d (%s) in %s mode, found %d partitions",
			slot, gpuIndex, gpuPCIAddr, computeMode, len(partitions))
	}

	card = partitions[slot].card
	renderD = partitions[slot].renderD
	klog.Infof("Auto-partition device %s (share %s) mapped to partition slot %d: card=%d renderD=%d",
		device.CanonicalName(), shareKey, slot, card, renderD)

	return card, renderD, nil
}

// GetOpaqueDeviceConfigs returns an ordered list of the configs contained in possibleConfigs for this driver.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the driver from the list of possibleConfigs
// will be returned in order of precedence (from lowest to highest). If no
// configs are found, nil is returned.
func GetOpaqueDeviceConfigs(
	decoder runtime.Decoder,
	driverName string,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
) ([]*OpaqueDeviceConfig, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceAllocationConfiguration
	var claimConfigs []resourceapi.DeviceAllocationConfiguration
	var candidateConfigs []resourceapi.DeviceAllocationConfiguration
	for _, config := range possibleConfigs {
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	var resultConfigs []*OpaqueDeviceConfig
	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.Opaque.Driver != driverName {
			continue
		}

		decodedConfig, err := runtime.Decode(decoder, config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}

		resultConfig := &OpaqueDeviceConfig{
			Requests: config.Requests,
			Config:   decodedConfig,
		}

		resultConfigs = append(resultConfigs, resultConfig)
	}

	return resultConfigs, nil
}

// applyVFIOConfig configures a VFIO passthrough device and returns CDI edits.
func (s *DeviceState) applyVFIOConfig(result *resourceapi.DeviceRequestAllocationResult, config *configapi.VfioDeviceConfig) (*cdiapi.ContainerEdits, error) {
	device, exists := s.allocatable[result.Device]
	if !exists || device.Vfio == nil {
		return nil, fmt.Errorf("device %s is not a VFIO device", result.Device)
	}

	if s.vfioManager == nil {
		return nil, fmt.Errorf("VFIO manager not available for device %s", result.Device)
	}
	if err := s.vfioManager.Configure(device.Vfio); err != nil {
		return nil, fmt.Errorf("error configuring VFIO device %s: %w", result.Device, err)
	}

	policy := configapi.IOMMUBackendPolicyLegacyOnly
	if config.Iommu != nil {
		policy = config.Iommu.BackendPolicy
	}
	useIommuFD, err := UseIommuFD(device.Vfio, policy, s.vfioManager.iommuFDEnabled)
	if err != nil {
		return nil, fmt.Errorf("error selecting IOMMU backend for %s: %w", result.Device, err)
	}

	deviceEdits, err := GetVfioDeviceCDIEdits(device.Vfio, useIommuFD)
	if err != nil {
		return nil, fmt.Errorf("error building CDI edits for %s: %w", result.Device, err)
	}
	commonEdits, err := GetVfioCommonCDIEdits(useIommuFD)
	if err != nil {
		return nil, fmt.Errorf("error building common VFIO CDI edits for %s: %w", result.Device, err)
	}
	deviceEdits.DeviceNodes = append(deviceEdits.DeviceNodes, commonEdits.DeviceNodes...)

	backend := "legacy"
	if useIommuFD {
		backend = "iommufd"
	}
	klog.Infof("Applied VFIO config for %s: iommuGroup=%s, backend=%s", device.Vfio.PCIAddress, device.Vfio.IOMMUGroup, backend)
	return deviceEdits, nil
}
