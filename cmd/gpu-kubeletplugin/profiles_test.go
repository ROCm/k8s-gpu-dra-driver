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
	"testing"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
)

// These profiles reflect the per-GPU matrices observed with AMD SMI 27.2.
var mi350XProfiles = []consts.PartitionConfig{
	{Compute: "spx", Memory: "nps1", PartitionCount: 1},
	{Compute: "dpx", Memory: "nps1", PartitionCount: 2},
	{Compute: "dpx", Memory: "nps2", PartitionCount: 2},
	{Compute: "qpx", Memory: "nps1", PartitionCount: 4},
	{Compute: "qpx", Memory: "nps2", PartitionCount: 4},
	{Compute: "cpx", Memory: "nps1", PartitionCount: 8},
	{Compute: "cpx", Memory: "nps2", PartitionCount: 8},
}
var mi300XProfiles = []consts.PartitionConfig{
	{Compute: "spx", Memory: "nps1", PartitionCount: 1},
	{Compute: "dpx", Memory: "nps1", PartitionCount: 2},
	{Compute: "qpx", Memory: "nps1", PartitionCount: 4},
	{Compute: "qpx", Memory: "nps4", PartitionCount: 4},
	{Compute: "cpx", Memory: "nps1", PartitionCount: 8},
	{Compute: "cpx", Memory: "nps4", PartitionCount: 8},
}
var mi350PProfiles = []consts.PartitionConfig{
	{Compute: "spx", Memory: "nps1", PartitionCount: 1},
	{Compute: "dpx", Memory: "nps1", PartitionCount: 2},
	{Compute: "cpx", Memory: "nps1", PartitionCount: 4},
}

func stubProfiles(t *testing.T, configs map[int][]consts.PartitionConfig) {
	t.Helper()
	orig := initPartitionConfigs
	t.Cleanup(func() { initPartitionConfigs = orig })
	initPartitionConfigs = func(addresses map[int]string) (map[int][]consts.PartitionConfig, error) {
		require.Len(t, addresses, len(configs))
		return configs, nil
	}
}

func stubGPUs(t *testing.T, gpus map[string]map[string]interface{}) {
	t.Helper()
	orig := getAMDGPUs
	t.Cleanup(func() { getAMDGPUs = orig })
	getAMDGPUs = func() map[string]map[string]interface{} { return gpus }
}

func profileGPU(pci string) map[string]interface{} {
	return map[string]interface{}{
		"pciAddr": pci, "card": 1, "renderD": 128, "kfdID": pci, "numaNode": 0,
		"deviceID": "0x75a8", "productName": "Instinct", "driverVersion": "7.2.3",
		"computePartitionType": "spx", "memoryPartitionType": "nps1",
		"simdCount": 512, "cuCount": 128, "vramBytes": uint64(144) << 30,
	}
}

func TestHardwareProfilesDriveDiscovery(t *testing.T) {
	const pci = "0000:05:00.0"
	for _, tc := range []struct {
		name    string
		configs []consts.PartitionConfig
		want    map[string]int64
	}{
		{"MI350X", mi350XProfiles, map[string]int64{
			"spx-nps1": 1, "dpx-nps1": 2, "dpx-nps2": 2, "qpx-nps1": 4,
			"qpx-nps2": 4, "cpx-nps1": 8, "cpx-nps2": 8,
		}},
		{"MI300X", mi300XProfiles, map[string]int64{
			"spx-nps1": 1, "dpx-nps1": 2, "qpx-nps1": 4, "qpx-nps4": 4,
			"cpx-nps1": 8, "cpx-nps4": 8,
		}},
		{"MI350P", mi350PProfiles, map[string]int64{"spx-nps1": 1, "dpx-nps1": 2, "cpx-nps1": 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gpu := profileGPU(pci)
			if tc.name == "MI350X" {
				gpu["computePartitionType"] = "dpx"
				gpu["memoryPartitionType"] = "nps2"
			}
			stubGPUs(t, map[string]map[string]interface{}{pci: gpu})
			stubProfiles(t, map[int][]consts.PartitionConfig{0: tc.configs})
			devices, addresses, indices, err := enumerateAllPossibleDevices(true, nil)
			require.NoError(t, err)
			require.Len(t, devices, len(tc.want))
			require.Equal(t, []int{0}, indices)
			for suffix, want := range tc.want {
				name := "gpu-0-" + suffix
				require.Contains(t, devices, name)
				d := devices[name].GetDevice()
				count := d.Capacity["partitions"].Value
				require.Equal(t, want, count.Value(), name)
				if want > 1 {
					require.Equal(t, (int64(144)<<30)/want, d.Capacity["memory"].RequestPolicy.Default.Value())
					require.Equal(t, 128/want, d.Capacity["computeUnits"].RequestPolicy.Default.Value())
					require.Equal(t, 512/want, d.Capacity["simdUnits"].RequestPolicy.Default.Value())
				}
				ps := newTestPartitionState(addresses, indices, devices)
				for share := int64(0); share < want; share++ {
					_, err := ps.ReservePartition(name, fmt.Sprint(share))
					require.NoError(t, err)
				}
				_, err = ps.ReservePartition(name, "overflow")
				require.Error(t, err)
			}
		})
	}
}

