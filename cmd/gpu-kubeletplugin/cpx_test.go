// Copyright (c) Advanced Micro Devices, Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/stretchr/testify/require"
)

func TestCPXCapacityPerGPU(t *testing.T) {
	const small, large = "0000:05:00.0", "0000:e3:00.0"
	four := profileGPU(small)
	four["vramBytes"] = uint64(36860*4) << 20
	// Current-mode sysfs and partial KFD data cannot describe all profiles.
	four["availableComputePartitions"] = "SPX, DPX"
	four["numXCC"] = 0
	stubGPUs(t, map[string]map[string]interface{}{small: four, large: profileGPU(large)})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350PProfiles, 1: mi350XProfiles})
	devices, addresses, indices, err := enumerateAllPossibleDevices(true)
	require.NoError(t, err)
	require.NotContains(t, devices, "gpu-0-qpx-nps1")
	require.Contains(t, devices, "gpu-1-qpx-nps1")
	require.NotContains(t, devices, "gpu-1-cpx-nps2")
	for name, want := range map[string]int64{
		"gpu-0-cpx-nps1": 4, "gpu-1-cpx-nps1": 8, "gpu-0-dpx-nps1": 2,
	} {
		require.Contains(t, devices, name)
		d := devices[name].GetDevice()
		count := d.Capacity["partitions"].Value
		require.Equal(t, want, count.Value(), name)
	}
	const name = "gpu-0-cpx-nps1"
	c := devices[name].GetDevice().Capacity
	require.Equal(t, int64(36860)<<20, c["memory"].RequestPolicy.Default.Value())
	require.Equal(t, int64(32), c["computeUnits"].RequestPolicy.Default.Value())
	require.Equal(t, int64(128), c["simdUnits"].RequestPolicy.Default.Value())
	ps := newTestPartitionState(addresses, indices, devices)
	_, err = ps.ReserveClaim("four", testShares("four", name, name, name, name))
	require.NoError(t, err)
	_, err = ps.ReserveClaim("fifth", testShares("fifth", name))
	require.Error(t, err)
	require.False(t, ps.HasReservation("fifth"))
}

func TestSingleShareCPXProfile(t *testing.T) {
	const addr, name = "0000:e3:00.0", "gpu-0-cpx-nps1"
	stubGPUs(t, map[string]map[string]interface{}{addr: profileGPU(addr)})
	stubProfiles(t, map[int][]consts.PartitionConfig{
		0: {{Compute: "cpx", Memory: "nps1", PartitionCount: 1}},
	})
	devices, addresses, indices, err := enumerateAllPossibleDevices(true)
	require.NoError(t, err)
	require.Len(t, devices, 1)
	require.Contains(t, devices, name)
	d := devices[name].GetDevice()
	require.Nil(t, d.AllowMultipleAllocations)
	require.Nil(t, d.Capacity["memory"].RequestPolicy)
	ps := newTestPartitionState(addresses, indices, devices)
	_, err = ps.ReserveClaim("first", testShares("first", name))
	require.NoError(t, err)
	_, err = ps.ReserveClaim("second", testShares("second", name))
	require.Error(t, err)
}

func TestSyntheticMemoryModeMustWorkOnEveryPartitionableGPU(t *testing.T) {
	const first, second = "0000:05:00.0", "0000:e3:00.0"
	stubGPUs(t, map[string]map[string]interface{}{first: profileGPU(first), second: profileGPU(second)})
	stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350XProfiles, 1: mi300XProfiles})
	devices, _, _, err := enumerateAllPossibleDevices(true)
	require.NoError(t, err)
	for _, prefix := range []string{"gpu-0-", "gpu-1-"} {
		require.Contains(t, devices, prefix+"dpx-nps1")
		require.Contains(t, devices, prefix+"cpx-nps1")
		require.NotContains(t, devices, prefix+"dpx-nps2")
		require.NotContains(t, devices, prefix+"cpx-nps4")
	}
}
