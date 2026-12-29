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
	"fmt"
	"strconv"
	"strings"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/utils/ptr"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
)

// AmdGpuInfo represents a full AMD GPU device
type AmdGpuInfo struct {
	UUID             string
	ProductName      string
	KFDID            string // KFD-derived PCI address for internal parent-child tracking
	DeviceID         string // sysfs PCI device ID (e.g., "0x740f")
	GfxTarget        string // LLVM target name from KFD (e.g., "gfx942")
	DriverVersion    string
	PCIAddress       string
	PartitionProfile string
	MemoryBytes      uint64
	ComputeUnits     int
	SimdUnits        int
	NumaNode         int
	cardIndex        int // unexported: for CanonicalName and CDI path derivation
	renderIndex      int // unexported: for CanonicalName and CDI path derivation
	pcieRootAttr     deviceattribute.DeviceAttribute
	pciBusIDAttr     deviceattribute.DeviceAttribute
	numaNodeAttr     deviceattribute.DeviceAttribute
	// AllowSharing publishes the GPU for several claims at once, counted by
	// memory (WholeGPUSharing gate). Set only for GPUs with enough known memory.
	AllowSharing bool
}

// AmdPartitionInfo represents a partition of an AMD GPU
type AmdPartitionInfo struct {
	Parent           *AmdGpuInfo
	UUID             string
	PartitionProfile string
	MemoryBytes      uint64
	ComputeUnits     int
	SimdUnits        int
	NumaNode         int
	cardIndex        int // unexported: for CanonicalName and CDI path derivation
	renderIndex      int // unexported: for CanonicalName and CDI path derivation
}

// CanonicalName returns the canonical name for this GPU
func (d *AmdGpuInfo) CanonicalName() string {
	return fmt.Sprintf("gpu-%v-%v", d.cardIndex, d.renderIndex)
}

// GetDevice returns the DRA Device representation for a full AMD GPU
func (d *AmdGpuInfo) GetDevice() resourceapi.Device {
	attributes := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		"type":        {StringValue: ptr.To(consts.AmdGpuDeviceType)},
		"productName": {StringValue: ptr.To(d.ProductName)},
		"numaNode":    {IntValue: ptr.To(int64(d.NumaNode))},
	}
	if d.DriverVersion != "" {
		attributes["driverVersion"] = resourceapi.DeviceAttribute{VersionValue: ptr.To(amdgpu.SemverDriverVersion(d.DriverVersion))}
		attributes["driverVersionFull"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.DriverVersion)}
	}
	if d.DeviceID != "" {
		attributes["deviceID"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.DeviceID)}
	}
	if d.GfxTarget != "" {
		attributes["gfxTarget"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.GfxTarget)}
	}
	if d.PartitionProfile != "" {
		attributes["partitionProfile"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.PartitionProfile)}
	}
	if d.pciBusIDAttr.Name != "" {
		attributes[d.pciBusIDAttr.Name] = d.pciBusIDAttr.Value
	}
	if d.pcieRootAttr.Name != "" {
		attributes[d.pcieRootAttr.Name] = d.pcieRootAttr.Value
	}
	if d.numaNodeAttr.Name != "" {
		attributes[d.numaNodeAttr.Name] = d.numaNodeAttr.Value
	}
	memory := resourceapi.DeviceCapacity{Value: *resource.NewQuantity(int64(d.MemoryBytes), resource.BinarySI)}
	computeUnits := resourceapi.DeviceCapacity{Value: *resource.NewQuantity(int64(d.ComputeUnits), resource.BinarySI)}
	simdUnits := resourceapi.DeviceCapacity{Value: *resource.NewQuantity(int64(d.SimdUnits), resource.BinarySI)}
	device := resourceapi.Device{Name: d.CanonicalName(), Attributes: attributes}
	if d.AllowSharing {
		// A claim that requests no memory consumes all of it, so it gets the GPU
		// to itself as without sharing. Compute is time-shared, not divided, so a
		// claim consumes no computeUnits or simdUnits unless it asks. Each field
		// gets its own Quantity: Quantity.String caches into its receiver.
		memory.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default: resource.NewQuantity(d.SharedMemoryBytes(), resource.BinarySI),
			ValidRange: &resourceapi.CapacityRequestPolicyRange{
				Min:  resource.NewQuantity(consts.SharedMemoryStep, resource.BinarySI),
				Step: resource.NewQuantity(consts.SharedMemoryStep, resource.BinarySI),
			},
		}
		computeUnits.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default:    resource.NewQuantity(0, resource.DecimalSI),
			ValidRange: &resourceapi.CapacityRequestPolicyRange{Min: resource.NewQuantity(0, resource.DecimalSI)},
		}
		simdUnits.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default:    resource.NewQuantity(0, resource.DecimalSI),
			ValidRange: &resourceapi.CapacityRequestPolicyRange{Min: resource.NewQuantity(0, resource.DecimalSI)},
		}
		device.AllowMultipleAllocations = ptr.To(true)
	}
	device.Capacity = map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
		"memory":       memory,
		"computeUnits": computeUnits,
		"simdUnits":    simdUnits,
	}
	return device
}

