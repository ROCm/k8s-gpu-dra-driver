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

package amdgpu

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSemverDriverVersion(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"four components drops build metadata", "6.19.14.31400000", "6.19.14"},
		{"three components unchanged", "6.19.14", "6.19.14"},
		{"two components unchanged", "6.19", "6.19"},
		{"single component unchanged", "6", "6"},
		{"more than four components keeps first three", "6.19.14.3.1", "6.19.14"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SemverDriverVersion(tt.in); got != tt.want {
				t.Errorf("SemverDriverVersion(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestGfxTargetName(t *testing.T) {
	tests := []struct {
		version      int64
		asicRevision int64
		want         string
	}{
		{90402, 1, "gfx942"},
		{90010, 1, "gfx90a"},
		{100300, 0, "gfx1030"},
		{110501, 0, "gfx1151"},
		{120001, 0, "gfx1201"},
		{120500, 0, "gfx1250-strict"},
		{120500, 1, "gfx1250"},
		{120501, 0, "gfx1251"},
		{0, 0, ""},
	}
	for _, tt := range tests {
		if got := GfxTargetName(tt.version, tt.asicRevision); got != tt.want {
			t.Errorf("GfxTargetName(%d, %d) = %q, want %q", tt.version, tt.asicRevision, got, tt.want)
		}
	}
}

// The properties below are KFD nodes, as the kernel writes them, trimmed to the
// fields GetTopologyInfo reads: node 0 is the CPU, node 1 a Strix Halo (its real
// capability, ASIC revision 0), and nodes 2 and 3 gfx1250 at ASIC revisions 0 and 1.
func TestGetTopologyInfoReadsGfxTarget(t *testing.T) {
	root := t.TempDir()
	nodes := map[string]string{
		"0": "cpu_cores_count 32\nsimd_count 0\ngfx_target_version 0\nlocation_id 0\ndomain 0\ndrm_render_minor 0\n",
		"1": "cpu_cores_count 0\nsimd_count 80\nsimd_per_cu 2\ngfx_target_version 110501\nlocation_id 49664\ndomain 0\ndrm_render_minor 128\ncapability 671326848\n",
		"2": "cpu_cores_count 0\nsimd_count 80\nsimd_per_cu 2\ngfx_target_version 120500\nlocation_id 768\ndomain 0\ndrm_render_minor 136\ncapability 671326848\n",
		"3": "cpu_cores_count 0\nsimd_count 80\nsimd_per_cu 2\ngfx_target_version 120500\nlocation_id 1024\ndomain 0\ndrm_render_minor 144\ncapability 675521152\n",
	}
	for node, properties := range nodes {
		dir := filepath.Join(root, "topology", "nodes", node)
		if err := os.MkdirAll(filepath.Join(dir, "mem_banks", "0"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "properties"), []byte(properties), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "mem_banks", "0", "properties"), []byte("heap_type 1\nsize_in_bytes 67153870848\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	topology := GetTopologyInfo(root)

	if len(topology) != 3 {
		t.Fatalf("got %d GPU nodes, want 3: %v", len(topology), topology)
	}
	for render, want := range map[int]string{128: "gfx1151", 136: "gfx1250-strict", 144: "gfx1250"} {
		info := topology[render]
		if info == nil {
			t.Fatalf("no entry for renderD%d: %v", render, topology)
		}
		if info.GfxTarget != want {
			t.Errorf("renderD%d: GfxTarget = %q, want %q", render, info.GfxTarget, want)
		}
		if info.CUCount != 40 {
			t.Errorf("renderD%d: CUCount = %d, want 40", render, info.CUCount)
		}
	}
}

func TestResolveDRMIdentity(t *testing.T) {
	topo := map[int]*TopologyInfo{
		128: {UniqueID: "gpu-A", NodeID: 2},
		129: {UniqueID: "gpu-B", NodeID: 3},
	}
	tests := []struct {
		name                           string
		devPaths                       []string
		wantCard, wantRender, wantNode int
		wantDevID                      string
		wantOK                         bool
	}{
		{"complete device", []string{"/d/card0", "/d/renderD128"}, 0, 128, 2, "gpu-A", true},
		{"another complete device", []string{"/d/card1", "/d/renderD129"}, 1, 129, 3, "gpu-B", true},
		{"renderD without topology is still valid", []string{"/d/card4", "/d/renderD200"}, 4, 200, 0, "", true},
		// The rest resolve no complete identity, so ok is false and the caller
		// skips them instead of publishing a borrowed or default device. Each runs
		// after the complete cases above to show no state carries over.
		{"no drm entries", nil, 0, 0, 0, "", false},
		{"card without renderD", []string{"/d/card7"}, 7, 0, 0, "", false},
		{"renderD without card", []string{"/d/renderD128"}, 0, 128, 2, "gpu-A", false},
		{"malformed card suffix", []string{"/d/cardfoo", "/d/renderD128"}, 0, 128, 2, "gpu-A", false},
		{"conflicting card entries", []string{"/d/card0", "/d/card1", "/d/renderD128"}, 1, 128, 2, "gpu-A", false},
		{"empty renderD suffix", []string{"/d/card1", "/d/renderD"}, 1, 0, 0, "", false},
		{"short unrelated entry", []string{"/d/x"}, 0, 0, 0, "", false},
		{"signed card suffix", []string{"/d/card+1", "/d/renderD128"}, 0, 128, 2, "gpu-A", false},
		{"signed renderD suffix", []string{"/d/card1", "/d/renderD-128"}, 1, 0, 0, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			card, renderD, nodeId, devID, ok := resolveDRMIdentity(tt.devPaths, topo)
			if card != tt.wantCard || renderD != tt.wantRender || nodeId != tt.wantNode || devID != tt.wantDevID || ok != tt.wantOK {
				t.Fatalf("got (card=%d, renderD=%d, node=%d, devID=%q, ok=%v), want (card=%d, renderD=%d, node=%d, devID=%q, ok=%v)",
					card, renderD, nodeId, devID, ok, tt.wantCard, tt.wantRender, tt.wantNode, tt.wantDevID, tt.wantOK)
			}
		})
	}
}

// sequencedRead yields the next value for a path on each call, so a test can move a
// partition mode between the two reads that are meant to detect exactly that.
func sequencedRead(values map[string][]string) func(string) (string, error) {
	calls := make(map[string]int)
	return func(path string) (string, error) {
		seq := values[path]
		i := calls[path]
		calls[path]++
		if i >= len(seq) {
			i = len(seq) - 1
		}
		return seq[i], nil
	}
}

func TestReadStablePartitionPair(t *testing.T) {
	const computeFile, memoryFile = "compute", "memory"
	tests := []struct {
		name        string
		values      map[string][]string
		wantCompute string
		wantMemory  string
		wantErr     bool
	}{
		{
			name:        "held still",
			values:      map[string][]string{computeFile: {"spx", "spx"}, memoryFile: {"nps1", "nps1"}},
			wantCompute: "spx",
			wantMemory:  "nps1",
		},
		{
			// The MI300X case: setting NPS4 moves compute to CPX, so a pass that read
			// compute first would otherwise publish a whole GPU that is now partitioned.
			name:    "compute moved between the reads",
			values:  map[string][]string{computeFile: {"spx", "cpx"}, memoryFile: {"nps4", "nps4"}},
			wantErr: true,
		},
		{
			name:    "memory moved between the reads",
			values:  map[string][]string{computeFile: {"dpx", "dpx"}, memoryFile: {"nps1", "nps4"}},
			wantErr: true,
		},
		{
			name:   "device without partitioning reports neither mode",
			values: map[string][]string{computeFile: {"", ""}, memoryFile: {"", ""}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compute, memory, err := readStablePartitionPair(sequencedRead(tt.values), computeFile, memoryFile)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if compute != tt.wantCompute || memory != tt.wantMemory {
				t.Errorf("got (%q, %q), want (%q, %q)", compute, memory, tt.wantCompute, tt.wantMemory)
			}
		})
	}
}

// A device count cannot show that discovery has settled: a pass can lose one GPU and gain
// another, or return the same GPUs under changed mappings, with the count never moving.
func TestDiscoveryFingerprintSeparatesEqualCounts(t *testing.T) {
	device := func(pciAddr string, card, render int, kfdID, compute, memory string) map[string]map[string]any {
		return map[string]map[string]any{
			"gpu-0-128": {
				"pciAddr": pciAddr, "card": card, "renderD": render, "kfdID": kfdID, "nodeId": 1,
				"computePartitionType": compute, "memoryPartitionType": memory,
			},
		}
	}
	base := device("0000:19:00.0", 0, 128, "19000", "spx", "nps1")

	tests := []struct {
		name  string
		other map[string]map[string]any
		same  bool
	}{
		{"identical pass", device("0000:19:00.0", 0, 128, "19000", "spx", "nps1"), true},
		{"another GPU at the same count", device("0000:1a:00.0", 0, 128, "19000", "spx", "nps1"), false},
		{"card and render remapped", device("0000:19:00.0", 1, 129, "19000", "spx", "nps1"), false},
		{"different KFD identity", device("0000:19:00.0", 0, 128, "1a000", "spx", "nps1"), false},
		{"repartitioned in place", device("0000:19:00.0", 0, 128, "19000", "cpx", "nps4"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := discoveryFingerprint(tt.other) == discoveryFingerprint(base); got != tt.same {
				t.Errorf("fingerprints equal = %v, want %v (both passes hold one device)", got, tt.same)
			}
		})
	}
}

// Map iteration order is randomised, so without sorting the fingerprint would differ from
// itself between two passes over an unchanged node and never converge.
func TestDiscoveryFingerprintIsOrderStable(t *testing.T) {
	devices := make(map[string]map[string]any)
	for _, name := range []string{"gpu-c", "gpu-a", "gpu-e", "gpu-b", "gpu-d"} {
		devices[name] = map[string]any{"pciAddr": name, "card": 0, "renderD": 128}
	}

	first := discoveryFingerprint(devices)
	for range 100 {
		if got := discoveryFingerprint(devices); got != first {
			t.Fatalf("fingerprint changed over an unchanged map:\n%s\n%s", first, got)
		}
	}
}

func physical(addr, kfdID string) map[string]any {
	return map[string]any{"pciAddr": addr, "kfdID": kfdID}
}

// A partition may only inherit from exactly one physical parent. No match means the
// parent was not discovered, and two means the kfd id does not identify a GPU, so
// picking either would depend on map order.
func TestUniquePhysicalParent(t *testing.T) {
	one := map[string]map[string]any{
		"0000:19:00.0": physical("0000:19:00.0", "0000:19:00:0"),
		"0000:1a:00.0": physical("0000:1a:00.0", "0000:1a:00:0"),
	}
	two := map[string]map[string]any{
		"0000:19:00.0": physical("0000:19:00.0", "dup"),
		"0000:1a:00.0": physical("0000:1a:00.0", "dup"),
	}

	t.Run("exactly one", func(t *testing.T) {
		got, err := uniquePhysicalParent("0000:19:00:0", one)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["pciAddr"] != "0000:19:00.0" {
			t.Errorf("parent = %v, want 0000:19:00.0", got["pciAddr"])
		}
	})

	t.Run("no parent", func(t *testing.T) {
		if _, err := uniquePhysicalParent("0000:ff:00:0", one); err == nil {
			t.Error("a partition with no physical parent must be an error")
		}
	})

	t.Run("ambiguous parent names both", func(t *testing.T) {
		_, err := uniquePhysicalParent("dup", two)
		if err == nil {
			t.Fatal("two GPUs with the same kfd id must be an error")
		}
		for _, addr := range []string{"0000:19:00.0", "0000:1a:00.0"} {
			if !strings.Contains(err.Error(), addr) {
				t.Errorf("error %q does not name %s", err, addr)
			}
		}
	})
}

// Discovery settles only on two consecutive passes that skip nothing and find the same
// devices. Anything else is retried, up to discoveryAttempts.
func TestSettleDiscovery(t *testing.T) {
	defer SetDiscoveryRetry(5, 0)()
	gpus := func(cards ...int) map[string]map[string]any {
		m := map[string]map[string]any{}
		for i, card := range cards {
			addr := fmt.Sprintf("0000:%02x:00.0", 0x19+i)
			m[addr] = map[string]any{"pciAddr": addr, "card": card, "renderD": 128 + i}
		}
		return m
	}
	type pass struct {
		devices map[string]map[string]any
		skipped int
	}
	tests := []struct {
		name      string
		passes    []pass
		wantCalls int
		want      map[string]map[string]any
	}{
		{"stable from the start", []pass{{gpus(0), 0}, {gpus(0), 0}}, 2, gpus(0)},
		{"card remapped after the first pass", []pass{{gpus(0), 0}, {gpus(1), 0}, {gpus(1), 0}}, 3, gpus(1)},
		{"a device incomplete at first", []pass{{gpus(0), 1}, {gpus(0, 1), 0}, {gpus(0, 1), 0}}, 3, gpus(0, 1)},
		{"never settles", []pass{{gpus(0), 0}, {gpus(1), 0}, {gpus(2), 0}, {gpus(3), 0}, {gpus(4), 0}}, 5, gpus(4)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			got := settleDiscovery(func() (map[string]map[string]any, int) {
				p := tt.passes[min(calls, len(tt.passes)-1)]
				calls++
				return p.devices, p.skipped
			})
			if calls != tt.wantCalls || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v after %d passes, want %v after %d", got, calls, tt.want, tt.wantCalls)
			}
		})
	}
}

// The driver version is read under the sysfs root, so a test never reads the host's module.
func TestGetDriverVersionReadsSysfsRoot(t *testing.T) {
	root := setupFakeSysfs(t)
	path := filepath.Join(root, "sys/module/amdgpu/version")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("6.16.6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := GetDriverVersion(); got != "6.16.6" {
		t.Errorf("GetDriverVersion() = %q, want %q", got, "6.16.6")
	}
}

// An XCP whose KFD node has not appeared has no kfd id yet. It is counted as skipped so
// discovery retries it, even when a whole GPU without a KFD identity has the same empty id.
func TestDiscoverCountsXCPWithoutKFDNodeAsSkipped(t *testing.T) {
	root := setupFakeSysfs(t)
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gpu := func(addr, compute, memory string, card, render int) {
		dir := filepath.Join(root, "sys/module/amdgpu/drivers/pci:amdgpu", addr)
		write(filepath.Join(dir, "current_compute_partition"), compute)
		write(filepath.Join(dir, "current_memory_partition"), memory)
		write(filepath.Join(dir, "numa_node"), "0")
		write(filepath.Join(dir, "drm", fmt.Sprintf("card%d", card), "dev"), "")
		write(filepath.Join(dir, "drm", fmt.Sprintf("renderD%d", render), "dev"), "")
	}
	gpu("0000:19:00.0", "spx", "nps1", 0, 128) // no KFD node: published without a kfd id
	gpu("0000:29:00.0", "cpx", "nps1", 1, 129)
	write(filepath.Join(root, "sys/class/kfd/kfd/topology/nodes/1/properties"),
		"drm_render_minor 129\nlocation_id 10496\ndomain 0\n")
	xcp := filepath.Join(root, "sys/devices/platform/amdgpu_xcp_30")
	write(filepath.Join(xcp, "drm/card2/dev"), "")
	write(filepath.Join(xcp, "drm/renderD130/dev"), "") // its KFD node has not appeared

	devices, skipped := discoverAMDGPUs()
	if _, found := devices["amdgpu_xcp_30"]; found || skipped != 1 {
		t.Errorf("XCP published: %v, skipped %d; want it left out and counted as skipped", found, skipped)
	}
}
