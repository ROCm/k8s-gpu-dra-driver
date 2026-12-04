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
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
)

func checkpointStartupConfig(t *testing.T) *Config {
	t.Helper()
	return &Config{flags: &Flags{
		cdiRoot:                     t.TempDir(),
		kubeletPluginsDirectoryPath: t.TempDir(),
		nodeName:                    "node",
	}}
}

func TestNewDeviceState_UnreadableCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name          string
		vfio          bool
		autoPartition bool
	}{
		{name: "normal mode"},
		{name: "AutoPartition", autoPartition: true},
		{name: "VFIOPassthrough", vfio: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVFIOPassthrough(t, tc.vfio)
			if tc.autoPartition {
				require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=true"))
				t.Cleanup(func() { _ = featuregates.FeatureGates().Set("AutoPartition=false") })
			}

			root := setupFakeVfioSysfs(t)
			const lower = "0000:0a:00.0"
			const gpu = "0000:0c:00.0"
			createPCIDevice(t, root, gpu, consts.AMDGPUDriverName)
			previousDiscovery := discoverAMDGPUs
			discoverAMDGPUs = func() map[string]map[string]interface{} {
				return map[string]map[string]interface{}{
					gpu: {
						"card": 0, "renderD": 128, "kfdID": "", "deviceID": "0x74a1",
						"driverVersion": "", "computePartitionType": "spx", "memoryPartitionType": "nps1",
						"productName": "MI300X", "numaNode": 0, "pciAddr": gpu,
					},
				}
			}
			t.Cleanup(func() { discoverAMDGPUs = previousDiscovery })

			config := checkpointStartupConfig(t)
			cm, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
			require.NoError(t, err)
			cp := newCheckpoint()
			cp.V1.DirectVfioBindings = map[string]*DirectVfioClaim{
				"claim": {Devices: map[string]*DirectVfioBinding{
					directVFIOName(lower): {PCIAddress: lower, OriginalDriver: consts.AMDGPUDriverName},
				}},
			}
			cp.V1.ActiveMemoryMode = "nps4"
			cp.V1.AssignedSlots = map[int]map[string]int{1: {"claim/gpu": 2}}
			require.NoError(t, cm.CreateCheckpoint(DriverPluginCheckpointFile, cp))
			checkpointPath := filepath.Join(config.DriverPluginPath(), DriverPluginCheckpointFile)
			validData, err := os.ReadFile(checkpointPath)
			require.NoError(t, err)
			badData := bytes.Replace(validData, []byte("\"originalDriver\":\"amdgpu\""),
				[]byte("\"originalDriver\":\"amdgux\""), 1)
			require.NotEqual(t, validData, badData)
			require.NoError(t, os.WriteFile(checkpointPath, badData, 0600))

			state, err := NewDeviceState(config)
			gotData, readErr := os.ReadFile(checkpointPath)
			require.NoError(t, readErr)
			assert.Equal(t, badData, gotData, "startup must not overwrite a corrupt checkpoint")
			if tc.vfio {
				require.ErrorContains(t, err, "unable to sync from checkpoint")
				assert.Nil(t, state)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, state)
			assert.True(t, state.recoveryUnavailable)
			assert.Empty(t, state.directVfioBindings)
			assert.NotEmpty(t, state.allocatable, "discovery still builds internal state")
			if tc.autoPartition {
				require.NotNil(t, state.partitionState)
				assert.Equal(t, map[int]string{0: gpu}, state.partitionState.gpuPCIAddresses)
				assert.Empty(t, state.partitionState.assignedSlots)
				assert.Empty(t, state.partitionState.activeMemoryMode)
			}
			d := &driver{state: state, nodeName: "node", enableSyntheticPartition: tc.autoPartition}
			if state.partitionState != nil {
				d.partitionableGPUs = state.partitionState.partitionableGPUs
			}
			pool := d.buildResources().Pools["node"]
			require.Len(t, pool.Slices, 1)
			assert.Empty(t, pool.Slices[0].Devices)
			assert.Empty(t, pool.Slices[0].SharedCounters)

			require.NoError(t, os.WriteFile(checkpointPath, validData, 0600))
			_, err = state.Prepare(&resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "claim"}})
			require.ErrorContains(t, err, "checkpoint recovery unavailable")
			require.ErrorContains(t, state.Unprepare("claim"), "checkpoint recovery unavailable")
			gotData, err = os.ReadFile(checkpointPath)
			require.NoError(t, err)
			assert.Equal(t, validData, gotData, "claim operations must not write after failed recovery")
		})
	}
}

