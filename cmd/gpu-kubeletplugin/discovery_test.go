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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/dynamic-resource-allocation/deviceattribute"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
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
		devs, _, _, err := enumerateAllPossibleDevices(true)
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

	require.Len(t, spx, len(consts.ValidPartitionConfigs))
	require.Len(t, partitioned, len(spx))
	for name, want := range spx {
		got, ok := partitioned[name]
		require.True(t, ok, "device %s missing", name)
		assert.Equal(t, want.SyntheticPartition.MemoryBytes, got.SyntheticPartition.MemoryBytes, name)
		assert.Equal(t, want.SyntheticPartition.SimdUnits, got.SyntheticPartition.SimdUnits, name)
		assert.Equal(t, want.SyntheticPartition.ComputeUnits, got.SyntheticPartition.ComputeUnits, name)
	}
}

// Platform partitions are keyed by their amdgpu_xcp node rather than a PCI address, so
// their PCI identity has to come from the parent's address in the map, not from the key.
func TestEnumeratePartitionsUseParentPCIAddress(t *testing.T) {
	const pci = "0000:19:00.0"
	entry := func(card, render int) map[string]any {
		return map[string]any{
			"card": card, "renderD": render, "kfdID": "1", "deviceID": "0x74a1",
			"driverVersion": "6.14.0", "productName": "MI300X", "numaNode": 0,
			"pciAddr": pci, "computePartitionType": "cpx", "memoryPartitionType": "nps1",
		}
	}
	gpus := map[string]map[string]any{pci: entry(1, 128)}
	for i := range 3 {
		gpus[fmt.Sprintf("amdgpu_xcp_%d", 30+i)] = entry(2+i, 129+i)
	}
	orig := getAMDGPUs
	getAMDGPUs = func() map[string]map[string]any { return gpus }
	t.Cleanup(func() { getAMDGPUs = orig })

	devs, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)

	require.Len(t, devs, 4)
	for name, d := range devs {
		require.NotNil(t, d.AmdPartition, name)
		assert.Equal(t, pci, d.AmdPartition.Parent.PCIAddress, name)
	}
}

// Two devices that resolve to the same canonical name must not silently overwrite each
// other; discovery reports the collision, with the provenance of both sides, instead of
// dropping a GPU.
func TestAddAllocatableDeviceRejectsCollision(t *testing.T) {
	devices := make(AllocatableDevices)
	first := &AllocatableDevice{AmdGpu: &AmdGpuInfo{cardIndex: 0, renderIndex: 128, PCIAddress: "0000:03:00.0"}}
	if err := addAllocatableDevice(devices, first); err != nil {
		t.Fatalf("first insert: unexpected error %v", err)
	}

	dup := &AllocatableDevice{AmdGpu: &AmdGpuInfo{cardIndex: 0, renderIndex: 128, PCIAddress: "0000:04:00.0"}}
	err := addAllocatableDevice(devices, dup)
	if err == nil {
		t.Fatalf("colliding insert: want an error, got nil")
	}
	for _, want := range []string{"0000:03:00.0", "0000:04:00.0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("collision error %q should name the colliding device %s", err, want)
		}
	}
	if devices[first.CanonicalName()] != first {
		t.Fatalf("colliding insert overwrote the original device")
	}
}

