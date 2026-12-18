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
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/stretchr/testify/require"
)

func TestMemoryReloadReadback(t *testing.T) {
	amdgpu.SetSysfsRoot(t.TempDir())
	t.Cleanup(amdgpu.ResetSysfsRoot)
	const first, second, third = "0000:05:00.0", "0000:26:00.0", "0000:e5:00.0"
	ps := NewPartitionState(map[int]string{0: first, 1: second, 2: third}, []int{0, 1, 2}, nil, true, nil)
	write := func(bdf string, value string) {
		dir := filepath.Join(amdgpu.PCIDevicePath, bdf)
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "current_memory_partition"), []byte(value+"\n"), 0644))
	}
	write(first, "NPS4")
	write(second, "NPS1")
	ps.memoryReload = &MemoryReloadMarker{Mode: "nps4", TriggeredAtUnix: time.Now().Unix()}
	err := ps.pollMemoryReload("nps4")
	require.True(t, IsReloadInProgress(err))
	require.NotNil(t, ps.memoryReload)
	require.ErrorContains(t, err, second)
	require.ErrorContains(t, err, "NPS1")
	ps.memoryReload.TriggeredAtUnix = time.Now().Add(-kmmReloadDeadline - time.Minute).Unix()
	err = ps.pollMemoryReload("nps4")
	require.Error(t, err)
	require.False(t, IsReloadInProgress(err))
	require.Nil(t, ps.memoryReload)
	for _, detail := range []string{"nps4", second, "NPS1", third, "unreadable"} {
		require.ErrorContains(t, err, detail)
	}
	require.NotContains(t, err.Error(), first)
	write(second, "NPS4")
	write(third, "NPS4")
	ps.memoryReload = &MemoryReloadMarker{Mode: "nps4", TriggeredAtUnix: time.Now().Unix()}
	require.NoError(t, ps.pollMemoryReload("nps4"))
	require.Nil(t, ps.memoryReload)
}

func TestDiscoverPartitionRequiresParentAndRequestedMode(t *testing.T) {
	const bdf = "0000:e5:00.0"
	gpu := map[string]interface{}{"pciAddr": bdf, "computePartitionType": "qpx", "card": 1, "renderD": 128}
	gpus := map[string]map[string]interface{}{bdf: gpu}
	stubGPUs(t, gpus)
	ps := newTestPartitionState(map[int]string{0: bdf}, []int{0}, nil)
	state := DeviceState{partitionState: ps}
	cpx := &SyntheticPartitionDevice{PCIAddress: bdf, ComputePartition: "cpx", PartitionCount: 8}
	spx := &SyntheticPartitionDevice{PCIAddress: bdf, ComputePartition: "spx", PartitionCount: 1}
	_, _, err := state.discoverPartitionDeviceNodes(cpx, "share")
	for _, detail := range []string{bdf, "cpx", "qpx"} {
		require.ErrorContains(t, err, detail)
	}
	gpu["computePartitionType"] = ""
	_, _, err = state.discoverPartitionDeviceNodes(spx, "share")
	require.ErrorContains(t, err, "unreadable")
	gpu["computePartitionType"] = "spx"
	_, _, err = state.discoverPartitionDeviceNodes(spx, "share")
	require.NoError(t, err)
	delete(gpus, bdf)
	_, _, err = state.discoverPartitionDeviceNodes(cpx, "share")
	require.ErrorContains(t, err, "parent GPU")
	require.ErrorContains(t, err, bdf)
}

func TestDiscoverPartitionRequiresCompleteProfile(t *testing.T) {
	const bdf = "0000:e5:00.0"
	cpx := &SyntheticPartitionDevice{PCIAddress: bdf, ComputePartition: "cpx", PartitionCount: 8}
	gpus := map[string]map[string]interface{}{}
	stubGPUs(t, gpus)
	ps := newTestPartitionState(map[int]string{0: bdf}, []int{0}, nil)
	state := DeviceState{partitionState: ps}
	ps.assignedSlots[0] = map[string]int{"share": 1}
	add := func(key string, card int) {
		gpus[key] = map[string]interface{}{"pciAddr": bdf, "computePartitionType": "cpx", "card": card, "renderD": 128 + card}
	}
	add(bdf, 0)
	for i := 2; i < 8; i++ {
		add(fmt.Sprintf("xcp-%d", i), i)
	}
	// Slot one is in bounds, but without card one it would select card two.
	_, _, err := state.discoverPartitionDeviceNodes(cpx, "share")
	for _, detail := range []string{bdf, "cpx", "expected 8", "found 7"} {
		require.ErrorContains(t, err, detail)
	}
	add("xcp-1", 1)
	card, render, err := state.discoverPartitionDeviceNodes(cpx, "share")
	require.NoError(t, err)
	require.Equal(t, 1, card)
	require.Equal(t, 129, render)

	// A four-way CPX profile must also reject excess nodes.
	cpx.PartitionCount = 4
	_, _, err = state.discoverPartitionDeviceNodes(cpx, "share")
	require.ErrorContains(t, err, "expected 4")
	require.ErrorContains(t, err, "found 8")
	for i := 4; i < 8; i++ {
		delete(gpus, fmt.Sprintf("xcp-%d", i))
	}
	_, _, err = state.discoverPartitionDeviceNodes(cpx, "share")
	require.NoError(t, err)

	ps.assignedSlots[0]["share"] = 4
	_, _, err = state.discoverPartitionDeviceNodes(cpx, "share")
	require.ErrorContains(t, err, "slot 4")
	require.ErrorContains(t, err, bdf)
}

func TestDiscoverPartitionWaitsForReadback(t *testing.T) {
	const pci = "0000:05:00.0"
	for _, mode := range []string{"spx", "dpx"} {
		t.Run(mode, func(t *testing.T) {
			parent := profileGPU(pci)
			parent["computePartitionType"] = mode
			device := &SyntheticPartitionDevice{PCIAddress: pci, ComputePartition: mode, PartitionCount: 1}
			ready := map[string]map[string]interface{}{pci: parent}
			first := profileGPU(pci)
			first["computePartitionType"] = ""
			slot, card, render := 0, 1, 128
			if mode == "dpx" {
				first["computePartitionType"] = mode
				device.PartitionCount = 2
				slot, card, render = 1, 2, 129
				ready["xcp"] = map[string]interface{}{"pciAddr": pci, "computePartitionType": mode, "card": card, "renderD": render}
			}
			stubGPUs(t, ready)
			complete := getAMDGPUs
			getAMDGPUs = func() map[string]map[string]interface{} {
				getAMDGPUs = complete
				return map[string]map[string]interface{}{pci: first}
			}
			ps := newTestPartitionState(map[int]string{0: pci}, []int{0}, nil)
			ps.assignedSlots[0] = map[string]int{"share": slot}
			state := DeviceState{partitionState: ps}
			gotCard, gotRender, err := state.discoverPartitionDeviceNodes(device, "share")
			require.NoError(t, err)
			require.Equal(t, card, gotCard)
			require.Equal(t, render, gotRender)
		})
	}
}