// SharedMemoryBytes returns the GPU memory a claim consumes when it does not
// request memory: all of it, rounded down to consts.SharedMemoryStep because the
// request policy's default must be a whole number of steps.
func (d *AmdGpuInfo) SharedMemoryBytes() int64 {
	return int64(d.MemoryBytes) / consts.SharedMemoryStep * consts.SharedMemoryStep
}

// AmdGpuVFIOInfo represents a GIM SR-IOV VF for VFIO passthrough
type AmdGpuVFIOInfo struct {
	PCIAddress         string
	DeviceID           string
	VendorID           string
	IOMMUGroup         string
	Index              int
	ProductName        string
	NumaNode           int
	IsVF               bool
	pciBusIDAttr       deviceattribute.DeviceAttribute
	pcieRootAttr       deviceattribute.DeviceAttribute
	numaNodeAttr       deviceattribute.DeviceAttribute
	preConfigureDriver string
	IommuFDCdev        string
	// convertedFrom is the original GPU when this entry is a regular GPU
	// converted to VFIO for a claim. The device keeps being advertised as that
	// GPU, since the conversion is an implementation detail of the claim the
	// scheduler already allocated it to.
	convertedFrom *AmdGpuInfo
}

// CanonicalName returns the canonical name for this VFIO device
func (d *AmdGpuVFIOInfo) CanonicalName() string {
	if d.convertedFrom != nil {
		return d.convertedFrom.CanonicalName()
	}
	return fmt.Sprintf("gpu-vfio-%d", d.Index)
}

// GetDevice returns the DRA Device representation for a VFIO passthrough GPU.
// A converted GPU is represented as its original GPU.
func (d *AmdGpuVFIOInfo) GetDevice() resourceapi.Device {
	if d.convertedFrom != nil {
		return d.convertedFrom.GetDevice()
	}
	attributes := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		"type":       {StringValue: ptr.To(consts.VfioDeviceType)},
		"numaNode":   {IntValue: ptr.To(int64(d.NumaNode))},
		"iommuGroup": {StringValue: ptr.To(d.IOMMUGroup)},
		"pciAddr":    {StringValue: ptr.To(d.PCIAddress)},
		"isVF":       {BoolValue: ptr.To(d.IsVF)},
	}
	if d.ProductName != "" {
		attributes["productName"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.ProductName)}
	}
	if d.DeviceID != "" {
		attributes["deviceID"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.DeviceID)}
	}
	if d.VendorID != "" {
		attributes["vendorID"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.VendorID)}
	}
	if d.pciBusIDAttr.Name != "" {
		attributes[d.pciBusIDAttr.Name] = d.pciBusIDAttr.Value
	}
	if d.pcieRootAttr.Name != "" {
		attributes[d.pcieRootAttr.Name] = d.pcieRootAttr.Value
	}
	if d.numaNodeAttr.Name != "" {
		attributes[d.numaNodeAttr.Name] = d.numaNodeAttr.Value
	}
	return resourceapi.Device{
		Name:       d.CanonicalName(),
		Attributes: attributes,
	}
}