// Each of the modes AMD defines is classified. Anything else is an error, for which
// discovery skips that GPU with a warning.
func TestClassifyComputePartition(t *testing.T) {
	for _, tc := range []struct {
		in        string
		partition bool
		wantErr   bool
	}{
		{in: "dpx", partition: true},
		{in: "tpx", partition: true}, // valid on MI300A
		{in: "qpx", partition: true},
		{in: "cpx", partition: true},
		{in: "spx"}, // the single-partition mode is a whole GPU
		{in: ""},    // no partitioning support
		{in: "invalid", wantErr: true},
		{in: "unknown", wantErr: true},
		{in: "zpx", wantErr: true},
	} {
		got, err := classifyComputePartition(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("classifyComputePartition(%q) error = %v, wantErr %v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.partition {
			t.Errorf("classifyComputePartition(%q) = %v, want %v", tc.in, got, tc.partition)
		}
	}
}

// fakeGPU describes one physical AMD GPU to lay out under a fake sysfs root.
type fakeGPU struct {
	pciAddr      string
	card, render int
	computeMode  string
	memoryMode   string
	bus, dev     int
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// fakeSysfs lays out the sysfs entries GetAMDGPUs reads and points the package
// path variables at it, so discovery can run with no AMD hardware present.
func fakeSysfs(t *testing.T, gpus []fakeGPU) {
	t.Helper()
	root := t.TempDir()
	amdgpu.SetSysfsRoot(root)
	t.Cleanup(amdgpu.ResetSysfsRoot)

	node := 1
	for _, g := range gpus {
		dir := filepath.Join(root, "sys/module/amdgpu/drivers/pci:amdgpu", g.pciAddr)
		writeFile(t, filepath.Join(dir, "current_compute_partition"), g.computeMode)
		writeFile(t, filepath.Join(dir, "current_memory_partition"), g.memoryMode)
		writeFile(t, filepath.Join(dir, "numa_node"), "0")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "drm", fmt.Sprintf("card%d", g.card)), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "drm", fmt.Sprintf("renderD%d", g.render)), 0o755))

		writeFile(t, filepath.Join(root, "sys/class/drm", fmt.Sprintf("card%d", g.card), "device/product_name"), "Instinct MI300A\n")

		// location_id packs bus and device; discovery derives the kfd id from it.
		locationID := g.bus<<8 | g.dev<<3
		props := fmt.Sprintf("drm_render_minor %d\nlocation_id %d\ndomain 0\nsimd_count 304\nsimd_per_cu 4\nsize_in_bytes 137438953472\n", g.render, locationID)
		writeFile(t, filepath.Join(root, "sys/class/kfd/kfd/topology/nodes", fmt.Sprint(node), "properties"), props)
		node++
	}
}

// A GPU reporting a partition mode this driver was not written against must still be
// discovered. tpx is the concrete case: it is valid on MI300A.
func TestEnumerateDiscoversUnlistedPartitionMode(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, 0)() // two identical passes settle; skip the real backoff
	for _, mode := range []string{"dpx", "tpx", "qpx", "cpx"} {
		t.Run(mode, func(t *testing.T) {
			fakeSysfs(t, []fakeGPU{
				{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: mode, memoryMode: "nps1", bus: 0x19, dev: 0},
			})

			devices, _, _, err := enumerateAllPossibleDevices(false)
			require.NoError(t, err)
			require.Len(t, devices, 1, "the %s device must be discovered", mode)

			for name, d := range devices {
				require.NotNil(t, d.AmdPartition, "%s must be modelled as a partition, got %s", mode, d.Type())
				require.Equal(t, mode+"_nps1", d.AmdPartition.PartitionProfile)
				t.Logf("%s -> %s profile=%s", mode, name, d.AmdPartition.PartitionProfile)
			}
		})
	}
}

// fakeXCP adds a platform XCP partition that belongs to the physical GPU at the same
// bus/device, which is how discovery ties a partition to its parent.
func fakeXCP(t *testing.T, xcpIndex, card, render, bus, dev, node int) {
	t.Helper()
	root := filepath.Dir(filepath.Dir(filepath.Dir(amdgpu.PlatformDevicesPath)))
	xcp := filepath.Join(amdgpu.PlatformDevicesPath, fmt.Sprintf("amdgpu_xcp_%d", xcpIndex))
	require.NoError(t, os.MkdirAll(filepath.Join(xcp, "drm", fmt.Sprintf("card%d", card)), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(xcp, "drm", fmt.Sprintf("renderD%d", render)), 0o755))

	locationID := bus<<8 | dev<<3
	props := fmt.Sprintf("drm_render_minor %d\nlocation_id %d\ndomain 0\nsimd_count 38\nsimd_per_cu 4\nsize_in_bytes 17179869184\n", render, locationID)
	writeFile(t, filepath.Join(root, "sys/class/kfd/kfd/topology/nodes", fmt.Sprint(node), "properties"), props)
}

