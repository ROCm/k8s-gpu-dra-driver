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

package amdsmi

import (
	"testing"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/stretchr/testify/require"
)

// The numeric types and NPS masks are the values returned by AMD SMI 27.2.
func TestExpandPartitionProfiles(t *testing.T) {
	for _, tc := range []struct {
		model    string
		profiles []partitionProfile
		want     map[string]int
	}{
		{"MI350X", []partitionProfile{{1, 1, 1}, {2, 2, 3}, {4, 4, 3}, {5, 8, 3}},
			map[string]int{"spx-nps1": 1, "dpx-nps1": 2, "dpx-nps2": 2, "qpx-nps1": 4, "qpx-nps2": 4, "cpx-nps1": 8, "cpx-nps2": 8}},
		{"MI350P", []partitionProfile{{1, 1, 1}, {2, 2, 1}, {5, 4, 1}},
			map[string]int{"spx-nps1": 1, "dpx-nps1": 2, "cpx-nps1": 4}},
		{"MI300X", []partitionProfile{{1, 1, 1}, {2, 2, 1}, {4, 4, 5}, {5, 8, 5}},
			map[string]int{"spx-nps1": 1, "dpx-nps1": 2, "qpx-nps1": 4, "qpx-nps4": 4, "cpx-nps1": 8, "cpx-nps4": 8}},
		{"ignore unusable rows", []partitionProfile{{1, 1, 1}, {5, 0, 1}, {4, 4, 0}, {99, 2, 1}},
			map[string]int{"spx-nps1": 1}},
		{"single share and overlapping masks", []partitionProfile{{5, 1, 1}, {5, 1, 5}},
			map[string]int{"cpx-nps1": 1, "cpx-nps4": 1}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			configs, err := expandPartitionProfiles(tc.profiles)
			require.NoError(t, err)
			require.Len(t, configs, len(tc.want))
			got := map[string]int{}
			for _, cfg := range configs {
				got[cfg.Compute+"-"+cfg.Memory] = cfg.PartitionCount
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRejectUnusablePartitionProfiles(t *testing.T) {
	for _, profiles := range [][]partitionProfile{nil, {{1, 2, 1}}, {{5, 9, 1}}, {{5, 0, 1}}, {{1, 1, 0}}, {{5, 8, 16}}, {{5, 4, 1}, {5, 8, 1}}} {
		_, err := expandPartitionProfiles(profiles)
		require.Error(t, err)
	}
}

func TestProfileModesAreSettable(t *testing.T) {
	configs, err := expandPartitionProfiles([]partitionProfile{{3, 3, 1}, {5, 8, 8}})
	require.NoError(t, err)
	require.Equal(t, []consts.PartitionConfig{{Compute: "tpx", Memory: "nps1", PartitionCount: 3}, {Compute: "cpx", Memory: "nps8", PartitionCount: 8}}, configs)
	for _, cfg := range configs {
		_, err := computePartitionToC(cfg.Compute)
		require.NoError(t, err)
		_, err = memoryPartitionToC(cfg.Memory)
		require.NoError(t, err)
	}
}

func TestDecodePartitionConfig(t *testing.T) {
	// Populate the union bytes as returned by AMD SMI. Each row selects one
	// distinct NPS bit so swapping any two bit positions changes the result.
	var cfg acceleratorProfileConfig
	cfg.num_profiles = 4
	cfg.profiles[0].profile_type = 1
	cfg.profiles[1].profile_type = 2
	cfg.profiles[2].profile_type = 4
	cfg.profiles[3].profile_type = 5
	for i := 0; i < 4; i++ {
		p := &cfg.profiles[i]
		p.num_partitions = 1 << i
		p.memory_caps[0] = 1 << (3 - i)
	}
	got, err := decodePartitionConfig(0, &cfg)
	require.NoError(t, err)
	require.Equal(t, []consts.PartitionConfig{
		{Compute: "spx", Memory: "nps8", PartitionCount: 1},
		{Compute: "dpx", Memory: "nps4", PartitionCount: 2},
		{Compute: "qpx", Memory: "nps2", PartitionCount: 4},
		{Compute: "cpx", Memory: "nps1", PartitionCount: 8},
	}, got)

	cfg.num_profiles = 33 // AMD SMI 27.2 has room for 32 profiles.
	_, err = decodePartitionConfig(0, &cfg)
	require.ErrorContains(t, err, "too many profiles")
}

func TestPartitionProfileQueryStatus(t *testing.T) {
	var cfg acceleratorProfileConfig
	for _, status := range []int{2, 3} { // NOT_SUPPORTED, NOT_YET_IMPLEMENTED
		configs, err := decodePartitionConfig(status, &cfg)
		require.NoError(t, err)
		require.Nil(t, configs)
	}
	_, err := decodePartitionConfig(30, &cfg) // BUSY
	require.ErrorContains(t, err, "status 30")
}