// CanonicalName returns the canonical name for this partition
func (d *AmdPartitionInfo) CanonicalName() string {
	return fmt.Sprintf("gpu-%v-%v", d.cardIndex, d.renderIndex)
}

// GetDevice returns the DRA Device representation for an AMD GPU partition
func (d *AmdPartitionInfo) GetDevice() resourceapi.Device {
	attributes := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		"type":             {StringValue: ptr.To(consts.AmdPartitionDeviceType)},
		"productName":      {StringValue: ptr.To(d.Parent.ProductName)},
		"partitionProfile": {StringValue: ptr.To(d.PartitionProfile)},
		"numaNode":         {IntValue: ptr.To(int64(d.NumaNode))},
	}
	if d.Parent.DriverVersion != "" {
		attributes["driverVersion"] = resourceapi.DeviceAttribute{VersionValue: ptr.To(amdgpu.SemverDriverVersion(d.Parent.DriverVersion))}
		attributes["driverVersionFull"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.Parent.DriverVersion)}
	}
	if d.Parent.DeviceID != "" {
		attributes["deviceID"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.Parent.DeviceID)}
	}
	if d.Parent.GfxTarget != "" {
		attributes["gfxTarget"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.Parent.GfxTarget)}
	}
	if d.Parent.pciBusIDAttr.Name != "" {
		attributes[d.Parent.pciBusIDAttr.Name] = d.Parent.pciBusIDAttr.Value
	}
	if d.Parent.pcieRootAttr.Name != "" {
		attributes[d.Parent.pcieRootAttr.Name] = d.Parent.pcieRootAttr.Value
	}
	if d.Parent.numaNodeAttr.Name != "" {
		attributes[d.Parent.numaNodeAttr.Name] = d.Parent.numaNodeAttr.Value
	}
	return resourceapi.Device{
		Name:       d.CanonicalName(),
		Attributes: attributes,
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			"memory":       {Value: *resource.NewQuantity(int64(d.MemoryBytes), resource.BinarySI)},
			"computeUnits": {Value: *resource.NewQuantity(int64(d.ComputeUnits), resource.BinarySI)},
			"simdUnits":    {Value: *resource.NewQuantity(int64(d.SimdUnits), resource.BinarySI)},
		},
	}
}

// SyntheticPartitionDevice represents a virtual partition device for synthetic-partition mode.
// Each physical GPU generates one of these for each valid compute+memory combination.
type SyntheticPartitionDevice struct {
	GPUIndex         int
	ComputePartition string
	MemoryPartition  string
	PartitionCount   int
	PCIAddress       string
	ProductName      string
	DeviceID         string
	GfxTarget        string
	DriverVersion    string
	MemoryBytes      uint64 // per-partition memory (total / count)
	ComputeUnits     int    // per-partition CUs
	SimdUnits        int    // per-partition SIMDs
	NumaNode         int
	pcieRootAttr     deviceattribute.DeviceAttribute
	pciBusIDAttr     deviceattribute.DeviceAttribute
	numaNodeAttr     deviceattribute.DeviceAttribute
	// Taints holds any taints applied to this device (e.g. memory partition conflicts).
	// This field is set dynamically and may be updated during runtime.
	Taints []resourceapi.DeviceTaint
}

// CanonicalName returns the canonical name for this synthetic-partition device
func (d *SyntheticPartitionDevice) CanonicalName() string {
	return fmt.Sprintf("gpu-%d-%s-%s", d.GPUIndex, d.ComputePartition, d.MemoryPartition)
}

