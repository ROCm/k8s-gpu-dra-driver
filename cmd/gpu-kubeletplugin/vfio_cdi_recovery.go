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
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	resourceapi "k8s.io/api/resource/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
)

// restorePreparedVFIOCDI runs under the state lock. The checkpoint is ownership
// and backend history; its device node paths and numbers may be from another boot.
func (s *DeviceState) restorePreparedVFIOCDI(claim *resourceapi.ResourceClaim, checkpoint *CheckpointV1) error {
	uid := string(claim.UID)
	prepared := checkpoint.PreparedClaims[uid]
	refreshed := slices.Clone(prepared)
	vfio := make(map[string]*PreparedDevice)
	for i, device := range prepared {
		if device == nil {
			return fmt.Errorf("nil prepared device")
		}
		name := device.DeviceName
		live := s.allocatable[name]
		direct := s.directBinding(uid, name)
		var native *NativeVfioBinding
		if owner := s.nativeVfioBindings[uid]; owner != nil {
			native = owner.Devices[name]
		}
		conversion := checkpoint.VfioConversions[uid][name]
		legacy, iommuFD := savedVFIOBackends(device.ContainerEdits)
		if direct == nil && native == nil && conversion == nil && !strings.HasPrefix(name, "gpu-vfio-") &&
			!legacy && !iommuFD {
			continue
		}
		if legacy == iommuFD {
			return fmt.Errorf("cannot determine saved VFIO backend for %s", name)
		}
		if !matchesPreparedVFIOAllocation(claim, device) {
			return fmt.Errorf("prepared VFIO device %s does not match its allocation", name)
		}
		if s.vfioManager == nil || live == nil || live.Vfio == nil {
			return fmt.Errorf("prepared VFIO device %s is unavailable", name)
		}
		info := *live.Vfio
		if err := validatePreparedVFIOIdentity(name, &info, direct, native, conversion); err != nil {
			return err
		}
		edits, err := liveVFIOCDIEdits(&info, iommuFD)
		if err != nil {
			return fmt.Errorf("rebuild VFIO edits for %s: %w", name, err)
		}
		fresh := &PreparedDevice{ContainerEdits: edits, PartitionSlot: device.PartitionSlot}
		fresh.DeviceName = name
		refreshed[i] = fresh
		vfio[cdiDeviceName(uid, device)] = fresh
	}

	if len(vfio) == 0 {
		return nil
	}
	if len(vfio) != len(prepared) {
		return s.cdi.validateMixedClaimSpec(uid, prepared, vfio)
	}
	return s.cdi.CreateClaimSpecFile(uid, refreshed)
}

func savedVFIOBackends(edits *cdiapi.ContainerEdits) (legacy, iommuFD bool) {
	if edits != nil && edits.ContainerEdits != nil {
		for _, node := range edits.DeviceNodes {
			if node == nil {
				continue
			}
			path := node.HostPath
			switch filepath.Dir(path) {
			case amdgpu.VFIODevicesRoot:
				_, err := strconv.ParseUint(filepath.Base(path), 10, 64)
				legacy = legacy || err == nil
			case amdgpu.VFIODevicesPath:
				iommuFD = true
			}
			iommuFD = iommuFD || path == amdgpu.IommuDevicePath
		}
	}
	return
}

func matchesPreparedVFIOAllocation(claim *resourceapi.ResourceClaim, device *PreparedDevice) bool {
	if claim.Status.Allocation == nil || len(device.RequestNames) != 1 {
		return false
	}
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver == consts.DriverName && result.Pool == device.PoolName && result.Device == device.DeviceName &&
			result.Request == device.RequestNames[0] && (device.ShareKey == "" || device.ShareKey == allocationResultKey(string(claim.UID), &result)) {
			return true
		}
	}
	return false
}

