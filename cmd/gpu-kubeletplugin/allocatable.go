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
	"strings"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"

	resourceapi "k8s.io/api/resource/v1"
)

// AllocatableDevices represents a collection of allocatable devices mapped by their canonical names
type AllocatableDevices map[string]*AllocatableDevice

// AllocatableDevice wraps either a full AMD GPU, a partition, a VFIO device, or
// a synthetic-partition virtual device.
type AllocatableDevice struct {
	AmdGpu             *AmdGpuInfo
	AmdPartition       *AmdPartitionInfo
	Vfio               *AmdGpuVFIOInfo
	SyntheticPartition *SyntheticPartitionDevice
}

// Type returns the device type (amdgpu, amdgpu-partition, vfio, or
// amdgpu-synthetic-partition).
func (d *AllocatableDevice) Type() string {
	if d.AmdGpu != nil {
		return consts.AmdGpuDeviceType
	}
	if d.AmdPartition != nil {
		return consts.AmdPartitionDeviceType
	}
	if d.Vfio != nil {
		return consts.VfioDeviceType
	}
	if d.SyntheticPartition != nil {
		return consts.SyntheticPartitionDeviceType
	}
	return consts.UnknownDeviceType
}

// CanonicalName returns the canonical device name
func (d *AllocatableDevice) CanonicalName() string {
	switch d.Type() {
	case consts.AmdGpuDeviceType:
		return d.AmdGpu.CanonicalName()
	case consts.AmdPartitionDeviceType:
		return d.AmdPartition.CanonicalName()
	case consts.VfioDeviceType:
		return d.Vfio.CanonicalName()
	case consts.SyntheticPartitionDeviceType:
		return d.SyntheticPartition.CanonicalName()
	}
	panic(fmt.Sprintf("unexpected device type: %s", d.Type()))
}

// GetPCIAddress returns the PCI address for the device
func (d *AllocatableDevice) GetPCIAddress() string {
	switch d.Type() {
	case consts.AmdGpuDeviceType:
		return d.AmdGpu.PCIAddress
	case consts.AmdPartitionDeviceType:
		return d.AmdPartition.Parent.PCIAddress
	case consts.VfioDeviceType:
		return d.Vfio.PCIAddress
	case consts.SyntheticPartitionDeviceType:
		return d.SyntheticPartition.PCIAddress
	}
	return ""
}

// Identity names the hardware behind the device name, which follows enumeration
// order and can change across a reboot: the PCI address and, for a GPU or
// partition with a partition profile, that profile. A GPU converted to VFIO
// keeps the identity of the GPU it was.
func (d *AllocatableDevice) Identity() string {
	profile := ""
	switch d.Type() {
	case consts.AmdGpuDeviceType:
		profile = d.AmdGpu.PartitionProfile
	case consts.AmdPartitionDeviceType:
		profile = d.AmdPartition.PartitionProfile
	case consts.VfioDeviceType:
		if d.Vfio.convertedFrom != nil {
			profile = d.Vfio.convertedFrom.PartitionProfile
		}
	}
	return strings.TrimSpace(d.GetPCIAddress() + " " + profile)
}

// GetDevice returns the DRA Device representation for Kubernetes
func (d *AllocatableDevice) GetDevice() resourceapi.Device {
	switch d.Type() {
	case consts.AmdGpuDeviceType:
		return d.AmdGpu.GetDevice()
	case consts.AmdPartitionDeviceType:
		return d.AmdPartition.GetDevice()
	case consts.VfioDeviceType:
		return d.Vfio.GetDevice()
	case consts.SyntheticPartitionDeviceType:
		return d.SyntheticPartition.GetDevice()
	}
	panic(fmt.Sprintf("unexpected device type: %s", d.Type()))
}
