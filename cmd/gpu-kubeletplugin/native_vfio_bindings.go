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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	resourceapi "k8s.io/api/resource/v1"
	klog "k8s.io/klog/v2"
)

// Native records always mean originally unbound; pre-bound VFs need no record.
// Like other binding state, all accesses are under the DeviceState lock.
func nativeVfioIdentity(pciAddr string) (*NativeVfioBinding, error) {
	if !pciBDFPattern.MatchString(pciAddr) {
		return nil, fmt.Errorf("invalid native VF PCI address %q", pciAddr)
	}
	pf, err := amdgpu.GetPFAddress(pciAddr)
	if err != nil || !pciBDFPattern.MatchString(pf) {
		return nil, fmt.Errorf("cannot identify parent PF of native VF %s: %v", pciAddr, err)
	}
	pfDriver, err := amdgpu.GetPCIDriver(pf)
	if err != nil || pfDriver != consts.GIMDriverName {
		return nil, fmt.Errorf("native VF %s parent %s is not GIM-managed", pciAddr, pf)
	}
	links, err := filepath.Glob(filepath.Join(amdgpu.PCIDevicePath, pf, "virtfn*"))
	if err != nil {
		return nil, err
	}
	index := -1
	for _, link := range links {
		target, err := os.Readlink(link)
		if err != nil || filepath.Base(target) != pciAddr {
			continue
		}
		index, err = strconv.Atoi(strings.TrimPrefix(filepath.Base(link), "virtfn"))
		if err == nil && index >= 0 {
			break
		}
		index = -1
	}
	count, err := amdgpu.ReadSRIOVNumVFs(pf)
	if err != nil || index < 0 || index >= count {
		return nil, fmt.Errorf("native VF %s has no valid virtfn index on %s", pciAddr, pf)
	}
	vendor, err := os.ReadFile(filepath.Join(amdgpu.PCIDevicePath, pciAddr, "vendor"))
	if err != nil {
		return nil, err
	}
	device, err := os.ReadFile(filepath.Join(amdgpu.PCIDevicePath, pciAddr, "device"))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(vendor)) != consts.AMDVendorID || strings.TrimSpace(string(device)) == "" {
		return nil, fmt.Errorf("native VF %s has invalid vendor/device identity", pciAddr)
	}
	return &NativeVfioBinding{PCIAddress: pciAddr, PFAddress: pf, VFIndex: index,
		VendorID: strings.TrimSpace(string(vendor)), DeviceID: strings.TrimSpace(string(device))}, nil
}

func (s *DeviceState) recordNativeVfioBinding(claimUID, name string, info *AmdGpuVFIOInfo) error {
	if info == nil || !info.IsVF || info.preConfigureDriver != "" {
		return nil
	}
	current, err := amdgpu.GetPCIDriver(info.PCIAddress)
	if err != nil || current != "" {
		return fmt.Errorf("native VF %s is no longer unbound (driver %q): %v", info.PCIAddress, current, err)
	}
	binding, err := nativeVfioIdentity(info.PCIAddress)
	if err != nil {
		return err
	}
	if s.nativeVfioBindings == nil {
		s.nativeVfioBindings = make(map[string]*NativeVfioClaim)
	}
	if s.nativeVfioBindings[claimUID] == nil {
		s.nativeVfioBindings[claimUID] = &NativeVfioClaim{Devices: make(map[string]*NativeVfioBinding)}
	}
	s.nativeVfioBindings[claimUID].Devices[name] = binding
	return nil
}

func (s *DeviceState) validateNativeVfioOwnership(claim *resourceapi.ResourceClaim) error {
	if claim.Status.Allocation == nil {
		return nil
	}
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		for uid, owner := range s.nativeVfioBindings {
			if uid == string(claim.UID) {
				continue
			}
			for name, binding := range owner.Devices {
				dev := s.allocatable[result.Device]
				if result.Device == name || dev != nil && dev.GetPCIAddress() == binding.PCIAddress {
					return fmt.Errorf("native VF %s is still held by claim %s", binding.PCIAddress, uid)
				}
			}
		}
	}
	return nil
}

func validateNativeVfioBinding(name string, binding *NativeVfioBinding) error {
	if binding == nil || name != directVFIOName(binding.PCIAddress) {
		return fmt.Errorf("invalid native VF binding %q", name)
	}
	live, err := nativeVfioIdentity(binding.PCIAddress)
	if err != nil {
		return err
	}
	if *live != *binding {
		return fmt.Errorf("native VF %s identity changed", binding.PCIAddress)
	}
	return nil
}