func liveVFIOCDIEdits(info *AmdGpuVFIOInfo, iommuFD bool) (*cdiapi.ContainerEdits, error) {
	pci := info.PCIAddress
	if !pciBDFPattern.MatchString(pci) {
		return nil, fmt.Errorf("invalid VFIO PCI address %q", pci)
	}
	driver, err := amdgpu.GetPCIDriver(pci)
	if err != nil || driver != consts.VFIODriverName {
		return nil, fmt.Errorf("%s is not bound to vfio-pci (driver %q, error %v)", pci, driver, err)
	}
	for _, identity := range []struct{ field, expected string }{{"vendor", consts.AMDVendorID}, {"device", info.DeviceID}} {
		value, err := os.ReadFile(filepath.Join(amdgpu.PCIDevicePath, pci, identity.field))
		if err != nil {
			return nil, err
		}
		if identity.expected == "" || strings.TrimSpace(string(value)) != identity.expected {
			return nil, fmt.Errorf("%s PCI %s changed", pci, identity.field)
		}
	}
	isVF, numVFs, err := getVFIOFunctionInfo(pci)
	if err != nil {
		return nil, err
	}
	if isVF != info.IsVF || numVFs != 0 {
		return nil, fmt.Errorf("%s PCI function role changed or PF has active VFs", pci)
	}
	if iommuFD {
		info.IommuFDCdev, err = amdgpu.GetIommuFDCdev(pci)
		if err != nil {
			return nil, err
		}
	} else {
		info.IOMMUGroup, err = isolatedVFIOGroup(pci)
		if err != nil {
			return nil, err
		}
	}
	edits, err := GetVfioDeviceCDIEdits(info, iommuFD)
	if err != nil {
		return nil, err
	}
	common, err := GetVfioCommonCDIEdits(iommuFD)
	if err != nil {
		return nil, err
	}
	edits.DeviceNodes = append(edits.DeviceNodes, common.DeviceNodes...)
	for _, node := range edits.DeviceNodes {
		if node.Type != "c" {
			return nil, fmt.Errorf("VFIO path %s is not a character device", node.HostPath)
		}
	}
	return edits, nil
}

// A mixed spec can be reused, but cannot be reconstructed from historical DRM paths.
func (cdi *CDIHandler) validateMixedClaimSpec(uid string, prepared PreparedDevices, vfio map[string]*PreparedDevice) error {
	filename := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, uid) + ".yaml"
	dir := cdi.cache.GetSpecDirectories()[0]
	spec, err := cdiapi.ReadSpec(filepath.Join(dir, filename), 0)
	if err != nil {
		return fmt.Errorf("cannot recover mixed compute/VFIO claim CDI spec: %w", err)
	}
	if spec.Kind != cdiKind || len(spec.Devices) != len(prepared) {
		return fmt.Errorf("mixed compute/VFIO claim has an incomplete CDI spec")
	}
	for _, device := range prepared {
		name := cdiDeviceName(uid, device)
		entry := spec.GetDevice(name)
		if entry == nil {
			return fmt.Errorf("mixed compute/VFIO claim CDI spec is missing %s", name)
		}
		if fresh := vfio[name]; fresh != nil && !reflect.DeepEqual(entry.ContainerEdits, *fresh.ContainerEdits.ContainerEdits) {
			return fmt.Errorf("mixed compute/VFIO claim CDI edits changed for %s; reconstruction is unsupported", name)
		}
	}
	return nil
}

func isolatedVFIOGroup(pci string) (string, error) {
	group, err := amdgpu.GetIOMMUGroup(pci)
	if err != nil {
		return "", err
	}
	if _, err := strconv.ParseUint(group, 10, 64); err != nil {
		return "", fmt.Errorf("invalid IOMMU group %q for %s", group, pci)
	}
	members, err := os.ReadDir(filepath.Join(amdgpu.KernelIOMMUGroupPath, group, "devices"))
	if err != nil {
		return "", err
	}
	if len(members) != 1 || members[0].Name() != pci {
		return "", fmt.Errorf("%s is not the sole member of IOMMU group %s", pci, group)
	}
	return group, nil
}

func validatePreparedVFIOIdentity(name string, info *AmdGpuVFIOInfo, direct *DirectVfioBinding, native *NativeVfioBinding, conversion *VfioConversionRecord) error {
	switch {
	case native != nil:
		if info.PCIAddress != native.PCIAddress || !info.IsVF {
			return fmt.Errorf("native VF identity changed for %s", name)
		}
	case direct != nil:
		if info.PCIAddress != direct.PCIAddress || info.IsVF {
			return fmt.Errorf("direct PF identity changed for %s", name)
		}
	case conversion != nil:
		if info.PCIAddress != conversion.PCIAddress || info.IsVF != conversion.IsVF || info.DeviceID != conversion.DeviceID {
			return fmt.Errorf("VFIO conversion identity changed for %s", name)
		}
	default:
		if name != directVFIOName(info.PCIAddress) {
			return fmt.Errorf("invalid pre-bound VFIO identity for %s", name)
		}
	}
	return nil
}
