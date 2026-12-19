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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/utils/ptr"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"
)

func TestNUMAAttributeForm(t *testing.T) {
	assert.Equal(t, deviceattribute.ScalarAttribute, numaAttributeForm(false))
	assert.Equal(t, deviceattribute.ListAttribute, numaAttributeForm(true))
}

func TestConfiguredNUMAAttributeForm(t *testing.T) {
	fg := featuregates.FeatureGates()
	wasEnabled := fg.Enabled(featuregates.DRAListTypeAttributes)
	restore := "false"
	if wasEnabled {
		restore = "true"
	}
	t.Cleanup(func() {
		require.NoError(t, fg.Set(string(featuregates.DRAListTypeAttributes)+"="+restore))
	})

	require.NoError(t, fg.Set(string(featuregates.DRAListTypeAttributes)+"=false"))
	assert.Equal(t, deviceattribute.ScalarAttribute, configuredNUMAAttributeForm())

	require.NoError(t, fg.Set(string(featuregates.DRAListTypeAttributes)+"=true"))
	assert.Equal(t, deviceattribute.ListAttribute, configuredNUMAAttributeForm())
}

// TestGetPcieInfoKeepsNUMAWhenPCIeRootFails covers a sysfs layout where the
// PCIe-root symlink resolution fails (e.g. an unsupported device path) but
// numa_node is still directly readable. Both lookups must run independently
// so the NUMA data survives the PCIe-root failure.
func TestGetPcieInfoKeepsNUMAWhenPCIeRootFails(t *testing.T) {
	const pciAddr = "0000:04:1f.0"
	root := t.TempDir()
	devDir := filepath.Join(root, "bus", "pci", "devices", pciAddr)
	require.NoError(t, os.MkdirAll(devDir, 0o755))
	// A plain directory, not a symlink into /sys/devices, so
	// GetPCIeRootAttributeByPCIBusID fails to resolve the PCIe root.
	require.NoError(t, os.WriteFile(filepath.Join(devDir, "numa_node"), []byte("7\n"), 0o644))

	topo, err := getPcieInfo(pciAddr, deviceattribute.WithFSFromRoot(root))

	require.Error(t, err)
	assert.Empty(t, topo.pcieRoot.Name, "PCIe root attribute should be empty on resolution failure")
	require.NotEmpty(t, topo.numaNode.Name, "NUMA attribute should survive a PCIe-root failure")
	require.NotNil(t, topo.numaNode.Value.IntValue)
	assert.Equal(t, int64(7), *topo.numaNode.Value.IntValue)
}

func TestPartitionTopologyUsesParentPCIAddress(t *testing.T) {
	const bdf = "0000:e3:00.0"
	root := t.TempDir()
	bus := filepath.Join(root, "bus", "pci", "devices")
	gpu := filepath.Join(root, "devices", "pci0000:e0", bdf)
	require.NoError(t, os.MkdirAll(bus, 0o755))
	require.NoError(t, os.MkdirAll(gpu, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gpu, "numa_node"), []byte("1\n"), 0o644))
	require.NoError(t, os.Symlink("../../../devices/pci0000:e0/"+bdf, filepath.Join(bus, bdf)))

	// Only the first partition is keyed by PCI address. The others use XCP platform names.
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
	}
	devices, _, _, err := enumerateAMDGPUs(entries, false, nil, deviceattribute.WithFSFromRoot(root))
	require.NoError(t, err)
	require.Len(t, devices, 2)
	for _, name := range []string{"gpu-1-128", "gpu-2-129"} {
		d := devices[name]
		require.NotNil(t, d)
		assert.Equal(t, bdf, d.GetPCIAddress(), name)
		attrs := d.GetDevice().Attributes
		assert.Equal(t, ptr.To(bdf), attrs["resource.kubernetes.io/pciBusID"].StringValue, name)
		assert.Equal(t, ptr.To("pci0000:e0"), attrs["resource.kubernetes.io/pcieRoot"].StringValue, name)
		assert.Equal(t, ptr.To(int64(1)), attrs["resource.kubernetes.io/numaNode"].IntValue, name)
	}
}

