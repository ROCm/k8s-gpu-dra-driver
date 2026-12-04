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
	"os"
	"path/filepath"
	"testing"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
)

func TestNativeVF_RebindAfterLateGIM(t *testing.T) {
	state, config, root := newNativeVFState(t, false)
	name := directVFIOName(nativeVF)
	claim := directClaim("recover", name)
	claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: "pod", UID: "pod-uid"}}
	first, err := state.Prepare(claim)
	require.NoError(t, err)
	checkpoint := readCheckpoint(t, state)
	specPath := filepath.Join(config.flags.cdiRoot, cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, string(claim.UID))+".yaml")
	require.NoError(t, os.Remove(specPath))
	vf := filepath.Join(root, "sys/bus/pci/devices", nativeVF)
	require.NoError(t, os.Remove(filepath.Join(vf, "driver")))
	require.NoError(t, os.Rename(vf, vf+".missing"))
	bind := filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind")
	require.NoError(t, os.Remove(bind))

	restarted, err := NewDeviceState(config)
	require.NoError(t, err)
	loads, binds := 0, 0
	manager := restarted.vfioManager
	manager.loadVFIO = func(ctx context.Context) error {
		loads++
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		if loads == 1 {
			return errors.New("module temporarily unavailable")
		}
		return os.WriteFile(bind, nil, 0600)
	}
	manager.writeNativeBind = func(pci string) error {
		binds++
		require.Equal(t, nativeVF, pci)
		markNativeVFBound(t, root)
		return nil
	}
	_, err = restarted.Prepare(claim)
	require.Error(t, err)
	require.Zero(t, loads)
	require.Zero(t, binds)
	require.NotContains(t, restarted.allocatable, name)
	require.NoFileExists(t, specPath)

	require.NoError(t, os.Rename(vf+".missing", vf))
	moveTestIOMMUGroup(t, root, nativeVF, "43")
	createDevNode(t, root, "dev/vfio/43")
	createDriverDir(t, root, consts.AMDGPUDriverName)
	require.NoError(t, os.Symlink("../../../../bus/pci/drivers/amdgpu", filepath.Join(vf, "driver")))
	_, err = restarted.Prepare(claim)
	require.ErrorContains(t, err, "foreign driver")
	require.Zero(t, loads)
	require.Zero(t, binds)
	currentDriver, err := os.Readlink(filepath.Join(vf, "driver"))
	require.NoError(t, err)
	require.Equal(t, consts.AMDGPUDriverName, filepath.Base(currentDriver))
	require.NoError(t, os.Remove(filepath.Join(vf, "driver")))
	override := filepath.Join(vf, "driver_override")
	require.NoError(t, os.WriteFile(override, []byte("amdgpu"), 0600))
	_, err = restarted.Prepare(claim)
	require.ErrorContains(t, err, "foreign driver override")
	require.Zero(t, loads)
	require.Zero(t, binds)
	content, err := os.ReadFile(override)
	require.NoError(t, err)
	require.Equal(t, "amdgpu", string(content))
	// Simulate the exact override left behind by an interrupted VFIO bind.
	require.NoError(t, os.WriteFile(override, []byte("vfio-pci"), 0600))
	_, err = restarted.Prepare(claim)
	require.ErrorContains(t, err, "module temporarily unavailable")
	require.Zero(t, binds)
	restarted.driver = &driver{state: restarted, nodeName: "node", publish: func(context.Context, resourceslice.DriverResources) error {
		return errors.New("publish unavailable")
	}}
	_, err = restarted.Prepare(claim)
	require.ErrorContains(t, err, "publish unavailable")
	require.Equal(t, 2, loads)
	require.Equal(t, 1, binds)
	require.NotContains(t, restarted.allocatable, name)
	require.Equal(t, checkpoint, readCheckpoint(t, restarted))

	restarted.driver.publish = func(context.Context, resourceslice.DriverResources) error { return nil }
	got, err := restarted.Prepare(claim)
	require.NoError(t, err)
	require.Equal(t, 2, loads)
	require.Equal(t, 1, binds)
	require.Equal(t, first[0].CdiDeviceIds, got[0].CdiDeviceIds)
	require.Contains(t, restarted.allocatable, name)
	spec, err := cdiapi.ReadSpec(specPath, 0)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "dev/vfio/43"), spec.Devices[0].ContainerEdits.DeviceNodes[0].HostPath)

	require.NoError(t, os.WriteFile(override, []byte("amdgpu"), 0600))
	require.ErrorContains(t, restarted.Unprepare(string(claim.UID)), "foreign driver override")
	require.True(t, readCheckpoint(t, restarted).V1.NativeVfioBindings[string(claim.UID)].Releasing)
	_, err = restarted.Prepare(claim)
	require.Error(t, err)
	require.Equal(t, 1, binds)
	content, err = os.ReadFile(override)
	require.NoError(t, err)
	require.Equal(t, "amdgpu", string(content))
	require.NoError(t, os.WriteFile(override, nil, 0600))
	require.NoError(t, restarted.Unprepare(string(claim.UID)))
	unbind, err := os.ReadFile(filepath.Join(root, "sys/bus/pci/drivers", consts.VFIODriverName, "unbind"))
	require.NoError(t, err)
	require.Equal(t, nativeVF, string(unbind))
	require.NoFileExists(t, specPath)
	require.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
}