func (s *DeviceState) validatePreparedNativeVfio(claimUID string) error {
	claim := s.nativeVfioBindings[claimUID]
	if claim == nil {
		return nil
	}
	if claim.Releasing || s.vfioManager == nil {
		return fmt.Errorf("native VF claim %s is releasing or VFIO is unavailable", claimUID)
	}
	for name, binding := range claim.Devices {
		if err := validateNativeVfioBinding(name, binding); err != nil {
			return err
		}
		current, err := amdgpu.GetPCIDriver(binding.PCIAddress)
		dev := s.allocatable[name]
		if err != nil || current != consts.VFIODriverName || dev == nil || dev.Vfio == nil {
			return fmt.Errorf("prepared native VF %s is not available on vfio-pci", binding.PCIAddress)
		}
	}
	return nil
}

func (s *DeviceState) releaseNativeVfio(claimUID string) error {
	claim := s.nativeVfioBindings[claimUID]
	if claim == nil {
		return nil
	}
	var errs []error
	for name, binding := range claim.Devices {
		err := validateNativeVfioBinding(name, binding)
		if err == nil {
			current, readErr := amdgpu.GetPCIDriver(binding.PCIAddress)
			if readErr != nil {
				err = readErr
			} else if current != "" && current != consts.VFIODriverName {
				err = fmt.Errorf("native VF %s is bound to unexpected driver %q", binding.PCIAddress, current)
			} else {
				err = s.returnToOriginalDriver(&AmdGpuVFIOInfo{PCIAddress: binding.PCIAddress, IsVF: true})
			}
		}
		if err == nil {
			// Retry override cleanup even if a crash already left the VF unbound.
			err = clearDriverOverride(binding.PCIAddress)
		}
		if err == nil {
			if dev := s.allocatable[name]; dev != nil && dev.Vfio != nil {
				dev.Vfio.preConfigureDriver, dev.Vfio.IommuFDCdev = "", ""
			} else {
				var discovered AllocatableDevices
				discovered, _, _, err = enumerateAllPossibleDevices(s.syntheticPartition, s.reservedVfioBDFs()...)
				if err == nil {
					dev := discovered[name]
					if dev == nil || dev.Vfio == nil || !dev.Vfio.IsVF {
						err = fmt.Errorf("released native VF %s is not discoverable", binding.PCIAddress)
					} else {
						dev.Vfio.preConfigureDriver = ""
						s.allocatable[name] = dev
						if s.driver != nil {
							err = s.driver.republishResourcesLocked(context.TODO())
						}
					}
				}
			}
		}
		if err != nil {
			errs = append(errs, err, s.withholdDirectBDF(binding.PCIAddress))
		}
	}
	return errors.Join(errs...)
}

func (s *DeviceState) recoverNativeVfioBindings(checkpoint *Checkpoint) error {
	owners := make(map[string]string)
	var pending []string
	for uid, claim := range s.nativeVfioBindings {
		if claim == nil || len(claim.Devices) == 0 {
			return fmt.Errorf("empty native VF binding for claim %s", uid)
		}
		for name, binding := range claim.Devices {
			if binding == nil || !pciBDFPattern.MatchString(binding.PCIAddress) ||
				!pciBDFPattern.MatchString(binding.PFAddress) || name != directVFIOName(binding.PCIAddress) || binding.VFIndex < 0 {
				return fmt.Errorf("invalid native VF binding %q", name)
			}
			if previous, ok := owners[binding.PCIAddress]; ok && previous != uid {
				return fmt.Errorf("native VF %s recorded for claims %s and %s", binding.PCIAddress, previous, uid)
			}
			owners[binding.PCIAddress] = uid
			if dev := s.allocatable[name]; dev != nil && dev.Vfio != nil && dev.Vfio.IsVF {
				dev.Vfio.preConfigureDriver = ""
			}
		}
		if claim.Releasing || checkpoint.V1.PreparedClaims[uid] == nil {
			for _, binding := range claim.Devices {
				if err := s.withholdDirectBDF(binding.PCIAddress); err != nil {
					return err
				}
			}
			pending = append(pending, uid)
		} else if err := s.validatePreparedNativeVfio(uid); err != nil {
			klog.Warningf("Withholding prepared native VF claim %s: %v", uid, err)
			for _, binding := range claim.Devices {
				if err := s.withholdDirectBDF(binding.PCIAddress); err != nil {
					return err
				}
			}
		}
	}
	sort.Strings(pending)
	for _, uid := range pending {
		if err := s.Unprepare(uid); err != nil {
			klog.Warningf("Native VF cleanup for claim %s will retry: %v", uid, err)
		}
	}
	return nil
}