// Every partition must inherit the PCI address of the physical GPU that shares its kfd id,
// on every run: map order must not let a partition match an XCP sibling instead.
func TestEnumerateAttachesPartitionsToPhysicalParent(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, 0)() // two identical passes settle; skip the real backoff
	for run := range 40 {
		func() {
			fakeSysfs(t, []fakeGPU{
				{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "cpx", memoryMode: "nps1", bus: 0x19, dev: 0},
			})
			fakeXCP(t, 30, 1, 129, 0x19, 0, 10)
			fakeXCP(t, 31, 2, 130, 0x19, 0, 11)
			fakeXCP(t, 32, 3, 131, 0x19, 0, 12)

			devices, _, _, err := enumerateAllPossibleDevices(false)
			require.NoError(t, err)

			partitions := 0
			for name, d := range devices {
				if d.AmdPartition == nil {
					continue
				}
				partitions++
				require.NotNil(t, d.AmdPartition.Parent, "%s has no parent", name)
				require.Equal(t, "0000:19:00.0", d.AmdPartition.Parent.PCIAddress,
					"run %d: %s did not inherit the physical parent BDF", run, name)
			}
			require.Equal(t, 4, partitions, "run %d: expected 4 partitions (the cpx physical entry plus 3 XCPs), got %d", run, partitions)
		}()
	}
}

// A GPU whose DRM entries are missing is skipped, not published with the previous GPU's
// card, render, or kfd identity.
func TestEnumerateSkipsIncompleteIdentityWithoutBorrowing(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(1, 0)() // the device stays incomplete; no need to wait out the backoff
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "spx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})
	// A second amdgpu-bound device with no drm entries and no topology node.
	incomplete := filepath.Join(amdgpu.AMDGPUDriversPath, "pci:amdgpu", "0000:1a:00.0")
	writeFile(t, filepath.Join(incomplete, "current_compute_partition"), "spx")
	writeFile(t, filepath.Join(incomplete, "current_memory_partition"), "nps1")
	writeFile(t, filepath.Join(incomplete, "numa_node"), "0")

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)

	for name, d := range devices {
		t.Logf("discovered %s (%s)", name, d.Type())
	}
	require.Len(t, devices, 1, "only the complete GPU may be published")
	_, ok := devices["gpu-0-128"]
	require.True(t, ok, "the complete GPU keeps its own identity")
}

// During a GPU reset both partition files fail to read (EPERM). That must not read as
// "no partitioning support", which would publish a partitioned GPU as one whole device.
func TestEnumerateSkipsDeviceWithUnreadablePartitionFile(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(1, 0)() // the device stays incomplete; no need to wait out the backoff
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "cpx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})
	// A directory fails the read as EISDIR for any user, root included.
	for _, f := range []string{"current_compute_partition", "current_memory_partition"} {
		p := filepath.Join(amdgpu.AMDGPUDriversPath, "pci:amdgpu", "0000:19:00.0", f)
		require.NoError(t, os.Remove(p))
		require.NoError(t, os.MkdirAll(p, 0o755))
	}

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)
	require.Empty(t, devices, "an unreadable partition mode must not become a whole GPU")
}