func TestNativeVF_RebindPartialClaim(t *testing.T) {
	_, config, root := newNativeVFState(t, false)
	pciRoot := filepath.Join(root, "sys/bus/pci/devices")
	second := "0000:0a:00.2"
	createPCIDevice(t, root, second, "")
	require.NoError(t, os.WriteFile(filepath.Join(pciRoot, second, "vendor"), []byte("0x1002"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(pciRoot, second, "device"), []byte("0x74b5"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(pciRoot, nativePF, "sriov_numvfs"), []byte("2"), 0600))
	require.NoError(t, os.Symlink("../"+second, filepath.Join(pciRoot, nativePF, "virtfn1")))
	require.NoError(t, os.Symlink("../"+nativePF, filepath.Join(pciRoot, second, "physfn")))
	require.NoError(t, os.Symlink("../../../kernel/iommu_groups/43", filepath.Join(pciRoot, second, "iommu_group")))
	addTestGroupMember(t, root, "43", second)
	createDevNode(t, root, "dev/vfio/43")
	state, err := NewDeviceState(config)
	require.NoError(t, err)
	bind := func(pci string) error {
		return os.Symlink("../../../../bus/pci/drivers/vfio-pci", filepath.Join(pciRoot, pci, "driver"))
	}
	state.vfioManager.writeNativeBind = bind
	claim := directClaim("multi", directVFIOName(nativeVF))
	claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: "pod", UID: "pod-uid"}}
	extra := claim.Status.Allocation.Devices.Results[0]
	extra.Device, extra.Request = directVFIOName(second), "gpu2"
	claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, extra)
	_, err = state.Prepare(claim)
	require.NoError(t, err)
	before := readCheckpoint(t, state)
	specPath := filepath.Join(config.flags.cdiRoot, cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, "multi")+".yaml")
	require.NoError(t, os.Remove(specPath))
	for _, pci := range []string{nativeVF, second} {
		require.NoError(t, os.Remove(filepath.Join(pciRoot, pci, "driver")))
	}
	restarted, err := NewDeviceState(config)
	require.NoError(t, err)

	var attempted []string
	restarted.vfioManager.writeNativeBind = func(pci string) error {
		attempted = append(attempted, pci)
		if pci == second {
			return errors.New("second VF could not bind")
		}
		return bind(pci)
	}
	addTestGroupMember(t, root, "43", "0000:0a:00.3")
	_, err = restarted.Prepare(claim)
	require.ErrorContains(t, err, "not the sole member")
	require.Empty(t, attempted)
	require.NoError(t, os.Remove(filepath.Join(root, "sys/kernel/iommu_groups/43/devices", "0000:0a:00.3")))

	mismatch := claim.DeepCopy()
	mismatch.Status.Allocation.Devices.Results[1].Pool = "another-node"
	_, err = restarted.Prepare(mismatch)
	require.Error(t, err)
	require.Empty(t, attempted)

	_, err = restarted.Prepare(claim)
	require.ErrorContains(t, err, "second VF could not bind")
	require.Equal(t, []string{nativeVF, second}, attempted)
	require.Empty(t, restarted.allocatable)
	require.NoFileExists(t, specPath)
	require.Equal(t, before, readCheckpoint(t, restarted))

	attempted = nil
	restarted.vfioManager.writeNativeBind = func(pci string) error {
		attempted = append(attempted, pci)
		return bind(pci)
	}
	got, err := restarted.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, []string{second}, attempted)
	require.Len(t, restarted.allocatable, 2)
	require.NoError(t, restarted.Unprepare("multi"))
	require.NoFileExists(t, specPath)
	require.Empty(t, readCheckpoint(t, restarted).V1.NativeVfioBindings)
}

