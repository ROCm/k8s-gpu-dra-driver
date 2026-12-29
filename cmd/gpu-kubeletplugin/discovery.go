/*
 * Copyright 2023 The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the \"License\");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an \"AS IS\" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdsmi"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	klog "k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
)

func parseDeviceName(name string) (int, int, error) {
	var card, renderD int
	_, err := fmt.Sscanf(name, "gpu-%d-%d", &card, &renderD)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to parse device name %s: %v", name, err)
	}
	return card, renderD, nil
}

// Helper function to extract topology information from GPU info map
func extractTopologyInfo(gpuInfoMap map[string]interface{}) (simdUnits, computeUnits int) {
	if simdCount, ok := gpuInfoMap["simdCount"].(int); ok {
		simdUnits = simdCount
	}
	if cuCount, ok := gpuInfoMap["cuCount"].(int); ok {
		computeUnits = cuCount
	}
	return
}

// getMemoryBytes returns the device VRAM in bytes. 0 is a sentinel for unreadable
// VRAM, not a measured capacity; discovery re-runs on restart.
func getMemoryBytes(gpuInfoMap map[string]interface{}, deviceType, pciAddr string) uint64 {
	if vramBytes, ok := gpuInfoMap["vramBytes"].(uint64); ok && vramBytes > 0 {
		return vramBytes
	}
	klog.Warningf("VRAM info not available for %s %s, reporting 0", deviceType, pciAddr)
	return 0
}

// wholeGPUBaseline returns the whole-GPU SIMD units, CUs and VRAM for the
// physical GPU keyed by parentKey. When the GPU is already in a partitioned
// compute mode, its own KFD entry reports only one partition's share and each
// amdgpu_xcp_* sub-partition entry (same "pciAddr" as the parent, different map
// key) reports its own share; the shares sum to the whole-GPU figure. In SPX
// there are no sub-partition entries and the parent's values are returned as-is.
//
// Each quantity is handled independently: if any contributing entry has it
// unreadable (0), the sum would look valid but be short, so the baseline for
// that quantity is 0, matching the driver's convention for unreadable VRAM.
func wholeGPUBaseline(allAMDGPUs map[string]map[string]interface{}, parentKey string) (simdUnits, computeUnits int, memoryBytes uint64) {
	parent := allAMDGPUs[parentKey]
	simdUnits, computeUnits = extractTopologyInfo(parent)
	memoryBytes = getMemoryBytes(parent, "device", parentKey)

	subKeys := make([]string, 0)
	for key, entry := range allAMDGPUs {
		if key == parentKey {
			continue
		}
		if entryPciAddr, ok := entry["pciAddr"].(string); ok && entryPciAddr == parentKey {
			subKeys = append(subKeys, key)
		}
	}
	if len(subKeys) == 0 {
		return simdUnits, computeUnits, memoryBytes
	}

	simdBad, cuBad, memBad := simdUnits == 0, computeUnits == 0, memoryBytes == 0
	for _, key := range subKeys {
		entry := allAMDGPUs[key]
		simd, cu := extractTopologyInfo(entry)
		vram, _ := entry["vramBytes"].(uint64)
		simdBad = simdBad || simd == 0
		cuBad = cuBad || cu == 0
		memBad = memBad || vram == 0
		simdUnits += simd
		computeUnits += cu
		memoryBytes += vram
	}
	if simdBad {
		klog.Warningf("SIMD count unreadable for GPU %s or one of its sub-partitions, reporting 0", parentKey)
		simdUnits = 0
	}
	if cuBad {
		klog.Warningf("CU count unreadable for GPU %s or one of its sub-partitions, reporting 0", parentKey)
		computeUnits = 0
	}
	if memBad {
		klog.Warningf("VRAM info unreadable for GPU %s or one of its sub-partitions, reporting 0", parentKey)
		memoryBytes = 0
	}
	return simdUnits, computeUnits, memoryBytes
}

// shareable reports whether a full GPU is published for sharing. A GPU needs at
// least two memory steps, since the request policy's minimum plus one step must
// fit in its capacity; a GPU whose memory is unreadable (0) stays exclusive.
func shareable(gpuSharing bool, pciAddr string, memoryBytes uint64) bool {
	if !gpuSharing {
		return false
	}
	if memoryBytes < 2*consts.SharedMemoryStep {
		klog.Warningf("GPU %s has %d bytes of memory, too little to share; publishing it for exclusive use", pciAddr, memoryBytes)
		return false
	}
	return true
}

type topologyAttrs struct {
	pcieRoot deviceattribute.DeviceAttribute
	pciBusID deviceattribute.DeviceAttribute
	numaNode deviceattribute.DeviceAttribute
}

func numaAttributeForm(listEnabled bool) deviceattribute.AttributeForm {
	if listEnabled {
		return deviceattribute.ListAttribute
	}
	return deviceattribute.ScalarAttribute
}

func configuredNUMAAttributeForm() deviceattribute.AttributeForm {
	return numaAttributeForm(featuregates.Enabled(featuregates.DRAListTypeAttributes))
}

func getPcieInfo(pciAddr string, mods ...deviceattribute.MachineModifier) (topologyAttrs, error) {
	var topo topologyAttrs
	var errs []error

	pcieRootAttr, err := deviceattribute.GetPCIeRootAttributeByPCIBusID(pciAddr, mods...)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to get PCIe root attribute for device %s: %w", pciAddr, err))
	} else {
		topo.pcieRoot = pcieRootAttr
	}

	pciBusIDAttr, err := deviceattribute.GetPCIBusIDAttribute(pciAddr)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to get PCI Bus ID attribute for device %s: %w", pciAddr, err))
	} else {
		topo.pciBusID = pciBusIDAttr
	}

	// Unlike pcieRoot/pciBusID above, a missing NUMA attribute isn't joined into
	// the returned error: it's expected for devices with no NUMA affinity, so a
	// V(2) log is enough and callers shouldn't surface it as a warning.
	numaNodeAttr, err := deviceattribute.GetNUMANodeAttributeByPCIBusID(pciAddr, configuredNUMAAttributeForm(), mods...)
	if err != nil {
		klog.V(2).Infof("Standard numaNode attribute unavailable for %s: %v", pciAddr, err)
	} else {
		topo.numaNode = numaNodeAttr
	}

	return topo, errors.Join(errs...)
}

// getAMDGPUs is the source of the discovered GPU map; tests replace it.
var getAMDGPUs = amdgpu.GetAMDGPUs
var initPartitionConfigs = amdsmi.InitPartitionConfigs

// ApplyPartition changes memory mode on every partitionable GPU. Intersect
// their memory modes, keeping each GPU's own compute/memory pairs intact.
func commonMemoryModes(configs map[int][]consts.PartitionConfig) sets.Set[string] {
	var common sets.Set[string]
	for _, gpu := range configs {
		if gpu == nil { // Whole GPUs do not participate in the reload.
			continue
		}
		modes := sets.New[string]()
		for _, cfg := range gpu {
			modes.Insert(cfg.Memory)
		}
		if common == nil {
			common = modes
		} else {
			common = common.Intersection(modes)
		}
	}
	return common
}

// partitionGPUIndices preserves checkpointed names when a GPU is absent.
// Newly discovered addresses get the free indices in PCI order.
func partitionGPUIndices(sortedAddresses []string, savedAddresses map[int]string) map[string]int {
	indices := make(map[string]int, len(sortedAddresses))
	for idx, addr := range savedAddresses {
		indices[addr] = idx
	}
	next := 0
	for _, addr := range sortedAddresses {
		if _, found := indices[addr]; found {
			continue
		}
		for savedAddresses[next] != "" {
			next++
		}
		indices[addr] = next
		next++
	}
	return indices
}

// enumerateAMDGPUs builds devices from the DRM and KFD entries returned by GetAMDGPUs.
func enumerateAMDGPUs(
	allAMDGPUs map[string]map[string]interface{},
	enableSyntheticPartition bool,
	recovered *CheckpointV1,
	mods ...deviceattribute.MachineModifier,
) (AllocatableDevices, map[int]string, []int, error) {
	alldevices := make(AllocatableDevices)

	// Assign indices only to physical GPUs in auto-partition mode.
	keys := make([]string, 0, len(allAMDGPUs))
	xcpParents := sets.New[string]()
	for key, gpu := range allAMDGPUs {
		pciAddr, ok := gpu["pciAddr"].(string)
		if !ok || pciAddr == "" {
			klog.Warningf("Skipping GPU entry %q with missing or invalid pciAddr", key)
			continue
		}
		// Keep XCP children in allAMDGPUs for wholeGPUBaseline, but bind
		// and query only the physical PCI devices when auto-partitioning.
		if enableSyntheticPartition && pciAddr != key {
			xcpParents.Insert(pciAddr)
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var gpuIndices map[string]int
	var gpuPCIAddresses map[int]string
	var partitionableGPUs []int
	var configs map[int][]consts.PartitionConfig
	var memoryModes sets.Set[string]
	if enableSyntheticPartition {
		var savedAddresses map[int]string
		if recovered != nil {
			savedAddresses = recovered.GPUPCIAddresses
			// AMD SMI needs a physical GPU to initialize. An empty snapshot
			// during recovery is retried until expiry, then permits Unprepare.
			if len(keys) == 0 && (recovered.MemoryReload != nil || len(recovered.GPUComputeModes) > 0) {
				return alldevices, nil, nil, nil
			}
		}
		gpuIndices = partitionGPUIndices(keys, savedAddresses)
		gpuPCIAddresses = make(map[int]string, len(keys))
		for _, addr := range keys {
			gpuPCIAddresses[gpuIndices[addr]] = addr
		}
		var err error
		configs, err = initPartitionConfigs(gpuPCIAddresses)
		if err != nil {
			return nil, nil, nil, err
		}
		// Guests may report profiles without exposing the compute control.
		// Exclude them before intersecting node-wide memory modes. A failed
		// read of an existing control cannot establish whole-GPU mode.
		for _, addr := range keys {
			idx := gpuIndices[addr]
			gpu := allAMDGPUs[addr]
			profiles, found := configs[idx]
			switch {
			case !found:
				return nil, nil, nil, fmt.Errorf("missing AMD SMI profile result for GPU %d (%s)", idx, addr)
			case gpu["computeModeMissing"] == true:
				if xcpParents.Has(addr) {
					return nil, nil, nil, fmt.Errorf("GPU %d (%s) has XCP devices but no compute partition control", idx, addr)
				}
				configs[idx] = nil
			case gpu["computePartitionType"] == "":
				return nil, nil, nil, fmt.Errorf("GPU %d (%s): current_compute_partition unreadable", idx, addr)
			case profiles == nil:
				return nil, nil, nil, fmt.Errorf("no AMD SMI partition profiles for GPU %d (%s), cannot confirm whole-GPU mode", idx, addr)
			}
		}
		memoryModes = commonMemoryModes(configs)
		if memoryModes != nil && len(memoryModes) == 0 {
			return nil, nil, nil, fmt.Errorf("no common memory mode across partitionable GPUs")
		}
	}

	gpuSharing := featuregates.Enabled(featuregates.WholeGPUSharing)

	for _, key := range keys {
		gpuInfoMap := allAMDGPUs[key]
		// XCP platform entries use the parent GPU's PCI address for topology.
		pciAddr := gpuInfoMap["pciAddr"].(string)
		topo, err := getPcieInfo(pciAddr, mods...)
		if err != nil {
			klog.Warning(err.Error())
		}
		pcieRootAttr := topo.pcieRoot
		pciBusIDAttr := topo.pciBusID
		numaNodeAttr := topo.numaNode

		// Check compute partition type to determine device type
		computePartitionType := gpuInfoMap["computePartitionType"].(string)
		memoryPartitionType := gpuInfoMap["memoryPartitionType"].(string)

		// Extract common topology information
		simdUnits, computeUnits := extractTopologyInfo(gpuInfoMap)
		gfxTarget, _ := gpuInfoMap["gfxTarget"].(string)

		if enableSyntheticPartition {
			// The driver may start while the GPU is already partitioned, in which case
			// the parent entry holds a single partition's share. Rebuild the whole-GPU
			// baseline so the per-partition division below is not applied twice.
			var totalMemory uint64
			simdUnits, computeUnits, totalMemory = wholeGPUBaseline(allAMDGPUs, pciAddr)

			gpuIndex := gpuIndices[key]
			gpuConfigs := configs[gpuIndex]
			if gpuConfigs == nil {
				// GPU doesn't support partitioning - advertise as a normal full GPU
				amdGpuInfo := &AmdGpuInfo{
					PCIAddress:       pciAddr,
					cardIndex:        gpuInfoMap["card"].(int),
					renderIndex:      gpuInfoMap["renderD"].(int),
					KFDID:            gpuInfoMap["kfdID"].(string),
					DeviceID:         gpuInfoMap["deviceID"].(string),
					GfxTarget:        gfxTarget,
					DriverVersion:    gpuInfoMap["driverVersion"].(string),
					PartitionProfile: "",
					ProductName:      gpuInfoMap["productName"].(string),
					pcieRootAttr:     pcieRootAttr,
					pciBusIDAttr:     pciBusIDAttr,
					numaNodeAttr:     numaNodeAttr,
					SimdUnits:        simdUnits,
					ComputeUnits:     computeUnits,
					NumaNode:         gpuInfoMap["numaNode"].(int),
					MemoryBytes:      totalMemory,
					AllowSharing:     shareable(gpuSharing, pciAddr, totalMemory),
				}
				device := &AllocatableDevice{AmdGpu: amdGpuInfo}
				alldevices[device.CanonicalName()] = device
				klog.Infof("GPU %d (%s) does not support partitioning, advertising as normal GPU: %s",
					gpuIndex, pciAddr, device.CanonicalName())
				continue
			}

			partitionableGPUs = append(partitionableGPUs, gpuIndex)

			// Generate virtual partition devices for each valid compute+memory combination
			for _, cfg := range gpuConfigs {
				if !memoryModes.Has(cfg.Memory) {
					continue
				}
				apDevice := &SyntheticPartitionDevice{
					GPUIndex:         gpuIndex,
					ComputePartition: cfg.Compute,
					MemoryPartition:  cfg.Memory,
					PartitionCount:   cfg.PartitionCount,
					PCIAddress:       pciAddr,
					ProductName:      gpuInfoMap["productName"].(string),
					DeviceID:         gpuInfoMap["deviceID"].(string),
					GfxTarget:        gfxTarget,
					DriverVersion:    gpuInfoMap["driverVersion"].(string),
					MemoryBytes:      totalMemory / uint64(cfg.PartitionCount),
					ComputeUnits:     computeUnits / cfg.PartitionCount,
					SimdUnits:        simdUnits / cfg.PartitionCount,
					NumaNode:         gpuInfoMap["numaNode"].(int),
					pcieRootAttr:     pcieRootAttr,
					pciBusIDAttr:     pciBusIDAttr,
					numaNodeAttr:     numaNodeAttr,
				}

				device := &AllocatableDevice{SyntheticPartition: apDevice}
				alldevices[device.CanonicalName()] = device
				klog.Infof("Auto-partition device: %s (GPU %d, %s, %d partitions, %dMB each)",
					device.CanonicalName(), gpuIndex, fmt.Sprintf("%s-%s", cfg.Compute, cfg.Memory),
					cfg.PartitionCount, apDevice.MemoryBytes/(1024*1024))
			}
		} else {
			// Normal mode: discover devices as-is
			if computePartitionType == consts.ComputePartitionSPX || computePartitionType == "" {
				// This is a full AMD GPU (either explicitly "spx" or no partition support)
				partitionProfile := ""
				if computePartitionType != "" && memoryPartitionType != "" {
					partitionProfile = fmt.Sprintf("%s_%s", computePartitionType, memoryPartitionType)
				}
				totalMemory := getMemoryBytes(gpuInfoMap, "device", pciAddr)

				amdGpuInfo := &AmdGpuInfo{
					PCIAddress:       pciAddr,
					cardIndex:        gpuInfoMap["card"].(int),
					renderIndex:      gpuInfoMap["renderD"].(int),
					KFDID:            gpuInfoMap["kfdID"].(string),
					DeviceID:         gpuInfoMap["deviceID"].(string),
					GfxTarget:        gfxTarget,
					DriverVersion:    gpuInfoMap["driverVersion"].(string),
					PartitionProfile: partitionProfile,
					ProductName:      gpuInfoMap["productName"].(string),
					pcieRootAttr:     pcieRootAttr,
					pciBusIDAttr:     pciBusIDAttr,
					numaNodeAttr:     numaNodeAttr,
					SimdUnits:        simdUnits,
					ComputeUnits:     computeUnits,
					NumaNode:         gpuInfoMap["numaNode"].(int),
					MemoryBytes:      totalMemory,
					AllowSharing:     shareable(gpuSharing, pciAddr, totalMemory),
				}

				// Create allocatable device for the full GPU
				device := &AllocatableDevice{
					AmdGpu: amdGpuInfo,
				}
				alldevices[device.CanonicalName()] = device

				klog.Infof("Found full AMD GPU: %s, compute type: %s, memory type: %s",
					device.CanonicalName(), computePartitionType, memoryPartitionType)
			} else if computePartitionType != "" {
				// This is a partition - create both parent GPU info and partition info

				// Create parent GPU info
				parentGpuInfo := &AmdGpuInfo{
					PCIAddress:    pciAddr,
					KFDID:         gpuInfoMap["kfdID"].(string),
					DeviceID:      gpuInfoMap["deviceID"].(string),
					GfxTarget:     gfxTarget,
					DriverVersion: gpuInfoMap["driverVersion"].(string),
					ProductName:   gpuInfoMap["productName"].(string),
					pcieRootAttr:  pcieRootAttr,
					pciBusIDAttr:  pciBusIDAttr,
					numaNodeAttr:  numaNodeAttr,
				}

				// Create partition info
				partitionInfo := &AmdPartitionInfo{
					cardIndex:        gpuInfoMap["card"].(int),
					renderIndex:      gpuInfoMap["renderD"].(int),
					Parent:           parentGpuInfo,
					PartitionProfile: fmt.Sprintf("%s_%s", computePartitionType, memoryPartitionType),
					SimdUnits:        simdUnits,
					ComputeUnits:     computeUnits,
					NumaNode:         gpuInfoMap["numaNode"].(int),
					MemoryBytes:      getMemoryBytes(gpuInfoMap, "partition", pciAddr),
				}

				// Create allocatable device for the partition
				device := &AllocatableDevice{
					AmdPartition: partitionInfo,
				}
				alldevices[device.CanonicalName()] = device

				klog.Infof("Found AMD GPU partition: %s, compute type: %s, memory type: %s",
					device.CanonicalName(), computePartitionType, memoryPartitionType)
			} else {
				klog.Warningf("Unknown compute partition type '%s' for device %s, skipping", computePartitionType, pciAddr)
			}
		}
	}

	return alldevices, gpuPCIAddresses, partitionableGPUs, nil
}

// discoverStartupDevices retries only during a checkpointed reload. An empty
// inventory during module unload would otherwise look like a converged reload.
func discoverStartupDevices(autoPartition bool, recovered *Checkpoint, cm checkpointmanager.CheckpointManager) (AllocatableDevices, map[int]string, []int, error) {
	if !autoPartition || recovered == nil {
		return enumerateAllPossibleDevices(autoPartition, nil)
	}
	cp := recovered.V1
	reload := cp.MemoryReload
	if len(cp.GPUComputeModes) > 0 && len(cp.GPUPCIAddresses) == 0 {
		klog.Warning("Recovering partition reservations by index from a checkpoint without PCI addresses")
	}
	if reload == nil {
		return enumerateAllPossibleDevices(autoPartition, cp)
	}
	deadline := time.Unix(reload.TriggeredAtUnix, 0).Add(kmmReloadDeadline)
	for {
		devices, addresses, indices, err := enumerateAllPossibleDevices(autoPartition, cp)
		if time.Until(deadline) <= 0 {
			klog.Warningf("Reload to %s expired during startup; resuming normal discovery", reload.Mode)
			cp.MemoryReload = nil
			if saveErr := cm.CreateCheckpoint(DriverPluginCheckpointFile, recovered); saveErr != nil {
				return nil, nil, nil, fmt.Errorf("clear expired reload marker: %w", saveErr)
			}
			return devices, addresses, indices, err
		}
		if err == nil {
			err = cp.checkReloadInventory(addresses, indices)
		}
		if err == nil {
			return devices, addresses, indices, nil
		}
		klog.Warningf("Retrying GPU discovery during reload to %s: %v", reload.Mode, err)
		// Init caches PCI bindings even if a subsequent profile query fails.
		// Rebind to the reloaded driver on the next attempt.
		amdsmi.Shutdown()
		time.Sleep(min(time.Second, time.Until(deadline)))
	}
}

// The memory reload is node-wide. Wait for the checkpointed inventory, even
// when the missing GPU is unreserved. Older checkpoints only recorded indices.
func (cp *CheckpointV1) checkReloadInventory(addresses map[int]string, partitionable []int) error {
	if len(partitionable) == 0 {
		return errors.New("no partitionable GPUs visible during driver reload")
	}
	for idx, addr := range cp.GPUPCIAddresses {
		if addresses[idx] != addr {
			return fmt.Errorf("GPU %d (%s) unavailable during driver reload", idx, addr)
		}
	}
	for idx := range cp.GPUComputeModes {
		if !slices.Contains(partitionable, idx) {
			return fmt.Errorf("reserved GPU %d unavailable during driver reload", idx)
		}
	}
	return nil
}

// enumerateAllPossibleDevices discovers AMD GPUs and returns allocatable devices.
//
// When enableSyntheticPartition is false, it discovers physical GPUs and
// partitions as-is (normal mode). The extra return values (gpuPCIAddresses,
// partitionableGPUs) are nil/empty.
//
// When enableSyntheticPartition is true, it generates virtual synthetic-partition
// devices for each valid compute+memory partition combination on partitionable
// GPUs, while non-partitionable GPUs are advertised as normal full GPUs. It
// also returns a map from GPU index to PCI address (for amd-smi targeting) and
// the list of GPU indices that support partitioning (for building shared
// counter sets).
func enumerateAllPossibleDevices(enableSyntheticPartition bool, recovered *CheckpointV1) (AllocatableDevices, map[int]string, []int, error) {
	alldevices, gpuPCIAddresses, partitionableGPUs, err := enumerateAMDGPUs(getAMDGPUs(), enableSyntheticPartition, recovered)
	if err != nil {
		return nil, nil, nil, err
	}

	// Discover VFIO passthrough devices:
	// - PFs already bound to vfio-pci by the GPU Operator (pf-passthrough mode)
	// - GIM SR-IOV VFs (vf-passthrough mode)
	vfioIndex := 0

	if featuregates.Enabled(featuregates.VFIOPassthrough) {
		pfMap, err := amdgpu.GetPFMapping()
		if err != nil {
			klog.V(2).Infof("No VFIO PF devices found: %v", err)
		} else {
			pfKeys := make([]string, 0, len(pfMap))
			for k := range pfMap {
				pfKeys = append(pfKeys, k)
			}
			sort.Strings(pfKeys)
			for _, k := range pfKeys {
				// Sort PFs within an IOMMU group by PCI address for stability.
				pfs := pfMap[k]
				sort.Slice(pfs, func(i, j int) bool { return pfs[i].PCIAddress < pfs[j].PCIAddress })
				for _, pf := range pfs {
					topo, err := getPcieInfo(pf.PCIAddress)
					if err != nil {
						klog.Warning(err.Error())
					}
					device := &AmdGpuVFIOInfo{
						PCIAddress:         pf.PCIAddress,
						DeviceID:           pf.DeviceID,
						VendorID:           pf.VendorID,
						IOMMUGroup:         pf.IOMMUGroup,
						Index:              vfioIndex,
						ProductName:        pf.ProductName,
						NumaNode:           pf.NumaNode,
						IsVF:               false,
						pciBusIDAttr:       topo.pciBusID,
						pcieRootAttr:       topo.pcieRoot,
						numaNodeAttr:       topo.numaNode,
						preConfigureDriver: consts.VFIODriverName,
					}
					alldevices[device.CanonicalName()] = &AllocatableDevice{Vfio: device}
					klog.Infof("Found VFIO PF device (pre-bound): %s (PCI: %s, IOMMU: %s)", device.CanonicalName(), pf.PCIAddress, pf.IOMMUGroup)
					vfioIndex++
				}
			}
		}
	}

	if featuregates.Enabled(featuregates.VFIOPassthrough) {
		vfMap, err := amdgpu.GetVFMapping()
		if err != nil {
			klog.V(2).Infof("No VFIO VF devices found: %v", err)
		} else {
			vfKeys := make([]string, 0, len(vfMap))
			for k := range vfMap {
				vfKeys = append(vfKeys, k)
			}
			sort.Strings(vfKeys)
			for _, k := range vfKeys {
				vfs := vfMap[k]
				sort.Slice(vfs, func(i, j int) bool { return vfs[i].PCIAddress < vfs[j].PCIAddress })
				for _, vf := range vfs {
					topo, err := getPcieInfo(vf.PCIAddress)
					if err != nil {
						klog.Warning(err.Error())
					}
					currentDriver, _ := amdgpu.GetPCIDriver(vf.PCIAddress)
					device := &AmdGpuVFIOInfo{
						PCIAddress:         vf.PCIAddress,
						DeviceID:           vf.DeviceID,
						VendorID:           vf.VendorID,
						IOMMUGroup:         vf.IOMMUGroup,
						Index:              vfioIndex,
						ProductName:        vf.ProductName,
						NumaNode:           vf.NumaNode,
						IsVF:               true,
						pciBusIDAttr:       topo.pciBusID,
						pcieRootAttr:       topo.pcieRoot,
						numaNodeAttr:       topo.numaNode,
						preConfigureDriver: currentDriver,
					}
					alldevices[device.CanonicalName()] = &AllocatableDevice{Vfio: device}
					klog.Infof("Found VFIO VF device: %s (PCI: %s, PF: %s, IOMMU: %s)", device.CanonicalName(), vf.PCIAddress, vf.ParentPCIAddress, vf.IOMMUGroup)
					vfioIndex++
				}
			}
		}
	}

	if vfioIndex > 0 {
		klog.Infof("Discovered %d VFIO passthrough devices", vfioIndex)
	}

	if enableSyntheticPartition {
		klog.Infof("Auto-partition mode: discovered %d physical GPUs (%d partitionable), %d virtual partition devices",
			len(gpuPCIAddresses), len(partitionableGPUs), len(alldevices))
	} else {
		klog.Infof("Discovered %d AMD GPU devices", len(alldevices))
	}
	return alldevices, gpuPCIAddresses, partitionableGPUs, nil
}
