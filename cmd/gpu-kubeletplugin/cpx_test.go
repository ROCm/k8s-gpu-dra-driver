// Copyright (c) Advanced Micro Devices, Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCPXCapacityPerGPU(t *testing.T) {
	const small = "0000:05:00.0"
	const large = "0000:e3:00.0"
	const legacy = "0000:f3:00.0"
	gpu := func(addr string, xcc int) map[string]interface{} {
		return map[string]interface{}{
			"pciAddr": addr, "computePartitionType": "spx", "memoryPartitionType": "nps1",
			"numXCC": xcc, "vramBytes": uint64(36860*xcc) << 20, "cuCount": 32 * xcc, "simdCount": 128 * xcc,
			"numaNode": 0, "deviceID": "", "productName": "", "driverVersion": "7.2.3",
		}
	}
	original := getAMDGPUs
	t.Cleanup(func() { getAMDGPUs = original })
	getAMDGPUs = func() map[string]map[string]interface{} {
		older := gpu(legacy, 8)
		delete(older, "numXCC")
		return map[string]map[string]interface{}{small: gpu(small, 4), large: gpu(large, 8), legacy: older}
	}
	devices, addresses, indices, err := enumerateAllPossibleDevices(true)
	require.NoError(t, err)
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