func prepareNativeVFWithoutBootInventory(t *testing.T) (*DeviceState, *resourceapi.ResourceClaim, string) {
	t.Helper()
	state, config, root := newNativeVFState(t, false)
	claim := directClaim("recover", directVFIOName(nativeVF))
	claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: "pod", UID: "pod-uid"}}
	_, err := state.Prepare(claim)
	require.NoError(t, err)
	vf := filepath.Join(root, "sys/bus/pci/devices", nativeVF)
	require.NoError(t, os.Remove(filepath.Join(vf, "driver")))
	require.NoError(t, os.Rename(vf, vf+".missing"))
	pf := filepath.Join(root, "sys/bus/pci/devices", nativePF)
	require.NoError(t, os.Rename(filepath.Join(pf, "driver"), filepath.Join(pf, "driver.missing")))
	groups := filepath.Join(root, "sys/kernel/iommu_groups")
	require.NoError(t, os.Rename(groups, groups+".missing"))
	restarted, err := NewDeviceState(config)
	require.NoError(t, err)
	require.Nil(t, restarted.vfioManager)
	require.NotContains(t, restarted.allocatable, directVFIOName(nativeVF))
	return restarted, claim, root
}

func restoreNativeVFBootInventory(t *testing.T, root string) {
	t.Helper()
	vf := filepath.Join(root, "sys/bus/pci/devices", nativeVF)
	require.NoError(t, os.Rename(vf+".missing", vf))
	pf := filepath.Join(root, "sys/bus/pci/devices", nativePF)
	require.NoError(t, os.Rename(filepath.Join(pf, "driver.missing"), filepath.Join(pf, "driver")))
	groups := filepath.Join(root, "sys/kernel/iommu_groups")
	require.NoError(t, os.Rename(groups+".missing", groups))
}

func TestNativeVF_RetryInitializesVFIOManager(t *testing.T) {
	state, claim, root := prepareNativeVFWithoutBootInventory(t)
	_, err := state.Prepare(claim)
	require.Error(t, err)
	require.Nil(t, state.vfioManager)
	restoreNativeVFBootInventory(t, root)

	// The fake sysfs cannot create the driver link on bind. The first retry
	// reaches bind using the recreated manager, then fails its live readback.
	_, err = state.Prepare(claim)
	require.ErrorContains(t, err, "did not bind")
	require.NotNil(t, state.vfioManager)
	require.NotContains(t, state.allocatable, directVFIOName(nativeVF))
	state.vfioManager.writeNativeBind = func(pci string) error {
		require.Equal(t, nativeVF, pci)
		markNativeVFBound(t, root)
		return nil
	}
	got, err := state.Prepare(claim)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Contains(t, state.allocatable, directVFIOName(nativeVF))
}

func TestNativeVF_ReleaseBeforeGIMReturns(t *testing.T) {
	state, claim, root := prepareNativeVFWithoutBootInventory(t)
	uid := string(claim.UID)
	require.Error(t, state.Unprepare(uid))
	require.True(t, readCheckpoint(t, state).V1.NativeVfioBindings[uid].Releasing)
	require.NotContains(t, state.allocatable, directVFIOName(nativeVF))

	restoreNativeVFBootInventory(t, root)
	bind := filepath.Join(root, "sys/bus/pci/drivers/vfio-pci/bind")
	require.NoError(t, os.Remove(bind))
	_, err := state.Prepare(claim)
	require.ErrorContains(t, err, "releasing")
	// With no VFIO bind endpoint, release must succeed without modprobe or bind.
	t.Setenv("PATH", t.TempDir())
	require.NoError(t, state.Unprepare(uid))
	require.NoFileExists(t, bind)
	require.NoFileExists(t, filepath.Join(root, "sys/bus/pci/devices", nativeVF, "driver"))
	require.NotNil(t, state.vfioManager)
	require.Contains(t, state.allocatable, directVFIOName(nativeVF))
	cp := readCheckpoint(t, state)
	require.Empty(t, cp.V1.NativeVfioBindings)
	require.Empty(t, cp.V1.PreparedClaims)
}