// A GPU in a partition mode whose KFD identity is not ready yet must not be published:
// its partitions are skipped for the same missing id, so it would advertise part of a
// partitioned GPU as if it were the whole topology.
func TestEnumerateSkipsPartitionedGPUWithoutKFDIdentity(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(1, 0)() // the identity never appears in this test
	for _, mode := range []string{"dpx", "tpx"} {
		t.Run(mode, func(t *testing.T) {
			fakeSysfs(t, []fakeGPU{
				{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: mode, memoryMode: "nps1", bus: 0x19, dev: 0},
			})
			// Drop the topology node so the kfd identity cannot resolve.
			require.NoError(t, os.RemoveAll(filepath.Join(amdgpu.KFDTopologyPath, "topology")))

			devices, _, _, err := enumerateAllPossibleDevices(false)
			require.NoError(t, err)
			require.Empty(t, devices, "no partial topology may be published for %s", mode)
		})
	}
}

// A GPU bound to amdgpu whose DRM entries appear a moment after the plugin starts must
// end up published. Discovery runs once, so without a retry it would stay missing until
// the process restarts even though the hardware is fine.
func TestEnumerateRetriesUntilDRMEntriesAppear(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(20, 20*time.Millisecond)()
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "spx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})

	// Take the drm entries away, then put them back while discovery is retrying.
	drm := filepath.Join(amdgpu.AMDGPUDriversPath, "pci:amdgpu", "0000:19:00.0", "drm")
	require.NoError(t, os.RemoveAll(drm))
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.MkdirAll(filepath.Join(drm, "card0"), 0o755)
		_ = os.MkdirAll(filepath.Join(drm, "renderD128"), 0o755)
	}()

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)
	require.Contains(t, devices, "gpu-0-128", "the GPU must be published once its entries appear")
}

// Without the retry the same GPU is lost, so the retry, not the delay, is what publishes it.
func TestEnumerateWithoutRetryLosesLateDRMEntries(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(1, 0)()
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "spx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})
	require.NoError(t, os.RemoveAll(filepath.Join(amdgpu.AMDGPUDriversPath, "pci:amdgpu", "0000:19:00.0", "drm")))

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)
	require.Empty(t, devices, "a single attempt cannot see entries that appear later")
}

// Only one of the two partition files present is a partial read of a changing tree, not
// a GPU without partitioning support, so it must be retried rather than published whole.
func TestEnumerateRetriesOnHalfPresentPartitionState(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(1, 0)()
	for _, missing := range []string{"current_memory_partition", "current_compute_partition"} {
		t.Run("missing "+missing, func(t *testing.T) {
			fakeSysfs(t, []fakeGPU{
				{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "dpx", memoryMode: "nps1", bus: 0x19, dev: 0},
			})
			require.NoError(t, os.Remove(filepath.Join(amdgpu.AMDGPUDriversPath, "pci:amdgpu", "0000:19:00.0", missing)))

			devices, _, _, err := enumerateAllPossibleDevices(false)
			require.NoError(t, err)
			require.Empty(t, devices, "a half-present partition state must not be published")
		})
	}
}

// A GPU with no partitioning support reports neither mode, and an empty memory mode is the
// kernel saying so rather than a value to validate. It must still be published.
func TestEnumeratePublishesGPUWithoutPartitionSupport(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(1, 0)()
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "", memoryMode: "", bus: 0x19, dev: 0},
	})

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)
	require.Len(t, devices, 1, "a GPU that does not support partitioning must still be published")
}

// The amdgpu sysfs root disappearing during a driver reload must stay retryable instead
// of reading as a completed discovery that happens to have found nothing.
func TestEnumerateDoesNotAcceptAVanishedDriverRoot(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(20, 20*time.Millisecond)()
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "spx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})
	root := amdgpu.AMDGPUDriversPath
	stash := root + ".away"
	require.NoError(t, os.Rename(root, stash))
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = os.Rename(stash, root)
	}()

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)
	require.Contains(t, devices, "gpu-0-128", "the GPU must be found once the driver root is back")
}

