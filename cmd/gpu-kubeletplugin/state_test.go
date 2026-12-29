/*
 * Copyright 2025 The Kubernetes Authors.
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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

type observingCheckpointManager struct {
	checkpointmanager.CheckpointManager
	onCreate func(checkpointmanager.Checkpoint) error
}

func (m *observingCheckpointManager) CreateCheckpoint(key string, checkpoint checkpointmanager.Checkpoint) error {
	if m.onCreate != nil {
		if err := m.onCreate(checkpoint); err != nil {
			return err
		}
	}
	return m.CheckpointManager.CreateCheckpoint(key, checkpoint)
}

func TestPrepare_CheckpointsVfioIntentBeforeConfigure(t *testing.T) {
	enableVFIOPassthrough(t)
	state, _, _ := newLifecycleState(t, true, allVfioNodes...)

	var intentDrivers []string
	manager := state.checkpointManager
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: manager,
		onCreate: func(checkpoint checkpointmanager.Checkpoint) error {
			cp := checkpoint.(*Checkpoint)
			if len(cp.V1.VfioConversions) == 0 {
				return nil
			}
			driver, err := amdgpu.GetPCIDriver(convertAddr)
			require.NoError(t, err)
			intentDrivers = append(intentDrivers, driver)
			return nil
		},
	}

	_, err := state.Prepare(vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`))
	require.NoError(t, err)
	require.Len(t, intentDrivers, 2)
	assert.Equal(t, "amdgpu", intentDrivers[0])
}

func TestPrepare_VfioIntentCheckpointFailureDoesNotBind(t *testing.T) {
	enableVFIOPassthrough(t)
	state, root, _ := newLifecycleState(t, true, allVfioNodes...)
	manager := state.checkpointManager
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: manager,
		onCreate: func(checkpoint checkpointmanager.Checkpoint) error {
			cp := checkpoint.(*Checkpoint)
			if len(cp.V1.VfioConversions) != 0 {
				return errors.New("conversion intent checkpoint failed")
			}
			return nil
		},
	}

	_, err := state.Prepare(vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conversion intent checkpoint failed")
	assert.Empty(t, state.vfioConversions)
	bind, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
	require.NoError(t, err)
	assert.Empty(t, bind, "VFIO bind must not be attempted before intent is durable")
}

func TestRestoreFromVfio(t *testing.T) {
	original := &AmdGpuInfo{PCIAddress: "0000:0d:00.0", cardIndex: 0, renderIndex: 128}
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-0-128": {Vfio: &AmdGpuVFIOInfo{PCIAddress: "0000:0d:00.0"}},
		},
		vfioConversions: map[string]map[string]*AmdGpuInfo{
			"claim-a": {"gpu-0-128": original},
		},
	}

	state.restoreFromVfio("claim-a", "gpu-0-128")

	allocDev := state.allocatable["gpu-0-128"]
	assert.NotNil(t, allocDev.AmdGpu, "AmdGpu should be restored")
	assert.Nil(t, allocDev.Vfio, "Vfio should be cleared")
	assert.Equal(t, "0000:0d:00.0", allocDev.AmdGpu.PCIAddress)
	assert.Equal(t, 0, allocDev.AmdGpu.cardIndex)
	assert.Equal(t, 128, allocDev.AmdGpu.renderIndex)
	assert.Equal(t, consts.AmdGpuDeviceType, allocDev.Type())
	assert.Empty(t, state.vfioConversions, "record should be removed once restored")
}

func TestRestoreFromVfio_NoConversion(t *testing.T) {
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-vfio-0": {Vfio: &AmdGpuVFIOInfo{PCIAddress: "0000:0d:00.0"}},
		},
		vfioConversions: map[string]map[string]*AmdGpuInfo{},
	}

	state.restoreFromVfio("claim-a", "gpu-vfio-0")

	allocDev := state.allocatable["gpu-vfio-0"]
	assert.NotNil(t, allocDev.Vfio, "pre-discovered VFIO device should stay as VFIO")
	assert.Nil(t, allocDev.AmdGpu, "should not gain an AmdGpu entry")
}

func TestRestoreFromVfio_NilMap(t *testing.T) {
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-vfio-0": {Vfio: &AmdGpuVFIOInfo{PCIAddress: "0000:0d:00.0"}},
		},
	}

	assert.NotPanics(t, func() {
		state.restoreFromVfio("claim-a", "gpu-vfio-0")
	})
}

// TestPrepareDevices_ConversionPreservesNumaNodeAttr covers the on-demand
// AMD GPU to VFIO conversion path in prepareDevices(): converting a compute
// GPU carrying the standard numaNode attribute must copy numaNodeAttr onto
// the resulting AmdGpuVFIOInfo, the same way pciBusIDAttr and pcieRootAttr
// are already copied. Before this fix the attribute was dropped, so a
// converted device's GetDevice() omitted resource.kubernetes.io/numaNode
// even though DeviceMetadata had previously advertised it for scheduling
// (review comment 4332719438).
func TestPrepareDevices_ConversionPreservesNumaNodeAttr(t *testing.T) {
	fg := featuregates.FeatureGates()
	require.NoError(t, fg.Set(string(featuregates.VFIOPassthrough)+"=true"))
	t.Cleanup(func() { _ = fg.Set(string(featuregates.VFIOPassthrough) + "=false") })

	root := setupFakeVfioSysfs(t)
	const pci = "0000:0d:00.0"
	createPCIDevice(t, root, pci, "amdgpu")
	createDriverDir(t, root, "amdgpu")
	createDriverDir(t, root, consts.VFIODriverName)
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/42",
		filepath.Join(root, "sys/bus/pci/devices", pci, "iommu_group")))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "dev/vfio"), 0755))
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(root, "dev/vfio/vfio")))
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(root, "dev/vfio/42")))

	numaAttr := deviceattribute.DeviceAttribute{
		Name:  "resource.kubernetes.io/numaNode",
		Value: resourceapi.DeviceAttribute{IntValue: func() *int64 { v := int64(7); return &v }()},
	}
	gpu := &AmdGpuInfo{PCIAddress: pci, cardIndex: 0, renderIndex: 128, numaNodeAttr: numaAttr}
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-0-128": {AmdGpu: gpu},
		},
		vfioManager: &VfioPciManager{},
	}

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID("claim-uid")},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{Request: "gpu", Driver: consts.DriverName, Pool: "node", Device: "gpu-0-128"},
					},
					Config: []resourceapi.DeviceAllocationConfiguration{{
						Source: resourceapi.AllocationConfigSourceClaim,
						DeviceConfiguration: resourceapi.DeviceConfiguration{
							Opaque: &resourceapi.OpaqueDeviceConfiguration{
								Driver:     consts.DriverName,
								Parameters: runtime.RawExtension{Raw: []byte(`{"apiVersion":"gpu.resource.amd.com/v1alpha1","kind":"VfioDeviceConfig"}`)},
							},
						},
					}},
				},
			},
		},
	}

	_, err := state.prepareDevices(claim)
	require.NoError(t, err)

	converted := state.allocatable["gpu-0-128"]
	require.NotNil(t, converted.Vfio, "the device must have been converted to VFIO")
	assert.Equal(t, numaAttr, converted.Vfio.numaNodeAttr, "numaNodeAttr must survive the amdgpu to VFIO conversion")
}

func TestUnprepareDevices_RestoresConvertedDevice(t *testing.T) {
	original := &AmdGpuInfo{PCIAddress: "0000:0d:00.0", cardIndex: 0, renderIndex: 128}
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-0-128": {Vfio: &AmdGpuVFIOInfo{
				PCIAddress:         "0000:0d:00.0",
				preConfigureDriver: "vfio-pci",
			}},
		},
		vfioConversions: map[string]map[string]*AmdGpuInfo{
			"test-claim": {"gpu-0-128": original},
		},
		vfioManager: &VfioPciManager{},
	}
	devices := PreparedDevices{
		{Device: drapbv1.Device{DeviceName: "gpu-0-128"}},
	}

	err := state.unprepareDevices("test-claim", devices)
	assert.NoError(t, err)

	allocDev := state.allocatable["gpu-0-128"]
	assert.NotNil(t, allocDev.AmdGpu, "AmdGpu should be restored after unprepare")
	assert.Nil(t, allocDev.Vfio, "Vfio should be cleared after unprepare")
	assert.Equal(t, consts.AmdGpuDeviceType, allocDev.Type())
}

func TestUnprepareDevices_PreDiscoveredVfioNotRestored(t *testing.T) {
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-vfio-0": {Vfio: &AmdGpuVFIOInfo{
				PCIAddress:         "0000:0d:00.0",
				preConfigureDriver: "vfio-pci",
			}},
		},
		vfioManager: &VfioPciManager{},
	}
	devices := PreparedDevices{
		{Device: drapbv1.Device{DeviceName: "gpu-vfio-0"}},
	}

	err := state.unprepareDevices("test-claim", devices)
	assert.NoError(t, err)

	allocDev := state.allocatable["gpu-vfio-0"]
	assert.NotNil(t, allocDev.Vfio, "pre-discovered VFIO should stay as VFIO")
	assert.Nil(t, allocDev.AmdGpu, "should not gain an AmdGpu entry")
}

func TestPreparedDevicesGetDevices(t *testing.T) {
	tests := map[string]struct {
		preparedDevices PreparedDevices
		expected        []*drapbv1.Device
	}{
		"nil PreparedDevices": {
			preparedDevices: nil,
			expected:        nil,
		},
		"several PreparedDevices": {
			preparedDevices: PreparedDevices{
				{Device: drapbv1.Device{DeviceName: "dev1"}},
				{Device: drapbv1.Device{DeviceName: "dev2"}},
				{Device: drapbv1.Device{DeviceName: "dev3"}},
			},
			expected: []*drapbv1.Device{
				{DeviceName: "dev1"},
				{DeviceName: "dev2"},
				{DeviceName: "dev3"},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			devices := test.preparedDevices.GetDevices()
			assert.Equal(t, test.expected, devices)
		})
	}
}

// After a reboot, startup recovers a partition share's reservation and slot
// from the checkpoint. Preparing the claim again rebuilds its shares from the
// allocation; they must find that reservation, so the share keeps its slot and
// isn't counted twice.
func TestPartitionSharesForClaim_KeepSlotRecoveredFromCheckpoint(t *testing.T) {
	const addr = "0000:19:00.0"
	allocatable := AllocatableDevices{
		"gpu-0-cpx-nps1": {SyntheticPartition: &SyntheticPartitionDevice{
			GPUIndex: 0, ComputePartition: consts.ComputePartitionCPX, MemoryPartition: consts.MemoryPartitionNPS1,
			PartitionCount: 8, PCIAddress: addr,
		}},
	}
	result := resourceapi.DeviceRequestAllocationResult{Request: "gpu", Driver: consts.DriverName, Pool: "node", Device: "gpu-0-cpx-nps1"}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"},
		Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{result}},
		}},
	}
	ps := NewPartitionState(map[int]string{0: addr}, []int{0}, allocatable, false, nil)
	ps.RecoverFromCheckpoint(consts.MemoryPartitionNPS1, map[int]string{0: consts.ComputePartitionCPX}, nil, nil,
		map[int]map[string]int{0: {allocationResultKey("claim-uid", &result): 2}})

	shares := partitionSharesForClaim(claim, allocatable, "node")
	require.Len(t, shares, 1)
	changed, err := ps.ReserveClaim("claim-uid", shares)
	require.NoError(t, err)
	assert.False(t, changed)
	slot, ok := ps.GetAssignedSlot(0, shares[0].ShareKey)
	require.True(t, ok)
	assert.Equal(t, 2, slot)
	assert.Equal(t, 1, ps.totalAllocCount)
}

// TestPartitionSharesForClaim_DriverAndPoolMismatch guards the identity check
// added to partitionSharesForClaim: a DRA device is identified by
// (driver, pool, device), not device name alone. A same-named result from
// another driver or another pool must not be treated as a local partition
// device, even though the name collides with a real local synthetic device.
func TestPartitionSharesForClaim_DriverAndPoolMismatch(t *testing.T) {
	const (
		nodeName   = "node-a"
		deviceName = "gpu-0-cpx-nps4"
	)
	allocatable := AllocatableDevices{
		deviceName: {SyntheticPartition: &SyntheticPartitionDevice{GPUIndex: 0}},
	}

	newClaim := func(driver, pool string) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID("claim-1")},
			Status: resourceapi.ResourceClaimStatus{
				Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{
						Results: []resourceapi.DeviceRequestAllocationResult{
							{Request: "gpu", Driver: driver, Pool: pool, Device: deviceName},
						},
					},
				},
			},
		}
	}

	tests := map[string]struct {
		driver      string
		pool        string
		expectEmpty bool
	}{
		"matching driver and pool": {
			driver: consts.DriverName, pool: nodeName, expectEmpty: false,
		},
		"other driver, same pool": {
			driver: "other-driver.example.com", pool: nodeName, expectEmpty: true,
		},
		"local driver, other pool": {
			driver: consts.DriverName, pool: "node-b", expectEmpty: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			shares := partitionSharesForClaim(newClaim(test.driver, test.pool), allocatable, nodeName)
			if test.expectEmpty {
				assert.Empty(t, shares, "result from a mismatched driver/pool must not be treated as a local partition device")
			} else {
				assert.Len(t, shares, 1)
			}
		})
	}
}

// enableVFIOPassthrough turns on the VFIOPassthrough gate for one test.
func enableVFIOPassthrough(t *testing.T) {
	t.Helper()
	require.NoError(t, featuregates.FeatureGates().Set("VFIOPassthrough=true"))
	t.Cleanup(func() {
		_ = featuregates.FeatureGates().Set("VFIOPassthrough=false")
	})
}

// vfioClaim builds an allocated claim for device carrying an opaque
// VfioDeviceConfig. iommuJSON is the raw "iommu" field, or "" to omit it.
func vfioClaim(device, iommuJSON string) *resourceapi.ResourceClaim {
	return vfioClaimDevices(iommuJSON, device)
}

// vfioClaimDevices is vfioClaim for several allocated devices, in order.
func vfioClaimDevices(iommuJSON string, devices ...string) *resourceapi.ResourceClaim {
	var results []resourceapi.DeviceRequestAllocationResult
	for _, d := range devices {
		results = append(results, resourceapi.DeviceRequestAllocationResult{
			Request: "gpu", Driver: consts.DriverName, Pool: "node", Device: d,
		})
	}
	params := `{"apiVersion":"gpu.resource.amd.com/v1alpha1","kind":"VfioDeviceConfig"`
	if iommuJSON != "" {
		params += `,"iommu":` + iommuJSON
	}
	params += `}`
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{
					Results: results,
					Config: []resourceapi.DeviceAllocationConfiguration{{
						Source: resourceapi.AllocationConfigSourceClaim,
						DeviceConfiguration: resourceapi.DeviceConfiguration{
							Opaque: &resourceapi.OpaqueDeviceConfiguration{
								Driver:     consts.DriverName,
								Parameters: runtime.RawExtension{Raw: []byte(params)},
							},
						},
					}},
				},
			},
		},
	}
}

// TestPrepareDevices_IOMMUBackend drives a claim with an opaque
// VfioDeviceConfig through decode, Normalize, Validate and applyVFIOConfig for
// a pre-bound (discovery-created) VFIO device.
func TestPrepareDevices_IOMMUBackend(t *testing.T) {
	enableVFIOPassthrough(t)

	const dev = "gpu-vfio-0"
	allNodes := []string{"dev/vfio/42", "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu"}
	// setup creates a pre-bound device with a sysfs cdev entry and the given
	// /dev nodes (all of them when none are given).
	setup := func(t *testing.T, iommuFDEnabled bool, nodes ...string) (*DeviceState, string) {
		root := setupFakeVfioSysfs(t)
		createPCIDevice(t, root, "0000:0d:00.0", "vfio-pci")
		createDriverDir(t, root, "vfio-pci")
		require.NoError(t, os.MkdirAll(
			filepath.Join(root, "sys/bus/pci/devices/0000:0d:00.0/vfio-dev/vfio5"), 0755))
		if len(nodes) == 0 {
			nodes = allNodes
		}
		for _, n := range nodes {
			createDevNode(t, root, n)
		}
		state := &DeviceState{
			cdi: &CDIHandler{},
			allocatable: AllocatableDevices{
				dev: {Vfio: &AmdGpuVFIOInfo{
					PCIAddress:         "0000:0d:00.0",
					IOMMUGroup:         "42",
					preConfigureDriver: "vfio-pci",
				}},
			},
			vfioManager: &VfioPciManager{iommuFDEnabled: iommuFDEnabled},
		}
		return state, root
	}
	nodePaths := func(pd PreparedDevices) []string {
		require.Len(t, pd, 1)
		var paths []string
		for _, n := range pd[0].ContainerEdits.DeviceNodes {
			paths = append(paths, n.Path)
		}
		return paths
	}

	t.Run("no iommu field defaults to legacy", func(t *testing.T) {
		state, root := setup(t, true)
		pd, err := state.prepareDevices(vfioClaim(dev, ""))
		require.NoError(t, err)
		assert.Equal(t, []string{
			filepath.Join(root, "dev/vfio/42"), filepath.Join(root, "dev/vfio/vfio"),
		}, nodePaths(pd))
	})

	t.Run("PreferIommuFD then legacy re-prepare does not reuse cdev", func(t *testing.T) {
		state, root := setup(t, true)
		pd, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"PreferIommuFD"}`))
		require.NoError(t, err)
		assert.Equal(t, []string{
			filepath.Join(root, "dev/vfio/devices/vfio5"), filepath.Join(root, "dev/vfio/vfio"), filepath.Join(root, "dev/iommu"),
		}, nodePaths(pd))

		require.NoError(t, state.unprepareDevices("claim-uid", pd))
		assert.Equal(t, "", state.allocatable[dev].Vfio.IommuFDCdev)

		pd, err = state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"LegacyOnly"}`))
		require.NoError(t, err)
		assert.Equal(t, []string{
			filepath.Join(root, "dev/vfio/42"), filepath.Join(root, "dev/vfio/vfio"),
		}, nodePaths(pd))
	})

	t.Run("PreferIommuFD falls back when host lacks IOMMUFD", func(t *testing.T) {
		state, root := setup(t, false)
		pd, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"PreferIommuFD"}`))
		require.NoError(t, err)
		assert.Equal(t, []string{
			filepath.Join(root, "dev/vfio/42"), filepath.Join(root, "dev/vfio/vfio"),
		}, nodePaths(pd))
	})

	t.Run("RequireIommuFD fails when host lacks IOMMUFD", func(t *testing.T) {
		state, _ := setup(t, false)
		_, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"RequireIommuFD"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "IOMMUFD required")
		assert.NotNil(t, state.allocatable[dev].Vfio, "pre-bound device stays VFIO after rollback")
	})

	t.Run("PreferIommuFD falls back when cdev node is missing", func(t *testing.T) {
		state, root := setup(t, true, "dev/vfio/42", "dev/vfio/vfio", "dev/iommu")
		pd, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"PreferIommuFD"}`))
		require.NoError(t, err)
		assert.Equal(t, []string{
			filepath.Join(root, "dev/vfio/42"), filepath.Join(root, "dev/vfio/vfio"),
		}, nodePaths(pd))
	})

	t.Run("RequireIommuFD fails when cdev node is missing", func(t *testing.T) {
		state, _ := setup(t, true, "dev/vfio/42", "dev/vfio/vfio", "dev/iommu")
		_, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"RequireIommuFD"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cdev node")
	})

	t.Run("PreferIommuFD fallback fails when legacy group node is missing", func(t *testing.T) {
		state, _ := setup(t, false, "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu")
		_, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"PreferIommuFD"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "dev/vfio/42")
	})

	t.Run("LegacyOnly fails when /dev/vfio/vfio is missing", func(t *testing.T) {
		state, _ := setup(t, true, "dev/vfio/42")
		_, err := state.prepareDevices(vfioClaim(dev, ""))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "common VFIO CDI edits")
	})

	t.Run("invalid policy is rejected by Validate", func(t *testing.T) {
		state, _ := setup(t, true)
		_, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"Bogus"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error validating VFIO config")
	})

	t.Run("unknown iommu field is rejected by strict decoding", func(t *testing.T) {
		state, _ := setup(t, true)
		_, err := state.prepareDevices(vfioClaim(dev, `{"backendPolicy":"LegacyOnly","enableAPIDevice":true}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error getting opaque device configs")
	})
}

// setupConvertibleGPU creates a regular amdgpu-bound GPU in a fake sysfs, with
// an IOMMU group, a vfio cdev entry that appears after bind, and the given
// /dev nodes. It returns a DeviceState that lists the device as an AmdGpu, so
// a VfioDeviceConfig claim converts it to VFIO during prepare.
func setupConvertibleGPU(t *testing.T, iommuFDEnabled bool, nodes ...string) (*DeviceState, string) {
	t.Helper()
	root := setupFakeVfioSysfs(t)
	const addr = "0000:0d:00.0"
	createPCIDevice(t, root, addr, "amdgpu")
	createDriverDir(t, root, "amdgpu")
	createDriverDir(t, root, "vfio-pci")
	devDir := filepath.Join(root, "sys/bus/pci/devices", addr)
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/42", filepath.Join(devDir, "iommu_group")))
	require.NoError(t, os.MkdirAll(filepath.Join(devDir, "vfio-dev/vfio5"), 0755))
	for _, n := range nodes {
		createDevNode(t, root, n)
	}
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-0-128": {AmdGpu: &AmdGpuInfo{PCIAddress: addr, cardIndex: 0, renderIndex: 128}},
		},
		vfioManager: &VfioPciManager{iommuFDEnabled: iommuFDEnabled},
	}
	return state, root
}

// assertRestoredGPU checks that a converted device is back to a plain AmdGpu
// and that no conversion is left recorded for the claim.
func assertRestoredGPU(t *testing.T, state *DeviceState, name string) {
	t.Helper()
	dev := state.allocatable[name]
	require.NotNil(t, dev)
	assert.NotNil(t, dev.AmdGpu, "device should be restored to AmdGpu")
	assert.Nil(t, dev.Vfio, "device should not remain VFIO")
	assert.Equal(t, consts.AmdGpuDeviceType, dev.Type())
	assert.Empty(t, state.vfioConversions)
}

// TestPrepareDevices_ConvertedGPU covers claims that convert a regular GPU to
// VFIO, including every failure path that must undo the conversion.
func TestPrepareDevices_ConvertedGPU(t *testing.T) {
	enableVFIOPassthrough(t)
	allNodes := []string{"dev/vfio/42", "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu"}

	t.Run("RequireIommuFD succeeds and unprepare restores the GPU", func(t *testing.T) {
		state, root := setupConvertibleGPU(t, true, allNodes...)
		state.cdi = &CDIHandler{}

		pd, err := state.prepareDevices(vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`))
		require.NoError(t, err)
		require.Len(t, pd, 1)
		var paths []string
		for _, n := range pd[0].ContainerEdits.DeviceNodes {
			paths = append(paths, n.Path)
		}
		assert.Equal(t, []string{
			filepath.Join(root, "dev/vfio/devices/vfio5"), filepath.Join(root, "dev/vfio/vfio"), filepath.Join(root, "dev/iommu"),
		}, paths)
		assert.Equal(t, consts.VfioDeviceType, state.allocatable["gpu-0-128"].Type())
		bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
		require.NoError(t, err)
		assert.Equal(t, "0000:0d:00.0", string(bound))

		require.NoError(t, state.unprepareDevices("claim-uid", pd))
		assertRestoredGPU(t, state, "gpu-0-128")
	})

	t.Run("invalid policy restores the GPU without binding it", func(t *testing.T) {
		state, root := setupConvertibleGPU(t, true, allNodes...)

		_, err := state.prepareDevices(vfioClaim("gpu-0-128", `{"backendPolicy":"Bogus"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "error validating VFIO config")
		assertRestoredGPU(t, state, "gpu-0-128")
		bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
		require.NoError(t, err)
		assert.Empty(t, bound, "device must not be bound to vfio-pci")
	})

	t.Run("RequireIommuFD failure after bind restores the GPU", func(t *testing.T) {
		state, _ := setupConvertibleGPU(t, false, allNodes...)

		_, err := state.prepareDevices(vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "IOMMUFD required")
		assertRestoredGPU(t, state, "gpu-0-128")
	})

	t.Run("unallocatable later result restores an earlier conversion", func(t *testing.T) {
		state, _ := setupConvertibleGPU(t, true, allNodes...)

		_, err := state.prepareDevices(vfioClaimDevices("", "gpu-0-128", "no-such-device"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not allocatable")
		assertRestoredGPU(t, state, "gpu-0-128")
	})
}

func TestPrepareDevices_DoesNotConvertUnmatchedRequest(t *testing.T) {
	enableVFIOPassthrough(t)
	state, root, _ := newLifecycleState(t, false, "dev/vfio/42", "dev/vfio/vfio")

	const passthroughDevice = "gpu-vfio-1"
	const passthroughPCI = "0000:0e:00.0"
	createPCIDevice(t, root, passthroughPCI, consts.VFIODriverName)
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/43",
		filepath.Join(root, "sys/bus/pci/devices", passthroughPCI, "iommu_group")))
	createDevNode(t, root, "dev/vfio/43")
	state.allocatable[passthroughDevice] = &AllocatableDevice{Vfio: &AmdGpuVFIOInfo{
		PCIAddress:         passthroughPCI,
		IOMMUGroup:         "43",
		preConfigureDriver: consts.VFIODriverName,
	}}

	claim := vfioClaimDevices("", "gpu-0-128", passthroughDevice)
	claim.Status.Allocation.Devices.Results[0].Request = "compute"
	claim.Status.Allocation.Devices.Results[1].Request = "passthrough"
	claim.Status.Allocation.Devices.Config[0].Requests = []string{"passthrough"}

	devices, err := state.Prepare(claim)
	if err != nil {
		// The test host may not have /dev/kfd and the GPU device nodes needed
		// to finish the default compute config. Prepare must still roll back
		// without converting the unmatched compute allocation.
		assert.Equal(t, consts.AmdGpuDeviceType, state.allocatable["gpu-0-128"].Type(),
			"a VFIO config scoped to passthrough must not convert the compute GPU")
		assert.Empty(t, state.vfioConversions)
		require.NoError(t, state.Unprepare("claim-uid"))
		return
	}

	require.Len(t, devices, 2, "both request-scoped allocations must be prepared")
	require.NoError(t, state.Unprepare("claim-uid"))
	assert.Equal(t, consts.AmdGpuDeviceType, state.allocatable["gpu-0-128"].Type())
}

// newLifecycleState returns a converted-GPU DeviceState wired to a real CDI
// handler and checkpoint manager in temp dirs, as NewDeviceState would.
func newLifecycleState(t *testing.T, iommuFDEnabled bool, nodes ...string) (*DeviceState, string, string) {
	t.Helper()
	state, root := setupConvertibleGPU(t, iommuFDEnabled, nodes...)

	cdiRoot := t.TempDir()
	cdi, err := NewCDIHandler(&Config{flags: &Flags{cdiRoot: cdiRoot, nodeName: "node"}})
	require.NoError(t, err)
	state.cdi = cdi

	cm, err := checkpointmanager.NewCheckpointManager(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, cm.CreateCheckpoint(DriverPluginCheckpointFile, newCheckpoint()))
	state.checkpointManager = cm
	return state, root, cdiRoot
}

func claimSpecFiles(t *testing.T, cdiRoot string) []string {
	t.Helper()
	entries, err := os.ReadDir(cdiRoot)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestPrepareUnprepare_VfioLifecycle drives Prepare and Unprepare end to end:
// claim decode, GPU->VFIO conversion, CDI spec file, checkpoint, idempotent
// re-prepare, and cleanup.
func TestPrepareUnprepare_VfioLifecycle(t *testing.T) {
	enableVFIOPassthrough(t)
	state, root, cdiRoot := newLifecycleState(t, true,
		"dev/vfio/42", "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu")
	claim := vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`)

	devices, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, devices, 1)
	assert.Equal(t, "gpu-0-128", devices[0].DeviceName)

	files := claimSpecFiles(t, cdiRoot)
	require.Len(t, files, 1)
	spec, err := cdiapi.ReadSpec(filepath.Join(cdiRoot, files[0]), 0)
	require.NoError(t, err)
	require.Len(t, spec.Devices, 1)
	var paths []string
	for _, n := range spec.Devices[0].ContainerEdits.DeviceNodes {
		paths = append(paths, n.Path)
	}
	assert.Equal(t, []string{
		filepath.Join(root, "dev/vfio/devices/vfio5"), filepath.Join(root, "dev/vfio/vfio"), filepath.Join(root, "dev/iommu"),
	}, paths)

	cp := newCheckpoint()
	require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
	assert.Contains(t, cp.V1.PreparedClaims, "claim-uid")

	// A repeated Prepare is served from the checkpoint.
	again, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, again, 1)
	assert.Equal(t, devices[0].DeviceName, again[0].DeviceName)
	assert.Equal(t, devices[0].PoolName, again[0].PoolName)
	assert.Equal(t, devices[0].RequestNames, again[0].RequestNames)
	assert.Equal(t, devices[0].CdiDeviceIds, again[0].CdiDeviceIds)

	require.NoError(t, state.Unprepare("claim-uid"))
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
	cp = newCheckpoint()
	require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
	assert.NotContains(t, cp.V1.PreparedClaims, "claim-uid")
	assertRestoredGPU(t, state, "gpu-0-128")
}

// TestPrepare_CDIWriteFailureRestoresGPU checks that a failure after
// prepareDevices succeeds still undoes the GPU->VFIO conversion.
func TestPrepare_CDIWriteFailureRestoresGPU(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions are not enforced for root")
	}
	enableVFIOPassthrough(t)
	state, _, cdiRoot := newLifecycleState(t, true,
		"dev/vfio/42", "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu")
	require.NoError(t, os.Chmod(cdiRoot, 0500))
	t.Cleanup(func() { _ = os.Chmod(cdiRoot, 0700) })

	_, err := state.Prepare(vfioClaim("gpu-0-128", `{"backendPolicy":"PreferIommuFD"}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CDI spec file")
	assertRestoredGPU(t, state, "gpu-0-128")
}

func seedPreparedClaim(t *testing.T, state *DeviceState, claimUID, pool, device string) {
	t.Helper()
	cp := newCheckpoint()
	require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
	cp.V1.PreparedClaims[claimUID] = PreparedDevices{{
		Device: drapbv1.Device{RequestNames: []string{"gpu"}, PoolName: pool, DeviceName: device},
	}}
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))
}

// A scheduler can write the same exclusive device into two claims (e.g. a
// force-deleted pod whose container still runs). Prepare must refuse the second
// claim before touching the device, and accept it once the first is unprepared.
func TestPrepare_RejectsDevicePreparedForAnotherClaim(t *testing.T) {
	enableVFIOPassthrough(t)
	state, root, cdiRoot := newLifecycleState(t, true,
		"dev/vfio/42", "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu")
	seedPreparedClaim(t, state, "claim-a", "node", "gpu-0-128")
	claim := vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`)

	_, err := state.Prepare(claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "gpu-0-128")
	assert.Contains(t, err.Error(), "claim-a")

	assertRestoredGPU(t, state, "gpu-0-128")
	bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
	require.NoError(t, err)
	assert.Empty(t, bound, "a rejected claim must not bind the device")
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
	cp := newCheckpoint()
	require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
	assert.NotContains(t, cp.V1.PreparedClaims, "claim-uid")

	require.NoError(t, state.Unprepare("claim-a"))
	devices, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, devices, 1)
	assert.Equal(t, "gpu-0-128", devices[0].DeviceName)
}

// A reboot rebinds a converted GPU to amdgpu, and startup recovery drops its
// conversion record. Prepare of the checkpointed claim must convert and bind
// the GPU again and write the VFIO nodes as they are now, not the saved ones.
// A checkpoint from before boot IDs were recorded, with its spec gone, counts
// as an earlier boot.
func TestPrepare_VfioClaimFromEarlierBootIsConfiguredAgain(t *testing.T) {
	for name, bootID := range map[string]string{"earlier boot": earlierBoot, "no boot ID": ""} {
		t.Run(name, func(t *testing.T) {
			enableVFIOPassthrough(t)
			state, root, cdiRoot := newLifecycleState(t, true, allVfioNodes...)
			state.bootID = thisBoot
			claim := vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`)
			stale := &PreparedDevice{
				Device: drapbv1.Device{RequestNames: []string{"gpu"}, PoolName: "node", DeviceName: "gpu-0-128"},
				ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{
					DeviceNodes: []*cdispec.DeviceNode{{Path: "/dev/vfio/41", HostPath: "/dev/vfio/41", Type: "c", Major: 509, Permissions: "rwm"}},
				}},
				BootID: bootID,
			}
			if bootID != "" {
				stale.Identity = convertAddr
			}
			cp := newCheckpoint()
			cp.V1.PreparedClaims["claim-uid"] = PreparedDevices{stale}
			require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))

			devices, err := state.Prepare(claim)
			require.NoError(t, err)
			require.Len(t, devices, 1)

			bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
			require.NoError(t, err)
			assert.Contains(t, string(bound), convertAddr)
			assert.Equal(t, consts.VfioDeviceType, state.allocatable["gpu-0-128"].Type())

			spec := readClaimSpec(t, cdiRoot)
			require.Len(t, spec.Devices, 1)
			var paths []string
			for _, n := range spec.Devices[0].ContainerEdits.DeviceNodes {
				paths = append(paths, n.Path)
			}
			assert.Equal(t, []string{
				filepath.Join(root, "dev/vfio/devices/vfio5"), filepath.Join(root, "dev/vfio/vfio"), filepath.Join(root, "dev/iommu"),
			}, paths)

			cp = newCheckpoint()
			require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
			require.Len(t, cp.V1.PreparedClaims["claim-uid"], 1)
			assert.Equal(t, thisBoot, cp.V1.PreparedClaims["claim-uid"][0].BootID)
			assert.Equal(t, convertAddr, cp.V1.PreparedClaims["claim-uid"][0].Identity)
			assert.Contains(t, cp.V1.VfioConversions["claim-uid"], "gpu-0-128")
		})
	}
}

// After a reboot, a claim from the earlier boot can name a device that is now
// another GPU, here one converted to VFIO for another claim. Unprepare must
// release the claim without rebinding that GPU.
func TestUnprepare_ClaimFromEarlierBootLeavesRenamedDeviceAlone(t *testing.T) {
	enableVFIOPassthrough(t)
	state, root, _ := newLifecycleState(t, true, allVfioNodes...)
	state.bootID = thisBoot
	_, err := state.Prepare(vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`))
	require.NoError(t, err)
	setPCIDriver(t, root, convertAddr, "vfio-pci")

	cp := readCheckpoint(t, state)
	cp.V1.PreparedClaims["claim-old"] = PreparedDevices{{
		Device:   drapbv1.Device{RequestNames: []string{"gpu"}, PoolName: "node", DeviceName: "gpu-0-128"},
		BootID:   earlierBoot,
		Identity: "0000:0c:00.0",
	}}
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))

	require.NoError(t, state.Unprepare("claim-old"))

	bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/amdgpu/bind"))
	require.NoError(t, err)
	assert.Empty(t, bound, "the other claim's GPU must stay on vfio-pci")
	assert.Equal(t, consts.VfioDeviceType, state.allocatable["gpu-0-128"].Type())
	assert.Contains(t, state.vfioConversions["claim-uid"], "gpu-0-128")
	cp = readCheckpoint(t, state)
	assert.NotContains(t, cp.V1.PreparedClaims, "claim-old")
	assert.Contains(t, cp.V1.PreparedClaims, "claim-uid")
}

const thisBoot, earlierBoot = "boot-2", "boot-1"

// newCheckpointedState returns a DeviceState in boot thisBoot with one GPU,
// gpu-1-128 at 0000:c3:00.0, a CDI dir, and an empty checkpoint.
func newCheckpointedState(t *testing.T) (*DeviceState, string) {
	t.Helper()
	cdiRoot := t.TempDir()
	cdi, err := NewCDIHandler(&Config{flags: &Flags{cdiRoot: cdiRoot, nodeName: "node"}})
	require.NoError(t, err)
	cm, err := checkpointmanager.NewCheckpointManager(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, cm.CreateCheckpoint(DriverPluginCheckpointFile, newCheckpoint()))
	return &DeviceState{
		cdi:               cdi,
		checkpointManager: cm,
		nodeName:          "node",
		bootID:            thisBoot,
		allocatable: AllocatableDevices{
			"gpu-1-128": {AmdGpu: &AmdGpuInfo{PCIAddress: "0000:c3:00.0", cardIndex: 1, renderIndex: 128}},
		},
	}, cdiRoot
}

// checkpointClaim records device as prepared for claimUID, and returns a claim
// allocated that device.
func checkpointClaim(t *testing.T, state *DeviceState, claimUID string, device *PreparedDevice) *resourceapi.ResourceClaim {
	t.Helper()
	cp := newCheckpoint()
	require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
	cp.V1.PreparedClaims[claimUID] = PreparedDevices{device}
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(claimUID)},
		Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
				{Request: "gpu", Driver: consts.DriverName, Pool: "node", Device: device.DeviceName},
			}},
		}},
	}
}

func preparedGPU(name, bootID string, card, renderD int64) *PreparedDevice {
	return &PreparedDevice{
		Device: drapbv1.Device{RequestNames: []string{"gpu"}, PoolName: "node", DeviceName: name},
		ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{
			DeviceNodes: []*cdispec.DeviceNode{
				{Path: "/dev/kfd", HostPath: "/dev/kfd", Type: "c", Major: 235, Permissions: "rwm"},
				{Path: fmt.Sprintf("/dev/dri/card%d", card), HostPath: fmt.Sprintf("/dev/dri/card%d", card), Type: "c", Major: 226, Minor: card, Permissions: "rwm"},
				{Path: fmt.Sprintf("/dev/dri/renderD%d", renderD), HostPath: fmt.Sprintf("/dev/dri/renderD%d", renderD), Type: "c", Major: 226, Minor: renderD, Permissions: "rwm"},
			},
		}},
		BootID: bootID,
	}
}

func readClaimSpec(t *testing.T, cdiRoot string) *cdiapi.Spec {
	t.Helper()
	files := claimSpecFiles(t, cdiRoot)
	require.Len(t, files, 1)
	spec, err := cdiapi.ReadSpec(filepath.Join(cdiRoot, files[0]), 0)
	require.NoError(t, err)
	return spec
}

// The checkpoint survives a restart of the plugin or kubelet; a claim prepared
// in this boot is served from it, and its spec is rewritten only if missing.
func TestPrepare_ClaimFromThisBootRewritesMissingCDISpec(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	device := preparedGPU("gpu-1-128", thisBoot, 1, 128)
	device.CdiDeviceIds = state.cdi.GetClaimDevices("claim-uid", []*PreparedDevice{device})
	claim := checkpointClaim(t, state, "claim-uid", device)

	devices, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, devices, 1)

	spec := readClaimSpec(t, cdiRoot)
	require.Len(t, spec.Devices, 1)
	assert.Equal(t, cdiKind+"="+spec.Devices[0].Name, devices[0].CdiDeviceIds[1])
	var paths []string
	for _, n := range spec.Devices[0].ContainerEdits.DeviceNodes {
		paths = append(paths, n.HostPath)
	}
	assert.Equal(t, []string{"/dev/kfd", "/dev/dri/card1", "/dev/dri/renderD128"}, paths)
}

func TestPrepare_ClaimFromThisBootKeepsExistingCDISpec(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	device := preparedGPU("gpu-1-128", thisBoot, 1, 128)
	device.CdiDeviceIds = state.cdi.GetClaimDevices("claim-uid", []*PreparedDevice{device})
	claim := checkpointClaim(t, state, "claim-uid", device)
	require.NoError(t, state.cdi.CreateClaimSpecFile("claim-uid", PreparedDevices{device}))
	files := claimSpecFiles(t, cdiRoot)
	before, err := os.ReadFile(filepath.Join(cdiRoot, files[0]))
	require.NoError(t, err)

	devices, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, devices, 1)
	assert.Equal(t, device.CdiDeviceIds, devices[0].CdiDeviceIds)
	assert.Equal(t, files, claimSpecFiles(t, cdiRoot))
	after, err := os.ReadFile(filepath.Join(cdiRoot, files[0]))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

// A rewritten spec names a partition share with its slot, so the IDs returned
// must too, even when the checkpoint stored IDs from an older naming.
func TestPrepare_PartitionShareFromThisBootRewritesSlotName(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	slot := 2
	device := preparedGPU("gpu-0-cpx-nps1", thisBoot, 5, 133)
	device.PartitionSlot = &slot
	device.CdiDeviceIds = []string{"k8s.gpu.amd.com/gpu=common", "k8s.gpu.amd.com/gpu=claim-uid-gpu-0-cpx-nps1"}
	claim := checkpointClaim(t, state, "claim-uid", device)

	devices, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, devices, 1)

	spec := readClaimSpec(t, cdiRoot)
	require.Len(t, spec.Devices, 1)
	assert.Equal(t, "claim-uid-gpu-0-cpx-nps1-slot2", spec.Devices[0].Name)
	assert.Equal(t, []string{"k8s.gpu.amd.com/gpu=common", "k8s.gpu.amd.com/gpu=claim-uid-gpu-0-cpx-nps1-slot2"}, devices[0].CdiDeviceIds)
}

// Device names follow enumeration order: after a reboot with a GPU missing,
// gpu-1-128 can be another GPU. Prepare must fail rather than hand it over.
func TestPrepare_ClaimFromEarlierBootFailsWhenDeviceMoved(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	device := preparedGPU("gpu-1-128", earlierBoot, 1, 128)
	device.Identity = "0000:c4:00.0"
	claim := checkpointClaim(t, state, "claim-uid", device)

	_, err := state.Prepare(claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0000:c4:00.0")
	assert.Contains(t, err.Error(), "0000:c3:00.0")
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
}

// A partition and the whole GPU share a PCI address. A claim on a CPX
// partition whose GPU comes back in SPX, where the same name is now the whole
// GPU, must fail Prepare too.
func TestPrepare_PartitionFromEarlierBootFailsWhenProfileChanged(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	device := preparedGPU("gpu-1-128", earlierBoot, 1, 128)
	device.Identity = "0000:c3:00.0 cpx_nps1"
	claim := checkpointClaim(t, state, "claim-uid", device)
	state.allocatable["gpu-1-128"].AmdGpu.PartitionProfile = "spx_nps1"

	_, err := state.Prepare(claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0000:c3:00.0 cpx_nps1")
	assert.Contains(t, err.Error(), "0000:c3:00.0 spx_nps1")
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
}

// Every partition after the first is keyed by its amdgpu_xcp node, so its
// identity must come from the parent GPU's PCI address, not the key.
func TestPrepare_XCPPartitionFromEarlierBootFailsWhenDeviceMoved(t *testing.T) {
	const bdf = "0000:e3:00.0"
	partition := func(card, render int) map[string]interface{} {
		return map[string]interface{}{
			"pciAddr": bdf, "card": card, "renderD": render,
			"computePartitionType": "cpx", "memoryPartitionType": "nps1",
			"kfdID": "123", "deviceID": "0x75a0", "driverVersion": "7.2.3",
			"productName": "MI350P", "numaNode": 1, "vramBytes": uint64(1 << 30),
		}
	}
	entries := map[string]map[string]interface{}{
		bdf:            partition(1, 128),
		"amdgpu_xcp_0": partition(2, 129),
		"amdgpu_xcp_1": partition(3, 130),
	}
	state, cdiRoot := newCheckpointedState(t)
	devices, _, _, err := enumerateAMDGPUs(entries, false, nil, deviceattribute.WithFSFromRoot(t.TempDir()))
	require.NoError(t, err)
	state.allocatable = devices
	require.Len(t, state.allocatable, 3)
	for _, name := range []string{"gpu-1-128", "gpu-2-129", "gpu-3-130"} {
		require.Equal(t, consts.AmdPartitionDeviceType, state.allocatable[name].Type(), name)
		assert.Equal(t, bdf+" cpx_nps1", state.allocatable[name].Identity(), name)
	}

	device := preparedGPU("gpu-2-129", earlierBoot, 2, 129)
	device.Identity = "0000:e4:00.0 cpx_nps1"
	_, err = state.Prepare(checkpointClaim(t, state, "claim-uid", device))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0000:e4:00.0 cpx_nps1")
	assert.Contains(t, err.Error(), bdf+" cpx_nps1")
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
}

// A claim checkpointed by a driver that predates boot IDs records neither a
// boot ID nor a PCI address. Startup records both while the claim's spec shows
// it is from this boot, so after the next reboot a device name that now refers
// to another GPU fails Prepare instead of being prepared by name.
func TestRecordCurrentBoot_ClaimFromOlderDriverIsCheckedAfterReboot(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	claim := checkpointClaim(t, state, "claim-uid", preparedGPU("gpu-1-128", "", 1, 128))
	cp := readCheckpoint(t, state)
	require.NoError(t, state.cdi.CreateClaimSpecFile("claim-uid", cp.V1.PreparedClaims["claim-uid"]))

	require.True(t, state.recordCurrentBoot(cp.V1.PreparedClaims))
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))
	recorded := readCheckpoint(t, state).V1.PreparedClaims["claim-uid"][0]
	assert.Equal(t, thisBoot, recorded.BootID)
	assert.Equal(t, "0000:c3:00.0", recorded.Identity)

	require.NoError(t, state.cdi.DeleteClaimSpecFile("claim-uid"))
	state.bootID = "boot-3"
	state.allocatable["gpu-1-128"].AmdGpu.PCIAddress = "0000:c4:00.0"
	_, err := state.Prepare(claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "0000:c3:00.0")
	assert.Contains(t, err.Error(), "0000:c4:00.0")
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
}

// Without its spec, a claim from an older driver can't be placed in this boot,
// so startup leaves it to be prepared again by name.
func TestRecordCurrentBoot_LeavesClaimWithoutSpec(t *testing.T) {
	state, _ := newCheckpointedState(t)
	checkpointClaim(t, state, "claim-uid", preparedGPU("gpu-1-128", "", 1, 128))
	cp := readCheckpoint(t, state)

	assert.False(t, state.recordCurrentBoot(cp.V1.PreparedClaims))
	assert.Empty(t, cp.V1.PreparedClaims["claim-uid"][0].BootID)
	assert.Empty(t, cp.V1.PreparedClaims["claim-uid"][0].Identity)
}

// A reboot resets partition modes, so a partition share from an earlier boot
// goes through ApplyPartition again instead of being served from the
// checkpoint. Here no GPU can be partitioned, so the apply fails.
func TestPrepare_PartitionShareFromEarlierBootAppliesPartitionAgain(t *testing.T) {
	state, cdiRoot := newCheckpointedState(t)
	const addr = "0000:ee:00.0"
	state.allocatable = AllocatableDevices{
		"gpu-0-cpx-nps1": {SyntheticPartition: &SyntheticPartitionDevice{
			GPUIndex: 0, ComputePartition: consts.ComputePartitionCPX, MemoryPartition: consts.MemoryPartitionNPS1,
			PartitionCount: 8, PCIAddress: addr,
		}},
	}
	state.syntheticPartition = true
	state.partitionState = NewPartitionState(map[int]string{0: addr}, nil, state.allocatable, false, nil)
	slot := 2
	device := preparedGPU("gpu-0-cpx-nps1", earlierBoot, 5, 133)
	device.PartitionSlot = &slot
	device.Identity = addr
	claim := checkpointClaim(t, state, "claim-uid", device)

	_, err := state.Prepare(claim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error applying partition for device gpu-0-cpx-nps1")
	assert.Empty(t, claimSpecFiles(t, cdiRoot))
	assert.False(t, state.partitionState.HasReservation("claim-uid"))
}

func TestValidateNoOverlappingPreparedDevices(t *testing.T) {
	shareID := types.UID("3f1c2b7e-0000-4000-8000-000000000001")
	const gib = int64(1 << 30)
	state := &DeviceState{allocatable: AllocatableDevices{
		"gpu-41-169":     {AmdGpu: &AmdGpuInfo{cardIndex: 41, renderIndex: 169, MemoryBytes: uint64(16 * gib)}},
		"gpu-49-177":     {AmdGpu: &AmdGpuInfo{cardIndex: 49, renderIndex: 177, MemoryBytes: uint64(16 * gib), AllowSharing: true}},
		"gpu-57-185":     {AmdGpu: &AmdGpuInfo{cardIndex: 57, renderIndex: 185, MemoryBytes: uint64(16 * gib), AllowSharing: true}},
		"gpu-73-201":     {AmdGpu: &AmdGpuInfo{cardIndex: 73, renderIndex: 201, MemoryBytes: uint64(16 * gib)}},
		"gpu-0-cpx-nps1": {SyntheticPartition: &SyntheticPartitionDevice{ComputePartition: consts.ComputePartitionCPX, MemoryPartition: consts.MemoryPartitionNPS1, PartitionCount: 8}},
	}}
	prepared := PreparedClaims{
		"claim-a": {
			{Device: drapbv1.Device{PoolName: "node", DeviceName: "gpu-41-169"}},
			{Device: drapbv1.Device{PoolName: "node", DeviceName: "gpu-49-177"}, GPUShareID: "share-a"},
			{Device: drapbv1.Device{PoolName: "node", DeviceName: "gpu-0-cpx-nps1"}},
		},
		// Holds the GPU alone, as a claim prepared before the gate was turned on does.
		"claim-c": {{Device: drapbv1.Device{PoolName: "node", DeviceName: "gpu-57-185"}}},
		// A share prepared before the gate was turned off.
		"claim-d": {{Device: drapbv1.Device{PoolName: "node", DeviceName: "gpu-73-201"}, GPUShareID: "share-d"}},
	}
	claimWith := func(uid string, result resourceapi.DeviceRequestAllocationResult) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)},
			Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{result}},
			}},
		}
	}
	result := func(pool, device string) resourceapi.DeviceRequestAllocationResult {
		return resourceapi.DeviceRequestAllocationResult{Request: "gpu", Driver: consts.DriverName, Pool: pool, Device: device}
	}
	share := func(device string, memory int64) resourceapi.DeviceRequestAllocationResult {
		r := result("node", device)
		r.ShareID = &shareID
		if memory > 0 {
			r.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{"memory": *resource.NewQuantity(memory, resource.BinarySI)}
		}
		return r
	}

	tests := []struct {
		name      string
		claim     *resourceapi.ResourceClaim
		wantOwner string
	}{
		{"same device in another claim", claimWith("claim-b", result("node", "gpu-41-169")), "claim-a"},
		{"different device", claimWith("claim-b", result("node", "gpu-65-193")), ""},
		{"same device name in another pool", claimWith("claim-b", result("other-node", "gpu-41-169")), ""},
		{"same claim", claimWith("claim-a", result("node", "gpu-41-169")), ""},
		{"another driver's device", claimWith("claim-b", resourceapi.DeviceRequestAllocationResult{
			Request: "gpu", Driver: "gpu.example.com", Pool: "node", Device: "gpu-41-169"}), ""},
		{"share of a synthetic-partition device", claimWith("claim-b", share("gpu-0-cpx-nps1", 0)), ""},
		{"share ID on a GPU not published for sharing", claimWith("claim-b", share("gpu-41-169", 4*gib)), "claim-a"},
		{"share beside another share", claimWith("claim-b", share("gpu-49-177", 4*gib)), ""},
		{"all memory beside a share", claimWith("claim-b", share("gpu-49-177", 16*gib)), "claim-a"},
		{"no consumed capacity beside a share", claimWith("claim-b", share("gpu-49-177", 0)), "claim-a"},
		{"share beside a claim that holds the GPU alone", claimWith("claim-b", share("gpu-57-185", 4*gib)), "claim-c"},
		{"claim without a share ID beside a share", claimWith("claim-b", result("node", "gpu-73-201")), "claim-d"},
		{"unallocated claim", &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "claim-b"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := state.validateNoOverlappingPreparedDevices(tt.claim, prepared)
			if tt.wantOwner != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantOwner)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// Converting a GPU to VFIO takes it from every claim using it, so a claim that
// holds only a memory share of a shared GPU must not convert it. A claim that
// consumed all of the GPU's memory holds it alone and may.
func TestPrepareDevices_VfioOnSharedGPU(t *testing.T) {
	enableVFIOPassthrough(t)
	allNodes := []string{"dev/vfio/42", "dev/vfio/vfio", "dev/vfio/devices/vfio5", "dev/iommu"}
	shareID := types.UID("3f1c2b7e-0000-4000-8000-000000000001")
	sharedClaim := func(memory string) *resourceapi.ResourceClaim {
		claim := vfioClaim("gpu-0-128", `{"backendPolicy":"RequireIommuFD"}`)
		result := &claim.Status.Allocation.Devices.Results[0]
		result.ShareID = &shareID
		result.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{"memory": resource.MustParse(memory)}
		return claim
	}

	t.Run("a share is refused and the GPU is left alone", func(t *testing.T) {
		state, root := setupConvertibleGPU(t, true, allNodes...)
		state.cdi = &CDIHandler{}
		gpu := state.allocatable["gpu-0-128"].AmdGpu
		gpu.MemoryBytes, gpu.AllowSharing = 16<<30, true

		_, err := state.prepareDevices(sharedClaim("4Gi"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "shared with other claims")

		assertRestoredGPU(t, state, "gpu-0-128")
		bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
		require.NoError(t, err)
		assert.Empty(t, bound)
	})

	t.Run("all of the GPU's memory converts it", func(t *testing.T) {
		state, _ := setupConvertibleGPU(t, true, allNodes...)
		state.cdi = &CDIHandler{}
		gpu := state.allocatable["gpu-0-128"].AmdGpu
		gpu.MemoryBytes, gpu.AllowSharing = 16<<30, true

		pd, err := state.prepareDevices(sharedClaim("16Gi"))
		require.NoError(t, err)
		require.Len(t, pd, 1)
		assert.Empty(t, pd[0].GPUShareID)
		assert.Equal(t, consts.VfioDeviceType, state.allocatable["gpu-0-128"].Type())
		require.NoError(t, state.unprepareDevices("claim-uid", pd))
		assertRestoredGPU(t, state, "gpu-0-128")
	})
}

func TestUnprepareAfterRestartWithMissingPartitionProfile(t *testing.T) {
	const pci, name, uid = "0000:05:00.0", "gpu-0-cpx-nps1", "claim-a"
	require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=true"))
	t.Cleanup(func() { require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=false")) })
	stubGPUs(t, map[string]map[string]interface{}{pci: profileGPU(pci)})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: {{Compute: "spx", Memory: "nps1", PartitionCount: 1}}})

	config := &Config{flags: &Flags{nodeName: "node", cdiRoot: t.TempDir(), kubeletPluginsDirectoryPath: t.TempDir()}}
	cm, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
	require.NoError(t, err)
	cp := newCheckpoint()
	cp.V1.ActiveMemoryMode = "nps1"
	cp.V1.GPUComputeModes = map[int]string{0: "cpx"}
	cp.V1.AssignedSlots = map[int]map[string]int{0: {}}
	for i, share := range testShares(uid, name, name) {
		cp.V1.PreparedClaims[uid] = append(cp.V1.PreparedClaims[uid], &PreparedDevice{
			Device: drapbv1.Device{DeviceName: name}, ShareKey: share.ShareKey, PartitionSlot: &i,
		})
		cp.V1.AssignedSlots[0][share.ShareKey] = i
	}
	require.NoError(t, cm.CreateCheckpoint(DriverPluginCheckpointFile, cp))

	state, err := NewDeviceState(config)
	require.NoError(t, err)
	require.NotContains(t, state.allocatable, name)
	require.Equal(t, 2, state.partitionState.totalAllocCount)
	require.NoError(t, state.Unprepare(uid))
	require.Zero(t, state.partitionState.totalAllocCount)
	require.Empty(t, state.partitionState.gpuAllocCounts)
	saved := readCheckpoint(t, state).V1
	require.Empty(t, saved.PreparedClaims)
	require.Empty(t, saved.AssignedSlots)
	require.Empty(t, saved.GPUComputeModes)
	require.Empty(t, saved.ActiveMemoryMode)
}

func TestStartupDiscoveryDuringReload(t *testing.T) {
	const a, b = "0000:05:00.0", "0000:06:00.0"
	require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=true"))
	t.Cleanup(func() { require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=false")) })
	for _, scenario := range []string{"SMI unavailable", "no GPUs", "missing reserved GPU", "no marker", "expired marker"} {
		t.Run(scenario, func(t *testing.T) {
			config := &Config{flags: &Flags{nodeName: "node", cdiRoot: t.TempDir(), kubeletPluginsDirectoryPath: t.TempDir()}}
			cm, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
			require.NoError(t, err)
			cp := newCheckpoint()
			if scenario != "no marker" {
				triggered := time.Now().Add(-kmmReloadDeadline + 12*time.Second)
				if scenario == "expired marker" {
					triggered = time.Now().Add(-kmmReloadDeadline)
				}
				cp.V1.MemoryReload = &MemoryReloadMarker{Mode: "nps1", TriggeredAtUnix: triggered.Unix()}
				cp.V1.GPUComputeModes = map[int]string{0: "cpx"}
				cp.V1.AssignedSlots = map[int]map[string]int{0: {"claim/share": 0}}
				if scenario == "missing reserved GPU" {
					cp.V1.GPUPCIAddresses = map[int]string{0: a, 1: b}
				}
				require.NoError(t, cm.CreateCheckpoint(DriverPluginCheckpointFile, cp))
			}

			gpus := map[string]map[string]interface{}{a: profileGPU(a), b: profileGPU(b)}
			stubGPUs(t, gpus)
			stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350PProfiles, 1: mi350PProfiles})
			// The first snapshot is taken while the module is being loaded.
			readyGPUs, readyProfiles := getAMDGPUs, initPartitionConfigs
			getAMDGPUs = func() map[string]map[string]interface{} {
				getAMDGPUs = readyGPUs
				switch scenario {
				case "no GPUs":
					return nil
				case "missing reserved GPU":
					return map[string]map[string]interface{}{b: gpus[b]}
				default:
					return gpus
				}
			}
			initPartitionConfigs = func(addresses map[int]string) (map[int][]consts.PartitionConfig, error) {
				initPartitionConfigs = readyProfiles
				switch len(addresses) {
				case 1:
					// b was GPU 1 before a disappeared during the reload.
					require.Equal(t, map[int]string{1: b}, addresses)
					return map[int][]consts.PartitionConfig{1: mi350PProfiles}, nil
				default:
					return nil, errors.New("SMI unavailable")
				}
			}
			state, err := NewDeviceState(config)
			if scenario == "no marker" || scenario == "expired marker" {
				require.ErrorContains(t, err, "SMI unavailable")
				if scenario == "expired marker" {
					saved := newCheckpoint()
					require.NoError(t, cm.GetCheckpoint(DriverPluginCheckpointFile, saved))
					require.Nil(t, saved.V1.MemoryReload)
					require.Equal(t, cp.V1.AssignedSlots, saved.V1.AssignedSlots)
				}
				return
			}
			require.NoError(t, err)
			require.Contains(t, state.allocatable, "gpu-1-cpx-nps1")
			require.Equal(t, cp.V1.MemoryReload, state.partitionState.GetMemoryReloadMarker())
			require.True(t, state.partitionState.HasReservation("claim"))
		})
	}
}

func TestExpiredReloadPreservesDeviceNamesAndReservations(t *testing.T) {
	const a, b, added = "0000:05:00.0", "0000:06:00.0", "0000:03:00.0"
	const first, second = "gpu-0-cpx-nps1", "gpu-1-cpx-nps1"
	require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=true"))
	t.Cleanup(func() { require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=false")) })
	gpus := map[string]map[string]interface{}{a: profileGPU(a), b: profileGPU(b)}
	stubGPUs(t, gpus)
	origProfiles := initPartitionConfigs
	t.Cleanup(func() { initPartitionConfigs = origProfiles })
	initPartitionConfigs = func(addresses map[int]string) (map[int][]consts.PartitionConfig, error) {
		require.NotEmpty(t, addresses, "AMD SMI cannot initialize without physical GPUs")
		profiles := make(map[int][]consts.PartitionConfig)
		for idx := range addresses {
			profiles[idx] = mi350PProfiles
		}
		return profiles, nil
	}

	config := &Config{flags: &Flags{nodeName: "node", cdiRoot: t.TempDir(), kubeletPluginsDirectoryPath: t.TempDir()}}
	state, err := NewDeviceState(config)
	require.NoError(t, err)
	_, err = state.partitionState.ReserveClaim("claim-a", testShares("claim-a", first))
	require.NoError(t, err)
	_, err = state.partitionState.ReserveClaim("claim-b", testShares("claim-b", second))
	require.NoError(t, err)
	state.partitionState.memoryReload = &MemoryReloadMarker{Mode: "nps1", TriggeredAtUnix: time.Now().Add(-kmmReloadDeadline).Unix()}
	cp := readCheckpoint(t, state)
	state.savePartitionCheckpoint(cp)
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))
	require.Equal(t, map[int]string{0: a, 1: b}, readCheckpoint(t, state).V1.GPUPCIAddresses)

	// The first GPU is still missing after the deadline, and a new GPU sorts
	// ahead of both original addresses. The new GPU must get its own index.
	delete(gpus, a)
	gpus[added] = profileGPU(added)
	state, err = NewDeviceState(config)
	require.NoError(t, err)
	require.Nil(t, state.partitionState.GetMemoryReloadMarker())
	saved := readCheckpoint(t, state).V1
	require.Nil(t, saved.MemoryReload)
	require.Equal(t, cp.V1.AssignedSlots, saved.AssignedSlots)
	require.NotContains(t, state.allocatable, first)
	require.Equal(t, b, state.allocatable[second].SyntheticPartition.PCIAddress)
	require.Equal(t, added, state.allocatable["gpu-2-cpx-nps1"].SyntheticPartition.PCIAddress)

	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: "claim-a"},
		Status: resourceapi.ResourceClaimStatus{Allocation: &resourceapi.AllocationResult{
			Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
				{Request: "gpu", Driver: consts.DriverName, Pool: "node", Device: first},
			}},
		}},
	}
	_, err = state.Prepare(claim)
	require.ErrorContains(t, err, a)
	require.True(t, state.partitionState.HasReservation("claim-a"))
	seedPreparedClaim(t, state, "claim-a", "node", first)
	_, err = state.Prepare(claim)
	require.ErrorContains(t, err, a)

	// Saving an unrelated Unprepare must retain a's binding for another restart.
	require.NoError(t, state.Unprepare("claim-b"))
	require.Equal(t, a, readCheckpoint(t, state).V1.GPUPCIAddresses[0])
	// An expired reload may also leave every GPU unavailable to AMD SMI.
	delete(gpus, b)
	delete(gpus, added)
	cp = readCheckpoint(t, state)
	cp.V1.MemoryReload = &MemoryReloadMarker{Mode: "nps1", TriggeredAtUnix: time.Now().Add(-kmmReloadDeadline).Unix()}
	require.NoError(t, state.checkpointManager.CreateCheckpoint(DriverPluginCheckpointFile, cp))
	state, err = NewDeviceState(config)
	require.NoError(t, err)
	require.Empty(t, state.partitionState.gpuPCIAddresses)
	require.Nil(t, readCheckpoint(t, state).V1.MemoryReload)

	gpus[a] = profileGPU(a)
	state, err = NewDeviceState(config)
	require.NoError(t, err)
	require.Equal(t, a, state.allocatable[first].SyntheticPartition.PCIAddress)
	require.True(t, state.partitionState.HasReservation("claim-a"))
	require.NoError(t, state.Unprepare("claim-a"))
	require.Empty(t, readCheckpoint(t, state).V1.GPUPCIAddresses)
}
