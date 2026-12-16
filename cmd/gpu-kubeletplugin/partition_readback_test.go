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

func TestDiscoverPartitionRequiresRequestedModeAndSlot(t *testing.T) {
	const bdf = "0000:e5:00.0"
	gpu := map[string]interface{}{"pciAddr": bdf, "computePartitionType": "qpx", "card": 1, "renderD": 128}
	stubGPUs(t, map[string]map[string]interface{}{bdf: gpu})
	ps := newTestPartitionState(map[int]string{0: bdf}, []int{0}, nil)
	state := DeviceState{partitionState: ps}
	ps.assignedSlots[0] = map[string]int{"share": 0}
	const name = "gpu-0-cpx-nps1"
	_, _, err := state.discoverPartitionDeviceNodes(name, "share")
	for _, detail := range []string{bdf, "cpx", "qpx"} {
		require.ErrorContains(t, err, detail)
	}
	gpu["computePartitionType"] = ""
	_, _, err = state.discoverPartitionDeviceNodes("gpu-0-spx-nps1", "share")
	require.ErrorContains(t, err, "unreadable")
	gpu["computePartitionType"] = "spx"
	_, _, err = state.discoverPartitionDeviceNodes("gpu-0-spx-nps1", "share")
	require.NoError(t, err)
	gpu["computePartitionType"] = "cpx"
	card, render, err := state.discoverPartitionDeviceNodes(name, "share")
	require.NoError(t, err)
	require.Equal(t, 1, card)
	require.Equal(t, 128, render)
	ps.assignedSlots[0]["share"] = 7
	_, _, err = state.discoverPartitionDeviceNodes(name, "share")
	require.ErrorContains(t, err, "slot 7")
	require.ErrorContains(t, err, bdf)
}
