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

// #include "amdsmi.h"
import "C"

import (
	"encoding/binary"
	"fmt"

	"k8s.io/klog/v2"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
)

type acceleratorProfileConfig = C.amdsmi_accelerator_partition_profile_config_t

// partitionProfile contains only the fields needed from an accelerator profile.
type partitionProfile struct {
	kind       uint32
	count      uint32
	memoryMask uint32
}

// InitPartitionConfigs binds the physical GPUs once for both discovery and
// subsequent partition changes. XCP child handles do not support this query.
// A nil slice indicates an explicit NOT_SUPPORTED response for that GPU.
func InitPartitionConfigs(addresses map[int]string) (map[int][]consts.PartitionConfig, error) {
	if err := Init(addresses); err != nil {
		return nil, fmt.Errorf("initialize AMD SMI: %w", err)
	}
	initMu.Lock()
	defer initMu.Unlock()
	configs := make(map[int][]consts.PartitionConfig, len(addresses))
	for idx, addr := range addresses {
		handle, err := getProcessorHandle(idx)
		if err != nil {
			return nil, err
		}
		var cfg acceleratorProfileConfig
		status := C.amdsmi_get_gpu_accelerator_partition_profile_config(handle, &cfg)
		if status == C.AMDSMI_STATUS_NOT_SUPPORTED {
			configs[idx] = nil
			continue
		}
		if status != C.AMDSMI_STATUS_SUCCESS {
			return nil, fmt.Errorf("AMD SMI partition profiles for GPU %d (%s): status %d", idx, addr, status)
		}
		configs[idx], err = decodePartitionConfig(&cfg)
		if err != nil {
			return nil, fmt.Errorf("AMD SMI partition profiles for GPU %d (%s): %w", idx, addr, err)
		}
	}
	return configs, nil
}

func decodePartitionConfig(cfg *acceleratorProfileConfig) ([]consts.PartitionConfig, error) {
	if int(cfg.num_profiles) > len(cfg.profiles) {
		return nil, fmt.Errorf("too many profiles: %d", cfg.num_profiles)
	}
	profiles := make([]partitionProfile, 0, cfg.num_profiles)
	for i := 0; i < int(cfg.num_profiles); i++ {
		p := &cfg.profiles[i]
		// cgo exposes the amdsmi_nps_caps_t union as four bytes.
		profiles = append(profiles, partitionProfile{
			kind:       uint32(p.profile_type),
			count:      uint32(p.num_partitions),
			memoryMask: binary.LittleEndian.Uint32(p.memory_caps[:]),
		})
	}
	return expandPartitionProfiles(profiles)
}

// Each profile owns its memory mask. Combining independent lists would
// invent pairs (for example SPX/NPS2 on an MI350X).
func expandPartitionProfiles(profiles []partitionProfile) ([]consts.PartitionConfig, error) {
	var configs []consts.PartitionConfig
	seen := make(map[[2]string]int)
	for _, p := range profiles {
		var compute string
		switch p.kind {
		case C.AMDSMI_ACCELERATOR_PARTITION_SPX:
			compute = consts.ComputePartitionSPX
		case C.AMDSMI_ACCELERATOR_PARTITION_DPX:
			compute = consts.ComputePartitionDPX
		case C.AMDSMI_ACCELERATOR_PARTITION_TPX:
			compute = consts.ComputePartitionTPX
		case C.AMDSMI_ACCELERATOR_PARTITION_QPX:
			compute = consts.ComputePartitionQPX
		case C.AMDSMI_ACCELERATOR_PARTITION_CPX:
			compute = consts.ComputePartitionCPX
		default:
			continue
		}
		// SPX always maps to a single physical render node. Multiple shares
		// would give separate claims access to the same whole GPU.
		if p.count == 0 || p.count > C.AMDSMI_MAX_ACCELERATOR_PARTITIONS ||
			(compute == consts.ComputePartitionSPX && p.count != 1) || p.memoryMask == 0 {
			klog.Warningf("Ignoring unusable %s profile (count=%d, memory mask=%#x)", compute, p.count, p.memoryMask)
			continue
		}
		for bit, memory := range []string{consts.MemoryPartitionNPS1, consts.MemoryPartitionNPS2, consts.MemoryPartitionNPS4, consts.MemoryPartitionNPS8} {
			if p.memoryMask&(1<<bit) == 0 {
				continue
			}
			key := [2]string{compute, memory}
			if count, ok := seen[key]; ok {
				if count != int(p.count) {
					return nil, fmt.Errorf("conflicting counts for %s-%s: %d and %d", compute, memory, count, p.count)
				}
				continue
			}
			seen[key] = int(p.count)
			configs = append(configs, consts.PartitionConfig{Compute: compute, Memory: memory, PartitionCount: int(p.count)})
		}
	}
	if len(configs) == 0 {
		return nil, fmt.Errorf("no usable partition profiles")
	}
	return configs, nil
}
