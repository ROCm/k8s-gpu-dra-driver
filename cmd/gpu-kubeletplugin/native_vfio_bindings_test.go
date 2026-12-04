/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
)

const nativeVF = "0000:0a:00.1"
const nativePF = "0000:0a:00.0"

func markNativeVFBound(t *testing.T, root string) {
	t.Helper()
	if current, _ := os.Readlink(filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver")); filepath.Base(current) == consts.VFIODriverName {
		return
	}
	require.NoError(t, os.Symlink("../../../../bus/pci/drivers/vfio-pci",
		filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver")))
}

func newNativeVFState(t *testing.T, prebound bool) (*DeviceState, *Config, string) {
	t.Helper()
	setVFIOPassthrough(t, true)
	root := setupFakeVfioSysfs(t)
	previous := discoverAMDGPUs
	discoverAMDGPUs = func() map[string]map[string]interface{} { return nil }
	t.Cleanup(func() { discoverAMDGPUs = previous })
	createDriverDir(t, root, consts.GIMDriverName)
	createDriverDir(t, root, consts.VFIODriverName)
	createPCIDevice(t, root, nativePF, consts.GIMDriverName)
	initialDriver := ""
	if prebound {
		initialDriver = consts.VFIODriverName
	}
	createPCIDevice(t, root, nativeVF, initialDriver)
	pf := filepath.Join(root, "sys/bus/pci/devices", nativePF)
	vf := filepath.Join(root, "sys/bus/pci/devices", nativeVF)
	for _, dev := range []string{pf, vf} {
		require.NoError(t, os.WriteFile(filepath.Join(dev, "vendor"), []byte("0x1002"), 0644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(pf, "device"), []byte("0x74a1"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(vf, "device"), []byte("0x74b5"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(pf, "sriov_numvfs"), []byte("1"), 0644))
	require.NoError(t, os.Symlink("../"+nativeVF, filepath.Join(pf, "virtfn0")))
	require.NoError(t, os.Symlink("../"+nativePF, filepath.Join(vf, "physfn")))
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/42", filepath.Join(vf, "iommu_group")))
	addTestGroupMember(t, root, "42", nativeVF)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/module/vfio_pci"), 0755))
	createDevNode(t, root, "dev/vfio/42")
	createDevNode(t, root, "dev/vfio/vfio")
	config := checkpointStartupConfig(t)
	state, err := NewDeviceState(config)
	require.NoError(t, err)
	require.Contains(t, state.allocatable, "gpu-vfio-0000-0a-00-1")
	state.vfioManager.writeNativeBind = func(pci string) error {
		if err := os.WriteFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"), []byte(pci), 0200); err != nil {
			return err
		}
		markNativeVFBound(t, root)
		return nil
	}
	return state, config, root
}

func addTestGroupMember(t *testing.T, root, group, pci string) {
	t.Helper()
	dir := filepath.Join(root, "sys/kernel/iommu_groups", group, "devices")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.Symlink(filepath.Join(root, "sys/bus/pci/devices", pci), filepath.Join(dir, pci)))
}

func moveTestIOMMUGroup(t *testing.T, root, pci, group string) {
	t.Helper()
	link := filepath.Join(root, "sys/bus/pci/devices", pci, "iommu_group")
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/"+group, link))
	addTestGroupMember(t, root, group, pci)
}

func TestNativeVF_RestoreClaimCDI(t *testing.T) {
	for _, prebound := range []bool{false, true} {
		t.Run(fmt.Sprintf("prebound=%v", prebound), func(t *testing.T) {
			state, config, root := newNativeVFState(t, prebound)
			claim := directClaim("claim", directVFIOName(nativeVF))
			first, err := state.Prepare(claim)
			require.NoError(t, err)
			if !prebound {
				markNativeVFBound(t, root)
			}
			specPath := filepath.Join(config.flags.cdiRoot, cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, "claim")+".yaml")
			if !prebound {
				require.NoError(t, os.Remove(specPath))
			}
			before := readCheckpoint(t, state)
			moveTestIOMMUGroup(t, root, nativeVF, "43")
			other := "0000:0a:00.2"
			require.NoError(t, os.Remove(filepath.Join(root, "sys/kernel/iommu_groups/42/devices", nativeVF)))
			addTestGroupMember(t, root, "42", other)
			restarted, err := NewDeviceState(config)
			require.NoError(t, err)
			got, err := restarted.Prepare(claim)
			require.ErrorContains(t, err, "dev/vfio/43")
			require.Nil(t, got)

			createDevNode(t, root, "dev/vfio/43")
			addTestGroupMember(t, root, "43", other)
			got, err = restarted.Prepare(claim)
			require.ErrorContains(t, err, "not the sole member")
			require.Nil(t, got)
			require.NoError(t, os.Remove(filepath.Join(root, "sys/kernel/iommu_groups/43/devices", other)))
			blockedDir := config.flags.cdiRoot + ".blocked"
			require.NoError(t, os.Rename(config.flags.cdiRoot, blockedDir))
			require.NoError(t, os.WriteFile(config.flags.cdiRoot, nil, 0600))
			got, err = restarted.Prepare(claim)
			require.ErrorContains(t, err, "failed to create Spec")
			require.Nil(t, got)
			require.NoError(t, os.Remove(config.flags.cdiRoot))
			require.NoError(t, os.Rename(blockedDir, config.flags.cdiRoot))
			require.Equal(t, before, readCheckpoint(t, restarted))

			got, err = restarted.Prepare(claim)
			require.NoError(t, err)
			require.Len(t, got, 1)
			require.Equal(t, first[0].CdiDeviceIds, got[0].CdiDeviceIds)
			spec, err := cdiapi.ReadSpec(specPath, 0)
			require.NoError(t, err)
			require.Len(t, spec.Devices, 1)
			require.Len(t, spec.Devices[0].ContainerEdits.DeviceNodes, 2)
			require.Equal(t, filepath.Join(root, "dev/vfio/43"), spec.Devices[0].ContainerEdits.DeviceNodes[0].HostPath)
			require.Equal(t, before, readCheckpoint(t, restarted))
			require.NoError(t, restarted.Unprepare("claim"))
			require.NoFileExists(t, specPath)
			require.NotContains(t, readCheckpoint(t, restarted).V1.PreparedClaims, "claim")
			unbind, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/unbind"))
			require.NoError(t, err)
			if prebound {
				require.Empty(t, unbind)
			} else {
				require.Equal(t, nativeVF, string(unbind))
			}
		})
	}
}

func TestNativeVF_RestartAndRelease(t *testing.T) {
	for _, prebound := range []bool{false, true} {
		name := "initially unbound"
		if prebound {
			name = "prebound"
		}
		t.Run(name, func(t *testing.T) {
			state, config, root := newNativeVFState(t, prebound)
			_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
			require.NoError(t, err)
			if !prebound {
				// Fake sysfs writes do not perform the kernel's driver-link update.
				markNativeVFBound(t, root)
			}
			restarted, err := NewDeviceState(config)
			require.NoError(t, err)
			unbound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/unbind"))
			require.NoError(t, err)
			assert.Empty(t, unbound, "recovery must not release a prepared VF")
			_, err = restarted.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
			require.NoError(t, err)
			assert.Empty(t, checkpointReservedBDFs(readCheckpoint(t, restarted).V1), "native VFs must not reserve compute GPU indices")
			require.NoError(t, restarted.Unprepare("claim"))
			unbound, err = os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/unbind"))
			require.NoError(t, err)
			want := nativeVF
			if prebound {
				want = ""
			}
			assert.Equal(t, want, string(unbound), "release must restore the binding from before Prepare")
			assert.NotContains(t, readCheckpoint(t, restarted).V1.PreparedClaims, "claim")
			assert.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
		})
	}
}

func TestNativeVF_IntentCheckpointFailureDoesNotBind(t *testing.T) {
	state, _, root := newNativeVFState(t, false)
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: state.checkpointManager,
		onCreate: func(cp checkpointmanager.Checkpoint) error {
			if len(cp.(*Checkpoint).V1.NativeVfioBindings) != 0 {
				return errors.New("native VF intent write failed")
			}
			return nil
		},
	}
	_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.ErrorContains(t, err, "native VF intent write failed")
	bound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind"))
	require.NoError(t, err)
	assert.Empty(t, bound)
	assert.Empty(t, readCheckpoint(t, state).V1.NativeVfioBindings)
}

func TestNativeVF_FailedPrepareCleanupSurvivesRestart(t *testing.T) {
	state, config, root := newNativeVFState(t, false)
	unbind := filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/unbind")
	interrupted := false
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: state.checkpointManager,
		onCreate: func(cp checkpointmanager.Checkpoint) error {
			if !interrupted && len(cp.(*Checkpoint).V1.NativeVfioBindings) != 0 {
				interrupted = true
				markNativeVFBound(t, root)
				require.NoError(t, os.Remove(unbind))
				require.NoError(t, os.Mkdir(unbind, 0755))
			}
			return nil
		},
	}
	claim := convertClaim("claim", "gpu-vfio-0000-0a-00-1")
	claim.Status.Allocation.Devices.Config[0].Opaque.Parameters.Raw = []byte(`{"apiVersion":"gpu.resource.amd.com/v1alpha1","kind":"VfioDeviceConfig","iommu":{"backendPolicy":"RequireIommuFD"}}`)
	_, err := state.Prepare(claim)
	require.ErrorContains(t, err, "VFIO rollback incomplete")
	assert.Empty(t, readCheckpoint(t, state).V1.PreparedClaims)
	require.Contains(t, readCheckpoint(t, state).V1.NativeVfioBindings, "claim")

	restarted, err := NewDeviceState(config)
	require.NoError(t, err)
	assert.NotContains(t, restarted.allocatable, "gpu-vfio-0000-0a-00-1")
	_, err = restarted.Prepare(directClaim("other", "gpu-vfio-0000-0a-00-1"))
	require.ErrorContains(t, err, "still held by claim")
	require.NoError(t, os.Remove(unbind))
	require.NoError(t, os.WriteFile(unbind, nil, 0644))
	require.NoError(t, restarted.Unprepare("claim"))
	got, err := os.ReadFile(unbind)
	require.NoError(t, err)
	assert.Equal(t, nativeVF, string(got))
	assert.Contains(t, restarted.allocatable, "gpu-vfio-0000-0a-00-1")
	assert.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
}

