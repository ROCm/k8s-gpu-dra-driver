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
	"testing"

	"github.com/stretchr/testify/assert"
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

// stubMarketNames replaces the AMD SMI market-name lookup for the test and
// returns a pointer to the number of times it was called.
func stubMarketNames(t *testing.T, names map[string]string, err error) *int {
	t.Helper()
	calls := 0
	orig := marketNamesLookup
	marketNamesLookup = func() (map[string]string, error) {
		calls++
		return names, err
	}
	t.Cleanup(func() { marketNamesLookup = orig })
	return &calls
}

func TestResolveProductName(t *testing.T) {
	const addr = "0000:19:00.0"
	tests := map[string]struct {
		sysfs      string
		sysfsErr   error
		smi        map[string]string
		smiErr     error
		want       string
		wantLookup bool
	}{
		"sysfs present is normalized, no fallback": {
			sysfs: "AMD Instinct MI300X (rev 1)\n",
			smi:   map[string]string{addr: "ignored"},
			want:  "AMD_Instinct_MI300X_rev_1",
		},
		"sysfs empty uses fallback": {
			sysfs: "\n", smi: map[string]string{addr: "AMD Instinct MI350P"},
			want: "AMD_Instinct_MI350P", wantLookup: true,
		},
		"sysfs missing uses fallback": {
			sysfsErr: os.ErrNotExist, smi: map[string]string{addr: "AMD Instinct MI350P"},
			want: "AMD_Instinct_MI350P", wantLookup: true,
		},
		"fallback is normalized": {
			sysfs: "", smi: map[string]string{addr: "  AMD Instinct (MI350P) \n"},
			want: "AMD_Instinct_MI350P", wantLookup: true,
		},
		"slash in fallback name maps to underscore": {
			sysfs: "", smi: map[string]string{addr: "AMD Instinct MI250X / MI250"},
			want: "AMD_Instinct_MI250X___MI250", wantLookup: true,
		},
		"both empty yields empty (lookup error)": {
			sysfs: "", smiErr: fmt.Errorf("no sockets"),
			want: "", wantLookup: true,
		},
		"sysfs missing and GPU absent from AMD SMI yields empty": {
			sysfsErr: os.ErrNotExist, smi: map[string]string{"0000:aa:00.0": "other"},
			want: "", wantLookup: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			resetMarketNameCache()
			t.Cleanup(resetMarketNameCache)
			calls := stubMarketNames(t, tc.smi, tc.smiErr)
			got := resolveProductName(addr, tc.sysfs, tc.sysfsErr, &marketNameSource{})
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantLookup, *calls > 0)
		})
	}
}

// stubMarketNamesFunc replaces the AMD SMI lookup with fn and returns the call counter.
func stubMarketNamesFunc(t *testing.T, fn func() (map[string]string, error)) *int {
	t.Helper()
	calls := 0
	orig := marketNamesLookup
	marketNamesLookup = func() (map[string]string, error) {
		calls++
		return fn()
	}
	t.Cleanup(func() { marketNamesLookup = orig })
	return &calls
}

// pass simulates one GetAMDGPUs call: a fresh per-pass source resolving each GPU
// that has an empty sysfs name.
func pass(addrs ...string) map[string]string {
	smi := &marketNameSource{}
	out := make(map[string]string, len(addrs))
	for _, a := range addrs {
		out[a] = resolveProductName(a, "", nil, smi)
	}
	return out
}