func TestEnumerateAMDGPUsSkipsInvalidPCIAddresses(t *testing.T) {
	const valid = "0000:04:00.0"
	entries := map[string]map[string]interface{}{
		"0000:01:00.0": {},
		"0000:02:00.0": {"pciAddr": ""},
		"0000:03:00.0": {"pciAddr": 3},
		valid: {
			"pciAddr": valid, "card": 1, "renderD": 128,
			"computePartitionType": "", "memoryPartitionType": "",
			"kfdID": "123", "deviceID": "0x75a0", "driverVersion": "7.2.3",
			"productName": "GPU", "numaNode": 0, "vramBytes": uint64(1 << 30),
		},
	}
	entries[valid]["computeModeMissing"] = true
	stubProfiles(t, map[int][]consts.PartitionConfig{0: nil})
	for _, synthetic := range []bool{false, true} {
		devices, addresses, _, err := enumerateAMDGPUs(entries, synthetic, nil, deviceattribute.WithFSFromRoot(t.TempDir()))
		require.NoError(t, err)
		require.Len(t, devices, 1)
		require.Contains(t, devices, "gpu-1-128")
		if synthetic {
			require.Equal(t, map[int]string{0: valid}, addresses)
		}
	}
}

func TestGetMemoryBytes(t *testing.T) {
	withVram := map[string]interface{}{"vramBytes": uint64(16 * 1024 * 1024 * 1024)}
	assert.Equal(t, uint64(16*1024*1024*1024), getMemoryBytes(withVram, "device", "0000:00:00.0"))

	// Unreadable VRAM reports 0 instead of a fabricated capacity.
	assert.Equal(t, uint64(0), getMemoryBytes(map[string]interface{}{}, "device", "0000:00:00.0"))
	assert.Equal(t, uint64(0), getMemoryBytes(map[string]interface{}{"vramBytes": uint64(0)}, "partition", "0000:00:00.0"))
}

func TestWholeGPUBaseline(t *testing.T) {
	const parent = "0000:19:00.0"
	const other = "0000:3b:00.0"
	entry := func(pci string, simd, cu int, vram uint64) map[string]interface{} {
		return map[string]interface{}{"pciAddr": pci, "simdCount": simd, "cuCount": cu, "vramBytes": vram}
	}
	const whole = uint64(309220868096)

	t.Run("SPX single entry is unchanged", func(t *testing.T) {
		gpus := map[string]map[string]interface{}{
			parent: entry(parent, 1024, 256, whole),
			other:  entry(other, 1024, 256, whole),
		}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 1024, simd)
		assert.Equal(t, 256, cu)
		assert.Equal(t, whole, mem)
	})

	t.Run("already CPX sums parent and sub-partitions", func(t *testing.T) {
		share := whole / 8
		gpus := map[string]map[string]interface{}{
			parent: entry(parent, 128, 32, share),
			other:  entry(other, 1024, 256, whole),
		}
		for i := 1; i < 8; i++ {
			gpus["/sys/devices/platform/amdgpu_xcp_"+string(rune('0'+i))] = entry(parent, 128, 32, share)
		}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 1024, simd)
		assert.Equal(t, 256, cu)
		assert.Equal(t, whole, mem)
		// Per-partition values match the SPX case.
		assert.Equal(t, 128, simd/8)
		assert.Equal(t, whole/8, mem/8)
	})

	t.Run("unequal shares sum to the total", func(t *testing.T) {
		gpus := map[string]map[string]interface{}{
			parent:      entry(parent, 512, 128, whole/2+4*1024*1024),
			"xcp_1":     entry(parent, 512, 128, whole/2-4*1024*1024),
			"unrelated": entry(other, 1024, 256, whole),
		}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 1024, simd)
		assert.Equal(t, 256, cu)
		assert.Equal(t, whole, mem)
	})
}