func TestNativeVF_InterruptedReleaseResumesAtStartup(t *testing.T) {
	state, config, root := newNativeVFState(t, false)
	_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.NoError(t, err)
	markNativeVFBound(t, root)
	unbind := filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/unbind")
	require.NoError(t, os.Remove(unbind))
	require.NoError(t, os.Mkdir(unbind, 0755))
	require.Error(t, state.Unprepare("claim"))
	require.True(t, readCheckpoint(t, state).V1.NativeVfioBindings["claim"].Releasing)
	_, err = state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.Error(t, err, "a releasing claim cannot reuse cached Prepare results")
	require.NoError(t, os.Remove(unbind))
	require.NoError(t, os.WriteFile(unbind, nil, 0644))
	restarted, err := NewDeviceState(config)
	require.NoError(t, err)
	got, err := os.ReadFile(unbind)
	require.NoError(t, err)
	assert.Equal(t, nativeVF, string(got))
	assert.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
	assert.Empty(t, readCheckpoint(t, restarted).V1.PreparedClaims)
}

func TestNativeVF_UnsafeRecoveryRetainsOwnership(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, root string)
	}{
		{"device identity changed", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "sys/bus/pci/devices", nativeVF, "device"), []byte("0xffff"), 0644))
		}},
		{"VF index changed", func(t *testing.T, root string) {
			pf := filepath.Join(root, "sys/bus/pci/devices", nativePF)
			require.NoError(t, os.Rename(filepath.Join(pf, "virtfn0"), filepath.Join(pf, "virtfn1")))
		}},
		{"parent missing", func(t *testing.T, root string) {
			require.NoError(t, os.Remove(filepath.Join(root, "sys/bus/pci/devices", nativeVF, "physfn")))
		}},
		{"foreign driver", func(t *testing.T, root string) {
			createDriverDir(t, root, consts.AMDGPUDriverName)
			setPCIDriver(t, root, nativeVF, consts.AMDGPUDriverName)
		}},
		{"VFIO disabled", func(t *testing.T, _ string) {
			require.NoError(t, featuregates.FeatureGates().Set("VFIOPassthrough=false"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, config, root := newNativeVFState(t, false)
			_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
			require.NoError(t, err)
			markNativeVFBound(t, root)
			tc.change(t, root)
			restarted, err := NewDeviceState(config)
			require.NoError(t, err)
			assert.NotContains(t, restarted.allocatable, "gpu-vfio-0000-0a-00-1")
			_, err = restarted.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
			require.Error(t, err)
			require.Error(t, restarted.Unprepare("claim"))
			assert.Contains(t, readCheckpoint(t, restarted).V1.NativeVfioBindings, "claim")
			unbound, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/unbind"))
			require.NoError(t, err)
			assert.Empty(t, unbound, "unsafe recovery must not change device bindings")
		})
	}
}