// GetAMDGPUs also runs on every synthetic-partition Prepare, under the DeviceState lock, so
// it must not wait for discovery to settle the way startup does.
func TestGetAMDGPUsDoesNotWaitToSettle(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, time.Hour)()
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "spx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})

	done := make(chan map[string]map[string]interface{}, 1)
	go func() { done <- amdgpu.GetAMDGPUs() }()
	select {
	case devices := <-done:
		require.Len(t, devices, 1)
	case <-time.After(10 * time.Second):
		t.Fatal("GetAMDGPUs waited out the startup settle backoff")
	}
}

// numa_node is -1 on a host without NUMA. That is the parent's real value, and its
// partitions must still be discovered.
func TestEnumerateKeepsPartitionsWithoutNUMAAffinity(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, 0)() // two identical passes settle; skip the real backoff
	fakeSysfs(t, []fakeGPU{
		{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "cpx", memoryMode: "nps1", bus: 0x19, dev: 0},
	})
	writeFile(t, filepath.Join(amdgpu.AMDGPUDriversPath, "pci:amdgpu", "0000:19:00.0", "numa_node"), "-1")
	fakeXCP(t, 30, 1, 129, 0x19, 0, 10)

	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err)

	partitions := 0
	for _, d := range devices {
		if d.AmdPartition != nil {
			partitions++
		}
	}
	require.Equal(t, 2, partitions, "the cpx physical entry and its XCP")
}

// enumerateWithBystander runs discovery over gpu and a healthy whole GPU next to it, and
// fails the test if the healthy one is not published.
func enumerateWithBystander(t *testing.T, gpu fakeGPU) AllocatableDevices {
	t.Helper()
	fakeSysfs(t, []fakeGPU{gpu, {pciAddr: "0000:29:00.0", card: 4, render: 132, computeMode: "spx", memoryMode: "nps1", bus: 0x29, dev: 0}})
	devices, _, _, err := enumerateAllPossibleDevices(false)
	require.NoError(t, err, "one GPU must not fail discovery for the node")
	require.Contains(t, devices, "gpu-4-132")
	return devices
}

// The kernel reports UNKNOWN when it cannot read the compute mode, so that GPU may be whole
// or partitioned and is skipped; a mode the driver does not know is treated the same way.
func TestEnumerateSkipsUnknownPartitionMode(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, 0)() // two identical passes settle; skip the real backoff
	for _, mode := range []string{"zpx", "invalid", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			devices := enumerateWithBystander(t, fakeGPU{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: mode, memoryMode: "nps1", bus: 0x19, dev: 0})
			require.Len(t, devices, 1, "%q must not be published", mode)
		})
	}
}

// A partition's profile needs a memory mode the driver can interpret.
func TestEnumerateSkipsPartitionWithUnknownMemoryMode(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, 0)() // two identical passes settle; skip the real backoff
	for _, mode := range []string{"unknown", "garbage"} {
		t.Run(mode, func(t *testing.T) {
			devices := enumerateWithBystander(t, fakeGPU{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "dpx", memoryMode: mode, bus: 0x19, dev: 0})
			require.Len(t, devices, 1, "a dpx partition with memory mode %q must not be published", mode)
		})
	}
}

// A whole GPU is usable whatever its memory mode, and an SR-IOV VF can report UNKNOWN for
// good, so it is published without a profile rather than as spx_unknown.
func TestEnumeratePublishesWholeGPUWithUnknownMemoryMode(t *testing.T) {
	defer amdgpu.SetDiscoveryRetry(2, 0)() // two identical passes settle; skip the real backoff
	for _, mode := range []string{"unknown", "garbage", "nps5"} {
		t.Run(mode, func(t *testing.T) {
			devices := enumerateWithBystander(t, fakeGPU{pciAddr: "0000:19:00.0", card: 0, render: 128, computeMode: "spx", memoryMode: mode, bus: 0x19, dev: 0})
			require.Contains(t, devices, "gpu-0-128")
			require.Empty(t, devices["gpu-0-128"].AmdGpu.PartitionProfile)
			require.Equal(t, "spx_nps1", devices["gpu-4-132"].AmdGpu.PartitionProfile)
		})
	}
}