func TestNodeMemoryIntersectionAndWholeGPU(t *testing.T) {
	const a, b, c = "0000:01:00.0", "0000:02:00.0", "0000:03:00.0"
	whole := profileGPU(b)
	whole["computePartitionType"] = ""
	whole["memoryPartitionType"] = ""
	whole["computeModeMissing"] = true
	stubGPUs(t, map[string]map[string]interface{}{a: profileGPU(a), b: whole, c: profileGPU(c)})
	stubProfiles(t, map[int][]consts.PartitionConfig{
		0: mi350XProfiles, 1: nil, 2: mi300XProfiles,
	})
	devices, addresses, indices, err := enumerateAllPossibleDevices(true, nil)
	require.NoError(t, err)
	require.Equal(t, map[int]string{0: a, 1: b, 2: c}, addresses)
	require.Equal(t, []int{0, 2}, indices)
	require.Len(t, devices, 9)
	require.Contains(t, devices, "gpu-1-128")
	d := devices["gpu-1-128"].GetDevice()
	require.Equal(t, "amdgpu", *d.Attributes["type"].StringValue)
	for _, key := range []resourceapi.QualifiedName{"computePartition", "memoryPartition", "partitionProfile"} {
		require.NotContains(t, d.Attributes, key)
	}
	require.NotContains(t, devices, "gpu-0-cpx-nps2")
	require.NotContains(t, devices, "gpu-2-qpx-nps4")
	require.Contains(t, devices, "gpu-2-qpx-nps1")
}

func TestProfileFailureIsNotAWholeGPU(t *testing.T) {
	const addr = "0000:05:00.0"
	gpu := profileGPU(addr)
	stubGPUs(t, map[string]map[string]interface{}{addr: gpu})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: nil})
	_, _, _, err := enumerateAllPossibleDevices(true, nil)
	require.ErrorContains(t, err, addr)
	gpu["computePartitionType"] = ""
	_, _, _, err = enumerateAllPossibleDevices(true, nil)
	require.ErrorContains(t, err, addr)
	initPartitionConfigs = func(map[int]string) (map[int][]consts.PartitionConfig, error) {
		return nil, fmt.Errorf("SMI unavailable")
	}
	_, _, _, err = enumerateAllPossibleDevices(true, nil)
	require.ErrorContains(t, err, "SMI unavailable")
	devices, _, _, err := enumerateAllPossibleDevices(false, nil)
	require.NoError(t, err)
	require.Contains(t, devices, "gpu-1-128")
}

func TestNoCommonMemoryMode(t *testing.T) {
	const a, b = "0000:01:00.0", "0000:02:00.0"
	stubGPUs(t, map[string]map[string]interface{}{a: profileGPU(a), b: profileGPU(b)})
	stubProfiles(t, map[int][]consts.PartitionConfig{
		0: {{Compute: "spx", Memory: "nps1", PartitionCount: 1}},
		1: {{Compute: "cpx", Memory: "nps4", PartitionCount: 8}},
	})
	_, _, _, err := enumerateAllPossibleDevices(true, nil)
	require.ErrorContains(t, err, "no common memory mode")
}

func TestWholeGPUOnlyNode(t *testing.T) {
	const pci = "0000:03:00.0"
	gpu := profileGPU(pci)
	gpu["productName"] = "Instinct_MI210"
	gpu["computePartitionType"] = ""
	gpu["memoryPartitionType"] = ""
	gpu["computeModeMissing"] = true
	stubGPUs(t, map[string]map[string]interface{}{pci: gpu})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: nil})
	devices, _, indices, err := enumerateAllPossibleDevices(true, nil)
	require.NoError(t, err)
	require.Empty(t, indices)
	require.Len(t, devices, 1)
	require.Contains(t, devices, "gpu-1-128")
	d := devices["gpu-1-128"].GetDevice()
	require.Equal(t, "Instinct_MI210", *d.Attributes["productName"].StringValue)
	require.NotContains(t, d.Capacity, resourceapi.QualifiedName("partitions"))
}

func TestProfilesRequireComputeControl(t *testing.T) {
	const guest, host = "0000:05:00.0", "0000:06:00.0"
	gpu := profileGPU(guest)
	gpu["computePartitionType"] = ""
	gpu["computeModeMissing"] = true
	stubGPUs(t, map[string]map[string]interface{}{guest: gpu, host: profileGPU(host)})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350PProfiles, 1: mi350XProfiles})

	devices, _, indices, err := enumerateAllPossibleDevices(true, nil)
	require.NoError(t, err)
	require.Equal(t, []int{1}, indices)
	require.Contains(t, devices, "gpu-1-128")
	require.NotContains(t, devices, "gpu-0-spx-nps1")
	require.Contains(t, devices, "gpu-1-cpx-nps2")
}

func TestProfilesWithUnreadableComputeControl(t *testing.T) {
	const addr = "0000:05:00.0"
	gpu := profileGPU(addr)
	gpu["computePartitionType"] = ""
	stubGPUs(t, map[string]map[string]interface{}{addr: gpu})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350PProfiles})
	_, _, _, err := enumerateAllPossibleDevices(true, nil)
	require.ErrorContains(t, err, "current_compute_partition")
}

func TestMissingComputeControlWithXCPChildren(t *testing.T) {
	const addr = "0000:05:00.0"
	gpu := profileGPU(addr)
	gpu["computePartitionType"] = ""
	gpu["computeModeMissing"] = true
	stubGPUs(t, map[string]map[string]interface{}{addr: gpu, "amdgpu_xcp_1": profileGPU(addr)})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350PProfiles})
	_, _, _, err := enumerateAllPossibleDevices(true, nil)
	require.ErrorContains(t, err, addr)
}