// GetDevice returns the DRA Device representation for a synthetic-partition device
func (d *SyntheticPartitionDevice) GetDevice() resourceapi.Device {
	// Use the same user-visible type attribute values as real GPU/partition devices:
	// SPX (full GPU, 1 partition) -> "amdgpu", DPX/CPX (partitioned) -> "amdgpu-partition"
	deviceType := consts.AmdPartitionDeviceType
	if d.ComputePartition == consts.ComputePartitionSPX {
		deviceType = consts.AmdGpuDeviceType
	}

	attributes := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		"type": {
			StringValue: ptr.To(deviceType),
		},
		"computePartition": {
			StringValue: ptr.To(d.ComputePartition),
		},
		"memoryPartition": {
			StringValue: ptr.To(d.MemoryPartition),
		},
		"gpuIndex": {
			IntValue: ptr.To(int64(d.GPUIndex)),
		},
		"productName": {
			StringValue: ptr.To(d.ProductName),
		},
		"pciAddr": {
			StringValue: ptr.To(d.PCIAddress),
		},
		"numaNode": {
			IntValue: ptr.To(int64(d.NumaNode)),
		},
	}
	if d.DriverVersion != "" {
		attributes["driverVersion"] = resourceapi.DeviceAttribute{VersionValue: ptr.To(amdgpu.SemverDriverVersion(d.DriverVersion))}
		attributes["driverVersionFull"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.DriverVersion)}
	}
	if d.DeviceID != "" {
		attributes["deviceID"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.DeviceID)}
	}
	if d.GfxTarget != "" {
		attributes["gfxTarget"] = resourceapi.DeviceAttribute{StringValue: ptr.To(d.GfxTarget)}
	}

	// Add PCI bus ID and PCIe root attributes if available
	if d.pciBusIDAttr.Name != "" {
		attributes[d.pciBusIDAttr.Name] = d.pciBusIDAttr.Value
	}
	if d.pcieRootAttr.Name != "" {
		attributes[d.pcieRootAttr.Name] = d.pcieRootAttr.Value
	}
	if d.numaNodeAttr.Name != "" {
		attributes[d.numaNodeAttr.Name] = d.numaNodeAttr.Value
	}

	// Build partitions capacity entry. For partition types with count > 1,
	// use RequestPolicy so each allocation consumes 1 partition by default.
	// For SPX (count=1), omit RequestPolicy since the device cannot be
	// shared and AllowMultipleAllocations would be false.
	partitionsCapacity := resourceapi.DeviceCapacity{
		Value: *resource.NewQuantity(int64(d.PartitionCount), resource.DecimalSI),
	}
	if d.PartitionCount > 1 {
		// ValidValues pins this to exactly one partition's worth: Default alone only
		// supplies a value when a request omits the capacity, it does not cap an
		// explicit request. Without it, a claim could request e.g. partitions: "2"
		// in a single result and get one PartitionShare/CDI device for hardware the
		// scheduler believes it allocated two of.
		oneQty := resource.NewQuantity(1, resource.DecimalSI)
		partitionsCapacity.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default:     oneQty,
			ValidValues: []resource.Quantity{*oneQty},
		}
	}

	// Build capacity entries for memory, computeUnits, simdUnits.
	// d.MemoryBytes/ComputeUnits/SimdUnits are per-partition values.
	// Value = total for device (per-partition * count), Default = per-partition.
	memoryCapacity := resourceapi.DeviceCapacity{
		Value: *resource.NewQuantity(int64(d.MemoryBytes)*int64(d.PartitionCount), resource.BinarySI),
	}
	computeUnitsCapacity := resourceapi.DeviceCapacity{
		Value: *resource.NewQuantity(int64(d.ComputeUnits)*int64(d.PartitionCount), resource.DecimalSI),
	}
	simdUnitsCapacity := resourceapi.DeviceCapacity{
		Value: *resource.NewQuantity(int64(d.SimdUnits)*int64(d.PartitionCount), resource.DecimalSI),
	}
	if d.PartitionCount > 1 {
		// Same reasoning as partitionsCapacity above: ValidValues caps each of these
		// at exactly the per-partition amount so an explicit request can't ask for
		// more than one partition's worth of memory/computeUnits/simdUnits either.
		memoryQty := resource.NewQuantity(int64(d.MemoryBytes), resource.BinarySI)
		memoryCapacity.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default:     memoryQty,
			ValidValues: []resource.Quantity{*memoryQty},
		}
		computeUnitsQty := resource.NewQuantity(int64(d.ComputeUnits), resource.DecimalSI)
		computeUnitsCapacity.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default:     computeUnitsQty,
			ValidValues: []resource.Quantity{*computeUnitsQty},
		}
		simdUnitsQty := resource.NewQuantity(int64(d.SimdUnits), resource.DecimalSI)
		simdUnitsCapacity.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default:     simdUnitsQty,
			ValidValues: []resource.Quantity{*simdUnitsQty},
		}
	}

	device := resourceapi.Device{
		Name:       d.CanonicalName(),
		Attributes: attributes,
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			"partitions":   partitionsCapacity,
			"memory":       memoryCapacity,
			"computeUnits": computeUnitsCapacity,
			"simdUnits":    simdUnitsCapacity,
		},
		ConsumesCounters: []resourceapi.DeviceCounterConsumption{
			{
				CounterSet: mutexCounterSetName(d.GPUIndex),
				Counters:   mutexCounters(),
			},
		},
	}

	// AllowMultipleAllocations is true for partition types with count > 1
	if d.PartitionCount > 1 {
		device.AllowMultipleAllocations = ptr.To(true)
	}

	// Apply taints if any (e.g., memory partition conflicts)
	if len(d.Taints) > 0 {
		device.Taints = d.Taints
	}

	return device
}