func TestNativeVF_FinalCheckpointFailureRemainsRetryable(t *testing.T) {
	state, config, root := newNativeVFState(t, false)
	_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.NoError(t, err)
	markNativeVFBound(t, root)
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: state.checkpointManager,
		onCreate: func(cp checkpointmanager.Checkpoint) error {
			if len(cp.(*Checkpoint).V1.PreparedClaims) == 0 && len(cp.(*Checkpoint).V1.NativeVfioBindings) == 0 {
				return errors.New("final checkpoint write failed")
			}
			return nil
		},
	}
	require.ErrorContains(t, state.Unprepare("claim"), "final checkpoint write failed")
	_, err = state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.Error(t, err)
	restarted, err := NewDeviceState(config)
	require.NoError(t, err)
	assert.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
	assert.Empty(t, readCheckpoint(t, restarted).V1.PreparedClaims)
}

func TestNativeVF_OverrideCleanupFailureRemainsRetryable(t *testing.T) {
	for _, bound := range []bool{false, true} {
		name := "already unbound"
		if bound {
			name = "still bound"
		}
		t.Run(name, func(t *testing.T) {
			state, config, root := newNativeVFState(t, false)
			_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
			require.NoError(t, err)
			if !bound {
				require.NoError(t, os.Remove(filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver")))
			}
			override := filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver_override")
			require.NoError(t, os.Remove(override))
			require.NoError(t, os.Mkdir(override, 0755))
			require.Error(t, state.Unprepare("claim"), "failed override cleanup must not complete release")
			assert.Contains(t, readCheckpoint(t, state).V1.NativeVfioBindings, "claim")
			assert.NotContains(t, state.allocatable, "gpu-vfio-0000-0a-00-1")
			require.NoError(t, os.Remove(override))
			require.NoError(t, os.WriteFile(override, []byte("vfio-pci\n"), 0644))
			restarted, err := NewDeviceState(config)
			require.NoError(t, err)
			got, err := os.ReadFile(override)
			require.NoError(t, err)
			assert.Equal(t, "\n", string(got))
			assert.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
		})
	}
}

func TestNativeVF_FailedPrepareRetainsOverrideCleanup(t *testing.T) {
	state, config, root := newNativeVFState(t, false)
	override := filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver_override")
	interrupted := false
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: state.checkpointManager,
		onCreate: func(cp checkpointmanager.Checkpoint) error {
			if !interrupted && len(cp.(*Checkpoint).V1.NativeVfioBindings) != 0 {
				interrupted = true
				require.NoError(t, os.Remove(override))
				require.NoError(t, os.Mkdir(override, 0755))
			}
			return nil
		},
	}
	_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.ErrorContains(t, err, "VFIO rollback incomplete")
	assert.Contains(t, readCheckpoint(t, state).V1.NativeVfioBindings, "claim")
	assert.NotContains(t, state.allocatable, "gpu-vfio-0000-0a-00-1")
	require.NoError(t, os.Remove(override))
	require.NoError(t, os.WriteFile(override, []byte("vfio-pci\n"), 0644))
	restarted, err := NewDeviceState(config)
	require.NoError(t, err)
	got, err := os.ReadFile(override)
	require.NoError(t, err)
	assert.Equal(t, "\n", string(got))
	assert.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
	assert.Contains(t, restarted.allocatable, "gpu-vfio-0000-0a-00-1")
}

func TestNativeVF_TransientRollbackFailureRemainsRecoverable(t *testing.T) {
	state, _, root := newNativeVFState(t, false)
	override := filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver_override")
	interrupted := false
	state.checkpointManager = &observingCheckpointManager{
		CheckpointManager: state.checkpointManager,
		onCreate: func(cp checkpointmanager.Checkpoint) error {
			if !interrupted && len(cp.(*Checkpoint).V1.NativeVfioBindings) != 0 {
				interrupted = true
				require.NoError(t, os.Remove(override))
				require.NoError(t, os.Mkdir(override, 0755))
			}
			return nil
		},
	}
	// The failure recovers immediately after rollback withholds the VF.
	recovered := false
	state.driver = &driver{state: state, nodeName: "node", publish: func(context.Context, resourceslice.DriverResources) error {
		if !recovered {
			recovered = true
			require.NoError(t, os.Remove(override))
			require.NoError(t, os.WriteFile(override, []byte("vfio-pci\n"), 0644))
		}
		return nil
	}}
	_, err := state.Prepare(directClaim("claim", "gpu-vfio-0000-0a-00-1"))
	require.ErrorContains(t, err, "VFIO rollback incomplete")
	assert.Contains(t, readCheckpoint(t, state).V1.NativeVfioBindings, "claim")
	require.NoError(t, state.Unprepare("claim"))
	assert.Contains(t, state.allocatable, "gpu-vfio-0000-0a-00-1", "retry must restore the withheld VF without restart")
	assert.Empty(t, readCheckpoint(t, state).V1.NativeVfioBindings)
}