func TestWholeGPUBaselineUnreadableShares(t *testing.T) {
	const parent = "0000:19:00.0"
	entry := func(pci string, simd, cu int, vram uint64) map[string]interface{} {
		return map[string]interface{}{"pciAddr": pci, "simdCount": simd, "cuCount": cu, "vramBytes": vram}
	}
	const share = uint64(38652608512)

	t.Run("parent memory unreadable yields 0 memory but sums SIMD and CU", func(t *testing.T) {
		gpus := map[string]map[string]interface{}{parent: entry(parent, 128, 32, 0)}
		for _, k := range []string{"xcp_1", "xcp_2"} {
			gpus[k] = entry(parent, 128, 32, share)
		}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 384, simd)
		assert.Equal(t, 96, cu)
		assert.Equal(t, uint64(0), mem)
	})

	t.Run("sub-partition with zero SIMD yields 0 SIMD only", func(t *testing.T) {
		gpus := map[string]map[string]interface{}{
			parent:  entry(parent, 128, 32, share),
			"xcp_1": entry(parent, 0, 32, share),
			"xcp_2": entry(parent, 128, 32, share),
		}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 0, simd)
		assert.Equal(t, 96, cu)
		assert.Equal(t, 3*share, mem)
	})

	t.Run("all readable sums", func(t *testing.T) {
		gpus := map[string]map[string]interface{}{
			parent:  entry(parent, 128, 32, share),
			"xcp_1": entry(parent, 128, 32, share),
		}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 256, simd)
		assert.Equal(t, 64, cu)
		assert.Equal(t, 2*share, mem)
	})

	t.Run("single unreadable entry behaves as before", func(t *testing.T) {
		gpus := map[string]map[string]interface{}{parent: entry(parent, 1024, 256, 0)}
		simd, cu, mem := wholeGPUBaseline(gpus, parent)
		assert.Equal(t, 1024, simd)
		assert.Equal(t, 256, cu)
		assert.Equal(t, uint64(0), mem)
	})
}

// TestEnumerateAllPossibleDevicesSyntheticBaseline feeds SPX and already-CPX
// shaped GPU maps through enumerateAllPossibleDevices and checks the synthetic
// devices advertise identical per-partition numbers.
func TestEnumerateAllPossibleDevicesSyntheticBaseline(t *testing.T) {
	stubProfiles(t, map[int][]consts.PartitionConfig{0: mi350XProfiles})
	const pci = "0000:19:00.0"
	const whole = uint64(309220868096)
	parentEntry := func(simd, cu int, vram uint64) map[string]interface{} {
		return map[string]interface{}{
			"card": 1, "renderD": 128, "kfdID": "1", "deviceID": "0x75a0",
			"driverVersion": "6.14.0", "productName": "MI350X", "numaNode": 0,
			"pciAddr": pci, "computePartitionType": "spx", "memoryPartitionType": "nps1",
			"simdCount": simd, "cuCount": cu, "vramBytes": vram,
		}
	}
	run := func(gpus map[string]map[string]interface{}) AllocatableDevices {
		orig := getAMDGPUs
		getAMDGPUs = func() map[string]map[string]interface{} { return gpus }
		t.Cleanup(func() { getAMDGPUs = orig })
		devs, _, _, err := enumerateAllPossibleDevices(true, nil)
		require.NoError(t, err)
		return devs
	}

	spx := run(map[string]map[string]interface{}{pci: parentEntry(1024, 256, whole)})

	cpx := map[string]map[string]interface{}{pci: parentEntry(128, 32, whole/8)}
	for i := 1; i < 8; i++ {
		cpx[fmt.Sprintf("/sys/devices/platform/amdgpu_xcp_%d", i)] = map[string]interface{}{
			"pciAddr": pci, "simdCount": 128, "cuCount": 32, "vramBytes": whole / 8,
		}
	}
	partitioned := run(cpx)

	require.Len(t, spx, len(mi350XProfiles))
	require.Len(t, partitioned, len(spx))
	for name, want := range spx {
		got, ok := partitioned[name]
		require.True(t, ok, "device %s missing", name)
		assert.Equal(t, want.SyntheticPartition.MemoryBytes, got.SyntheticPartition.MemoryBytes, name)
		assert.Equal(t, want.SyntheticPartition.SimdUnits, got.SyntheticPartition.SimdUnits, name)
		assert.Equal(t, want.SyntheticPartition.ComputeUnits, got.SyntheticPartition.ComputeUnits, name)
	}
}
