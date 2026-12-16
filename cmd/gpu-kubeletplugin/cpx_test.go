// Copyright (c) Advanced Micro Devices, Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func partitionTestGPU(addr string, xcc int) map[string]interface{} {
	// Keep whole-GPU capacities available even when the XCC count is unreadable.
	units := max(xcc, 1)
	return map[string]interface{}{
		"pciAddr": addr, "computePartitionType": "spx", "memoryPartitionType": "nps1",
		"numXCC": xcc, "vramBytes": uint64(36860*units) << 20, "cuCount": 32 * units, "simdCount": 128 * units,
		"numaNode": 0, "deviceID": "", "productName": "", "driverVersion": "7.2.3",
	}
}

func TestCPXCapacityPerGPU(t *testing.T) {
	const small = "0000:05:00.0"
	const large = "0000:e3:00.0"
	const legacy = "0000:f3:00.0"
	original := getAMDGPUs
	t.Cleanup(func() { getAMDGPUs = original })
	getAMDGPUs = func() map[string]map[string]interface{} {
		older := partitionTestGPU(legacy, 8)
		delete(older, "numXCC")
		four, eight := partitionTestGPU(small, 4), partitionTestGPU(large, 8)
		four["availableComputePartitions"] = "SPX, DPX, CPX\n"
		eight["availableComputePartitions"] = "SPX, DPX, QPX, CPX\n"
		return map[string]map[string]interface{}{small: four, large: eight, legacy: older}
	}
	devices, addresses, indices, err := enumerateAllPossibleDevices(true)
	require.NoError(t, err)
	require.NotContains(t, devices, "gpu-0-qpx-nps1")
	require.Contains(t, devices, "gpu-1-qpx-nps1")
	require.Contains(t, devices, "gpu-2-qpx-nps1")
	for name, want := range map[string]int64{
		"gpu-0-cpx-nps1": 4, "gpu-0-cpx-nps4": 4,
		"gpu-1-cpx-nps1": 8, "gpu-1-cpx-nps4": 8,
		"gpu-2-cpx-nps1": 8, "gpu-0-dpx-nps1": 2,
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

func TestSyntheticPartitionModesAndCounts(t *testing.T) {
	const addr = "0000:e3:00.0"
	orig := getAMDGPUs
	t.Cleanup(func() { getAMDGPUs = orig })
	for _, tc := range []struct {
		name, compute, memory string
		xcc                   int
		want                  map[string]int64
	}{
		{"one XCC", "SPX, DPX, QPX, CPX", "NPS1", 1,
			map[string]int64{"spx-nps1": 1, "dpx-nps1": 1, "qpx-nps1": 1, "cpx-nps1": 1}},
		{"only SPX available", "SPX", "", 1, map[string]int64{"spx-nps1": 1}},
		{"two XCCs", "SPX, DPX, QPX, CPX", "NPS1, NPS2", 2,
			map[string]int64{"spx-nps1": 1, "dpx-nps1": 2, "dpx-nps2": 2, "qpx-nps1": 2, "cpx-nps1": 2}},
		{"MI350P", "SPX, DPX, CPX\n", "NPS1\n", 4,
			map[string]int64{"spx-nps1": 1, "dpx-nps1": 2, "cpx-nps1": 4}},
		{"equal counts", "spx, qpx, cpx", "nps1 nps4", 4,
			map[string]int64{"spx-nps1": 1, "qpx-nps1": 4, "cpx-nps1": 4, "cpx-nps4": 4}},
		{"unknown compute capabilities", "", "NPS1", 6,
			map[string]int64{"spx-nps1": 1, "dpx-nps1": 2, "qpx-nps1": 4, "cpx-nps1": 6}},
		{"incomplete topology", "SPX, DPX, CPX", "", 0,
			map[string]int64{"spx-nps1": 1, "dpx-nps1": 2, "dpx-nps2": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getAMDGPUs = func() map[string]map[string]interface{} {
				gpu := partitionTestGPU(addr, tc.xcc)
				gpu["availableComputePartitions"] = tc.compute
				gpu["availableMemoryPartitions"] = tc.memory
				return map[string]map[string]interface{}{addr: gpu}
			}
			devices, addresses, indices, err := enumerateAllPossibleDevices(true)
			require.NoError(t, err)
			require.Len(t, devices, len(tc.want))
			for suffix, want := range tc.want {
				name := "gpu-0-" + suffix
				require.Contains(t, devices, name)
				d := devices[name].GetDevice()
				count := d.Capacity["partitions"].Value
				require.Equal(t, want, count.Value(), name)
				if want == 1 {
					require.Nil(t, d.AllowMultipleAllocations, name)
					require.Nil(t, d.Capacity["memory"].RequestPolicy, name)
					ps := newTestPartitionState(addresses, indices, devices)
					_, err := ps.ReserveClaim("first", testShares("first", name))
					require.NoError(t, err)
					_, err = ps.ReserveClaim("second", testShares("second", name))
					require.Error(t, err)
				} else if suffix == "qpx-nps1" && tc.xcc == 2 {
					require.Equal(t, int64(36860)<<20, d.Capacity["memory"].RequestPolicy.Default.Value())
					require.Equal(t, int64(32), d.Capacity["computeUnits"].RequestPolicy.Default.Value())
					require.Equal(t, int64(128), d.Capacity["simdUnits"].RequestPolicy.Default.Value())
				}
			}
		})
	}
}

func TestSyntheticMemoryModeMustWorkOnEveryPartitionableGPU(t *testing.T) {
	const first, second = "0000:05:00.0", "0000:e3:00.0"
	orig := getAMDGPUs
	t.Cleanup(func() { getAMDGPUs = orig })
	getAMDGPUs = func() map[string]map[string]interface{} {
		a, b := partitionTestGPU(first, 4), partitionTestGPU(second, 4)
		a["availableMemoryPartitions"] = "NPS1, NPS2"
		b["availableMemoryPartitions"] = "NPS1, NPS4"
		return map[string]map[string]interface{}{first: a, second: b}
	}
	devices, _, _, err := enumerateAllPossibleDevices(true)
	require.NoError(t, err)
	for _, prefix := range []string{"gpu-0-", "gpu-1-"} {
		require.Contains(t, devices, prefix+"dpx-nps1")
		require.Contains(t, devices, prefix+"cpx-nps1")
		require.NotContains(t, devices, prefix+"dpx-nps2")
		require.NotContains(t, devices, prefix+"cpx-nps4")
	}
}