func TestResolveProductName_Cache(t *testing.T) {
	const a, b, c = "0000:19:00.0", "0000:29:00.0", "0000:39:00.0"
	const name = "AMD Instinct MI350P"
	const want = "AMD_Instinct_MI350P"
	setup := func(t *testing.T) {
		t.Helper()
		resetMarketNameCache()
		t.Cleanup(resetMarketNameCache)
	}

	t.Run("empty map with nil error is not pinned", func(t *testing.T) {
		setup(t)
		current := map[string]string{}
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) { return current, nil })
		assert.Equal(t, map[string]string{a: ""}, pass(a))
		current = map[string]string{a: name}
		assert.Equal(t, map[string]string{a: want}, pass(a))
		assert.Equal(t, 2, *calls)
	})

	t.Run("partial map caches what resolved and retries the rest", func(t *testing.T) {
		setup(t)
		current := map[string]string{a: name}
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) { return current, nil })
		assert.Equal(t, map[string]string{a: want, b: ""}, pass(a, b))
		assert.Equal(t, 1, *calls)

		current = map[string]string{b: name} // A is no longer reported; it must come from cache
		assert.Equal(t, map[string]string{a: want, b: want}, pass(a, b))
		assert.Equal(t, 2, *calls)
	})

	t.Run("at most one lookup per pass when the lookup fails", func(t *testing.T) {
		setup(t)
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) { return nil, fmt.Errorf("init failed") })
		pass(a, b, c)
		assert.Equal(t, 1, *calls)
		pass(a, b, c)
		assert.Equal(t, 2, *calls)
	})

	t.Run("at most one lookup per pass when the map is empty", func(t *testing.T) {
		setup(t)
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) { return map[string]string{}, nil })
		pass(a, b, c)
		assert.Equal(t, 1, *calls)
		pass(a, b, c)
		assert.Equal(t, 2, *calls)
	})

	t.Run("once every GPU is cached further passes make no lookups", func(t *testing.T) {
		setup(t)
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) {
			return map[string]string{a: name, b: name, c: name}, nil
		})
		for i := 0; i < 3; i++ {
			assert.Equal(t, map[string]string{a: want, b: want, c: want}, pass(a, b, c))
		}
		assert.Equal(t, 1, *calls)
	})

	t.Run("an empty entry never replaces a cached name", func(t *testing.T) {
		setup(t)
		current := map[string]string{a: name}
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) { return current, nil })
		pass(a)
		current = map[string]string{a: "", b: name}
		assert.Equal(t, map[string]string{a: want, b: want}, pass(a, b))
		assert.Equal(t, 2, *calls)
	})

	t.Run("all sysfs names populated never look up", func(t *testing.T) {
		setup(t)
		calls := stubMarketNamesFunc(t, func() (map[string]string, error) { return map[string]string{a: name}, nil })
		smi := &marketNameSource{}
		for _, addr := range []string{a, b, c} {
			assert.Equal(t, "AMD_Instinct_MI350_OAM", resolveProductName(addr, "AMD Instinct MI350 OAM\n", nil, smi))
		}
		assert.Equal(t, 0, *calls)
	})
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

// A GPU already in DPX has two KFD nodes. Each reports its own XCCs.
func TestGetTopologyInfoReadsXCCCount(t *testing.T) {
	root := t.TempDir()
	for node, properties := range map[string]string{
		"1": "location_id 1280\ndomain 0\ndrm_render_minor 128\nnum_xcc 2\n",
		"2": "location_id 1281\ndomain 0\ndrm_render_minor 129\nnum_xcc 2\n",
		"3": "location_id 5376\ndomain 0\ndrm_render_minor 136\nnum_xcc 8\n",
		"4": "location_id 9472\ndomain 0\ndrm_render_minor 144\n",
		"5": "location_id 58112\ndomain 0\ndrm_render_minor 152\nnum_xcc 1\n",
		"6": "location_id 58113\ndomain 0\ndrm_render_minor 153\nnum_xcc 1\n",
		"7": "location_id 58114\ndomain 0\ndrm_render_minor 154\nnum_xcc 1\n",
		"8": "location_id 58115\ndomain 0\ndrm_render_minor 155\nnum_xcc 1\n",
	} {
		dir := filepath.Join(root, "topology", "nodes", node)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "properties"), []byte(properties), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	topology := GetTopologyInfo(root)
	// Four CPX siblings reporting one XCC each are a valid four-XCC GPU.
	for render, want := range map[int]int{128: 4, 129: 4, 136: 8, 144: 0, 152: 4, 153: 4, 154: 4, 155: 4} {
		assert.False(t, topology[render].xccIncomplete)
		if got := topology[render].GPUXCCCount; got != want {
			t.Errorf("renderD%d has %d XCCs, want %d", render, got, want)
		}
	}
}

func TestGetTopologyInfoRejectsPartialXCCCounts(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"missing second", "num_xcc 2", ""},
		{"missing first", "", "num_xcc 2"},
		{"zero", "num_xcc 2", "num_xcc 0"},
		{"invalid", "num_xcc bad", "num_xcc 2"},
		{"both invalid", "num_xcc bad", "num_xcc 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for i, xcc := range []string{tc.first, tc.second, "num_xcc 8"} {
				dir := filepath.Join(root, "topology", "nodes", fmt.Sprint(i+1))
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
				props := fmt.Sprintf("location_id %d\ndomain 0\ndrm_render_minor %d\n%s\n", []int{1280, 1281, 5376}[i], 128+i, xcc)
				if err := os.WriteFile(filepath.Join(dir, "properties"), []byte(props), 0644); err != nil {
					t.Fatal(err)
				}
			}
			topo := GetTopologyInfo(root)
			assert.True(t, topo[128].xccIncomplete)
			assert.True(t, topo[129].xccIncomplete)
			assert.Zero(t, topo[128].GPUXCCCount)
			assert.Zero(t, topo[129].GPUXCCCount)
			assert.Equal(t, 8, topo[130].GPUXCCCount)
		})
	}
}