// mutexCounterSetName returns the shared counter set name for a GPU's partition
// mutex. The name a device consumes (ConsumesCounters) and the name the counter
// set is published under must be identical, or the scheduler silently stops
// enforcing one-partition-mode-per-GPU, so both sides call this.
func mutexCounterSetName(gpuIndex int) string {
	return fmt.Sprintf("gpu-%d-mutex", gpuIndex)
}

// mutexCounters returns the counter map for a GPU's partition-mode mutex. The
// capacity of 1 is what makes the modes mutually exclusive: the scheduler can
// satisfy only one partition device per GPU at a time.
func mutexCounters() map[string]resourceapi.Counter {
	return map[string]resourceapi.Counter{
		"partition-mode": {
			Value: *resource.NewQuantity(1, resource.DecimalSI),
		},
	}
}

// buildMutexCounterSet returns the CounterSet for a GPU's partition-mode mutex.
func buildMutexCounterSet(gpuIndex int) resourceapi.CounterSet {
	return resourceapi.CounterSet{
		Name:     mutexCounterSetName(gpuIndex),
		Counters: mutexCounters(),
	}
}

// IsCompatibleMemoryMode reports whether requestedMode can be satisfied while
// activeMode is in effect. Memory mode is node-wide, so once a mode is locked
// only that same mode is allowed; an empty activeMode means the node is unlocked.
func IsCompatibleMemoryMode(activeMode, requestedMode string) bool {
	return activeMode == "" || activeMode == requestedMode
}

// parseSyntheticPartitionDeviceName parses a device name like "gpu-0-cpx-nps4"
// and returns the gpuIndex, compute partition mode, and memory partition mode.
func parseSyntheticPartitionDeviceName(name string) (gpuIndex int, compute, memory string, err error) {
	// A saved name can outlive a discovery pass. Validate the syntax here.
	// The allocatable map determines which pairs are available on this GPU.
	parts := strings.Split(name, "-")
	if len(parts) != 4 || parts[0] != "gpu" {
		return 0, "", "", fmt.Errorf("invalid synthetic-partition device name %q", name)
	}
	idx, err := strconv.Atoi(parts[1])
	if err != nil || idx < 0 || strconv.Itoa(idx) != parts[1] {
		return 0, "", "", fmt.Errorf("invalid GPU index in %q", name)
	}
	switch parts[2] {
	case consts.ComputePartitionSPX, consts.ComputePartitionDPX, consts.ComputePartitionTPX, consts.ComputePartitionQPX, consts.ComputePartitionCPX:
	default:
		return 0, "", "", fmt.Errorf("unknown compute mode in %q", name)
	}
	switch parts[3] {
	case consts.MemoryPartitionNPS1, consts.MemoryPartitionNPS2, consts.MemoryPartitionNPS4, consts.MemoryPartitionNPS8:
	default:
		return 0, "", "", fmt.Errorf("unknown memory mode in %q", name)
	}
	return idx, parts[2], parts[3], nil
}