func TestNewDeviceState_ValidOrMissingCheckpoint(t *testing.T) {
	previousDiscovery := discoverAMDGPUs
	discoverAMDGPUs = func() map[string]map[string]interface{} { return nil }
	t.Cleanup(func() { discoverAMDGPUs = previousDiscovery })

	for _, existing := range []bool{false, true} {
		name := "missing"
		if existing {
			name = "valid"
		}
		t.Run(name, func(t *testing.T) {
			if existing {
				require.NoError(t, featuregates.FeatureGates().Set("AutoPartition=true"))
				t.Cleanup(func() { _ = featuregates.FeatureGates().Set("AutoPartition=false") })
			}
			config := checkpointStartupConfig(t)
			if existing {
				cm, err := checkpointmanager.NewCheckpointManager(config.DriverPluginPath())
				require.NoError(t, err)
				cp := newCheckpoint()
				cp.V1.ActiveMemoryMode = "nps4"
				require.NoError(t, cm.CreateCheckpoint(DriverPluginCheckpointFile, cp))
			}
			state, err := NewDeviceState(config)
			require.NoError(t, err)
			require.NotNil(t, state)
			assert.False(t, state.recoveryUnavailable)
			cp := newCheckpoint()
			require.NoError(t, state.checkpointManager.GetCheckpoint(DriverPluginCheckpointFile, cp))
			if existing {
				require.NotNil(t, state.partitionState)
				assert.Equal(t, "nps4", state.partitionState.activeMemoryMode)
			}
		})
	}
}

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
	require.NoError(t, os.WriteFile(filepath.Join(devDir, "vendor"), []byte("0x1002"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(devDir, "device"), []byte("0x74a1"), 0644))
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/42", filepath.Join(devDir, "iommu_group")))
	require.NoError(t, os.MkdirAll(filepath.Join(devDir, "vfio-dev/vfio5"), 0755))
	for _, n := range nodes {
		createDevNode(t, root, n)
	}
	state := &DeviceState{
		allocatable: AllocatableDevices{
			"gpu-0-128": {AmdGpu: &AmdGpuInfo{PCIAddress: addr, DeviceID: "0x74a1", cardIndex: 0, renderIndex: 128}},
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

	// Simulate the new boot's cdev name while retaining the original checkpoint.
	const pci = "0000:0d:00.0"
	setPCIDriver(t, root, pci, consts.VFIODriverName)
	cdevDir := filepath.Join(root, "sys/bus/pci/devices", pci, "vfio-dev")
	require.NoError(t, os.Rename(filepath.Join(cdevDir, "vfio5"), filepath.Join(cdevDir, "vfio6")))
	createDevNode(t, root, "dev/vfio/devices/vfio6")
	require.NoError(t, os.Remove(filepath.Join(cdiRoot, files[0])))
	again, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, again, 1)
	assert.Equal(t, devices[0].DeviceName, again[0].DeviceName)
	assert.Equal(t, devices[0].PoolName, again[0].PoolName)
	assert.Equal(t, devices[0].RequestNames, again[0].RequestNames)
	assert.Equal(t, devices[0].CdiDeviceIds, again[0].CdiDeviceIds)
	spec, err = cdiapi.ReadSpec(filepath.Join(cdiRoot, files[0]), 0)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(root, "dev/vfio/devices/vfio6"), spec.Devices[0].ContainerEdits.DeviceNodes[0].HostPath)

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

func TestValidateNoOverlappingPreparedDevices(t *testing.T) {
	shareID := types.UID("3f1c2b7e-0000-4000-8000-000000000001")
	prepared := PreparedClaims{
		"claim-a": {{Device: drapbv1.Device{PoolName: "node", DeviceName: "gpu-41-169"}}},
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

	tests := []struct {
		name    string
		claim   *resourceapi.ResourceClaim
		wantErr bool
	}{
		{"same device in another claim", claimWith("claim-b", result("node", "gpu-41-169")), true},
		{"different device", claimWith("claim-b", result("node", "gpu-49-177")), false},
		{"same device name in another pool", claimWith("claim-b", result("other-node", "gpu-41-169")), false},
		{"same claim", claimWith("claim-a", result("node", "gpu-41-169")), false},
		{"another driver's device", claimWith("claim-b", resourceapi.DeviceRequestAllocationResult{
			Request: "gpu", Driver: "gpu.example.com", Pool: "node", Device: "gpu-41-169"}), false},
		{"share of a multi-allocatable device", claimWith("claim-b", func() resourceapi.DeviceRequestAllocationResult {
			r := result("node", "gpu-41-169")
			r.ShareID = &shareID
			return r
		}()), false},
		{"unallocated claim", &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "claim-b"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNoOverlappingPreparedDevices(tt.claim, prepared)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "claim-a")
				return
			}
			assert.NoError(t, err)
		})
	}
}
