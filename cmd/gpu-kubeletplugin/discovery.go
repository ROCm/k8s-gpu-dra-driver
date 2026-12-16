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
	"cmp"
	"errors"
	"fmt"
	"sort"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	klog "k8s.io/klog/v2"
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

type topologyAttrs struct {
	pcieRoot deviceattribute.DeviceAttribute
	pciBusID deviceattribute.DeviceAttribute
	numaNode deviceattribute.DeviceAttribute
	pciAddr  string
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
	topo := topologyAttrs{pciAddr: pciAddr}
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

// addAllocatableDevice inserts a device under its canonical name, returning an
// error on a name collision instead of silently overwriting a device already
// discovered under the same name.
func addAllocatableDevice(devices AllocatableDevices, device *AllocatableDevice) error {
	name := device.CanonicalName()
	if existing, exists := devices[name]; exists {
		return fmt.Errorf("duplicate device identity %q: already discovered as %s at %s, now %s at %s",
			name, existing.Type(), existing.GetPCIAddress(), device.Type(), device.GetPCIAddress())
	}
	devices[name] = device
	return nil
}

// classifyComputePartition reports whether t names a partition rather than a whole GPU.
// An empty type means no partitioning support and spx is the single-partition mode, so
// both are whole GPUs. A mode this driver does not know is an error: publishing it would
// turn hardware state the driver cannot interpret into a schedulable device.
func classifyComputePartition(t string) (bool, error) {
	switch t {
	case "", consts.ComputePartitionSPX:
		return false, nil
	case consts.ComputePartitionDPX, consts.ComputePartitionTPX,
		consts.ComputePartitionQPX, consts.ComputePartitionCPX:
		return true, nil
	default:
		return false, fmt.Errorf("unsupported compute partition mode %q", t)
	}
}

// classifyMemoryPartition rejects a memory mode the driver cannot interpret. The kernel
// reports UNKNOWN when it cannot read the mode, and pairing that with a known compute
// mode would publish a profile like "dpx_unknown" for the scheduler to match on.
func classifyMemoryPartition(t string) error {
	switch t {
	case consts.MemoryPartitionNPS1, consts.MemoryPartitionNPS2, consts.MemoryPartitionNPS3,
		consts.MemoryPartitionNPS4, consts.MemoryPartitionNPS6, consts.MemoryPartitionNPS8:
		return nil
	default:
		return fmt.Errorf("unsupported memory partition mode %q", t)
	}
}

// getAMDGPUs is the source of the discovered GPU map; tests replace it.
var getAMDGPUs = amdgpu.GetSettledAMDGPUs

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
func enumerateAllPossibleDevices(enableSyntheticPartition bool) (AllocatableDevices, map[int]string, []int, error) {
	alldevices := make(AllocatableDevices)
	allAMDGPUs := getAMDGPUs()

	// Sort PCI addresses for deterministic GPU index assignment
	// (needed for synthetic-partition mode, but harmless in normal mode)
	pciAddrs := make([]string, 0, len(allAMDGPUs))
	for pciAddr := range allAMDGPUs {
		pciAddrs = append(pciAddrs, pciAddr)
	}
	sort.Strings(pciAddrs)

	var gpuPCIAddresses map[int]string
	var partitionableGPUs []int
	gpuIndex := 0

	if enableSyntheticPartition {
		gpuPCIAddresses = make(map[int]string)
	}

	for _, pciAddr := range pciAddrs {
		gpuInfoMap := allAMDGPUs[pciAddr]

		// In synthetic-partition mode the driver owns partitioning and advertises
		// from the physical-GPU baseline. When a GPU is already partitioned (CPX/DPX),
		// amdgpu exposes each compute sub-partition as its own KFD entry (keyed by an
		// amdgpu_xcp_* platform path whose pciAddr points at the parent). Counting
		// those as separate GPUs multiplies the advertised device count and overruns
		// the ResourceSlice limits (max 64 devices / 8 shared counters). Skip such
		// sub-partition entries: a physical GPU's map key equals its own pciAddr,
		// whereas a sub-partition's key (amdgpu_xcp_N) does not.
		if enableSyntheticPartition {
			if entryPciAddr, ok := gpuInfoMap["pciAddr"].(string); ok && entryPciAddr != pciAddr {
				klog.Infof("Skipping sub-partition entry %q (parent GPU %s) for synthetic-partition discovery", pciAddr, entryPciAddr)
				continue
			}
		}

		// A partition is keyed by its amdgpu_xcp platform node; its PCI identity is the parent's.
		bdf, _ := gpuInfoMap["pciAddr"].(string)
		topo, err := getPcieInfo(cmp.Or(bdf, pciAddr))
		if err != nil {
			klog.Warning(err.Error())
		}
		pcieRootAttr := topo.pcieRoot
		pciBusIDAttr := topo.pciBusID
		numaNodeAttr := topo.numaNode
		pciAddrFromMap := topo.pciAddr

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

			// Record PCI address for this GPU index (needed for amd-smi targeting)
			gpuPCIAddresses[gpuIndex] = pciAddr

			supportsPartitioning := computePartitionType != ""

			if !supportsPartitioning {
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
				}
				device := &AllocatableDevice{AmdGpu: amdGpuInfo}
				alldevices[device.CanonicalName()] = device
				klog.Infof("GPU %d (%s) does not support partitioning, advertising as normal GPU: %s",
					gpuIndex, pciAddr, device.CanonicalName())
				gpuIndex++
				continue
			}

			partitionableGPUs = append(partitionableGPUs, gpuIndex)

			// Generate virtual partition devices for each valid compute+memory combination
			for _, cfg := range consts.ValidPartitionConfigs {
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

			gpuIndex++
		} else {
			// Normal mode: discover devices as-is
			// The kernel reports UNKNOWN when it cannot read the mode, so the GPU may be whole
			// or partitioned. Skip it rather than guess, or fail every GPU on the node.
			isPartition, err := classifyComputePartition(computePartitionType)
			if err != nil {
				klog.Warningf("Skipping device %s: %v", pciAddr, err)
				continue
			}

			if !isPartition {
				// This is a full AMD GPU (either explicitly "spx" or no partition support).
				// The memory mode only feeds the profile, and an SR-IOV VF can report UNKNOWN
				// for good, so the GPU is still published, without a profile.
				partitionProfile := ""
				if computePartitionType != "" && memoryPartitionType != "" {
					if err := classifyMemoryPartition(memoryPartitionType); err != nil {
						klog.Warningf("Publishing device %s without a partition profile: %v", pciAddr, err)
					} else {
						partitionProfile = fmt.Sprintf("%s_%s", computePartitionType, memoryPartitionType)
					}
				}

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
					MemoryBytes:      getMemoryBytes(gpuInfoMap, "device", pciAddr),
				}

				// Create allocatable device for the full GPU
				device := &AllocatableDevice{
					AmdGpu: amdGpuInfo,
				}
				if err := addAllocatableDevice(alldevices, device); err != nil {
					return nil, nil, nil, err
				}

				klog.Infof("Found full AMD GPU: %s, compute type: %s, memory type: %s",
					device.CanonicalName(), computePartitionType, memoryPartitionType)
			} else {
				// This is a partition - create both parent GPU info and partition info.
				// Its profile needs a memory mode the driver can interpret.
				if err := classifyMemoryPartition(memoryPartitionType); err != nil {
					klog.Warningf("Skipping partition %s: %v", pciAddr, err)
					continue
				}

				// Create parent GPU info
				parentGpuInfo := &AmdGpuInfo{
					PCIAddress:    pciAddrFromMap,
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
				if err := addAllocatableDevice(alldevices, device); err != nil {
					return nil, nil, nil, err
				}

				klog.Infof("Found AMD GPU partition: %s, compute type: %s, memory type: %s",
					device.CanonicalName(), computePartitionType, memoryPartitionType)
			}
		}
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
