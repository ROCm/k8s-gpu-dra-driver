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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ROCm/k8s-gpu-dra-driver/pkg/amdgpu"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/consts"
	"github.com/ROCm/k8s-gpu-dra-driver/pkg/featuregates"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	klog "k8s.io/klog/v2"
)

func nativeVFOverride(pci string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(amdgpu.PCIDevicePath, pci, "driver_override"))
	value := strings.TrimSpace(string(raw))
	if value == "(null)" {
		value = ""
	}
	return value, err
}

func checkOwnedVFIOOverride(pci string) (string, error) {
	value, err := nativeVFOverride(pci)
	if err != nil {
		return "", err
	}
	if value != "" && value != consts.VFIODriverName {
		return "", fmt.Errorf("native VF %s has foreign driver override %q", pci, value)
	}
	return value, nil
}

func clearOwnedVFIOOverride(pci string) error {
	value, err := checkOwnedVFIOOverride(pci)
	if err != nil || value == "" {
		return err
	}
	return clearDriverOverride(pci)
}

func (vm *VfioPciManager) ensureVFIODriver() error {
	endpoint := filepath.Join(amdgpu.PCIDriversPath, consts.VFIODriverName, "bind")
	if _, err := os.Stat(endpoint); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if vm.loadVFIO != nil {
		if err := vm.loadVFIO(ctx); err != nil {
			return fmt.Errorf("load vfio-pci: %w", err)
		}
	} else if output, err := exec.CommandContext(ctx, "modprobe", consts.VFIODriverName).CombinedOutput(); err != nil {
		return fmt.Errorf("load vfio-pci: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if _, err := os.Stat(endpoint); err != nil {
		return fmt.Errorf("vfio-pci bind endpoint unavailable after modprobe: %w", err)
	}
	klog.Info("Loaded vfio-pci for native VF recovery")
	return nil
}

func (vm *VfioPciManager) bindOwnedNativeVF(name string, binding *NativeVfioBinding, legacyRecovery bool) error {
	pci := binding.PCIAddress
	lock := perGpuLock.Get(pci)
	lock.Lock()
	defer lock.Unlock()
	if err := validateNativeVfioBinding(name, binding); err != nil {
		return err
	}
	if legacyRecovery {
		if _, err := isolatedVFIOGroup(pci); err != nil {
			return err
		}
	}
	driver, err := amdgpu.GetPCIDriver(pci)
	if err != nil {
		return err
	}
	override, err := checkOwnedVFIOOverride(pci)
	if err != nil {
		return err
	}
	switch driver {
	case consts.VFIODriverName:
		return clearOwnedVFIOOverride(pci)
	case "":
		if override == "" {
			if err := os.WriteFile(filepath.Join(amdgpu.PCIDevicePath, pci, "driver_override"), []byte(consts.VFIODriverName), 0200); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("native VF %s is bound to foreign driver %q", pci, driver)
	}
	var bindErr error
	if vm.writeNativeBind == nil {
		bindErr = os.WriteFile(filepath.Join(amdgpu.PCIDriversPath, consts.VFIODriverName, "bind"), []byte(pci), 0200)
	} else {
		bindErr = vm.writeNativeBind(pci)
	}
	// Recheck identity before touching an override on a function that may have disappeared.
	if err := validateNativeVfioBinding(name, binding); err != nil {
		return errors.Join(bindErr, err)
	}
	if err := clearOwnedVFIOOverride(pci); bindErr != nil || err != nil {
		return errors.Join(bindErr, err)
	}
	driver, err = amdgpu.GetPCIDriver(pci)
	if err != nil || driver != consts.VFIODriverName {
		return fmt.Errorf("native VF %s did not bind to vfio-pci (driver %q, error %v)", pci, driver, err)
	}
	klog.Infof("Bound claim-owned native VF %s to vfio-pci", pci)
	return nil
}

func (s *DeviceState) releaseOwnedNativeVF(name string, binding *NativeVfioBinding) error {
	pci := binding.PCIAddress
	lock := perGpuLock.Get(pci)
	lock.Lock()
	defer lock.Unlock()
	if err := validateNativeVfioBinding(name, binding); err != nil {
		return err
	}
	if err := s.ensureNativeVFIOManager(); err != nil {
		return err
	}
	if _, err := checkOwnedVFIOOverride(pci); err != nil {
		return err
	}
	driver, err := amdgpu.GetPCIDriver(pci)
	if err != nil {
		return err
	}
	switch driver {
	case "":
	case consts.VFIODriverName:
		endpoint := filepath.Join(amdgpu.PCIDriversPath, consts.VFIODriverName, "unbind")
		if err := os.WriteFile(endpoint, []byte(pci), 0200); err != nil {
			return fmt.Errorf("unbind native VF %s from vfio-pci: %w", pci, err)
		}
		if err := validateNativeVfioBinding(name, binding); err != nil {
			return err
		}
	default:
		return fmt.Errorf("native VF %s is bound to unexpected driver %q", pci, driver)
	}
	return clearOwnedVFIOOverride(pci)
}

func (s *DeviceState) recoverPreparedClaimCDI(claim *resourceapi.ResourceClaim, cp *CheckpointV1) error {
	uid := string(claim.UID)
	owner := s.nativeVfioBindings[uid]
	if owner == nil || s.nativeRecoveryReady(uid, owner) {
		return s.restorePreparedVFIOCDI(claim, cp)
	}
	if owner.Releasing || !featuregates.Enabled(featuregates.VFIOPassthrough) ||
		claim.DeletionTimestamp != nil || len(claim.Status.ReservedFor) == 0 || claim.Status.Allocation == nil {
		return fmt.Errorf("claim %s cannot recover native VF binding: claim is inactive, releasing, or VFIO is disabled", uid)
	}
	if err := validateNoOverlappingPreparedDevices(claim, cp.PreparedClaims); err != nil {
		return err
	}
	if err := s.validateNativeVfioOwnership(claim); err != nil {
		return err
	}

	// Match the entire allocation, then preflight every endpoint before writing sysfs.
	results := sets.New[string]()
	for _, result := range claim.Status.Allocation.Devices.Results {
		if result.Driver != consts.DriverName {
			continue
		}
		key := allocationResultKey(uid, &result)
		if result.Pool != s.nodeName || result.ShareID != nil || results.Has(key) {
			return fmt.Errorf("invalid allocation for native VF recovery: %s", result.Device)
		}
		results.Insert(key)
	}
	staged := make(AllocatableDevices)
	legacy := make(map[string]bool)
	needsBind := false
	for _, device := range cp.PreparedClaims[uid] {
		if device == nil || !matchesPreparedVFIOAllocation(claim, device) {
			return fmt.Errorf("prepared device does not match the current allocation for claim %s", uid)
		}
		key := ShareKey(uid, device.RequestNames[0], device.DeviceName, nil)
		if !results.Has(key) {
			return fmt.Errorf("duplicate or unmatched prepared device %s", device.DeviceName)
		}
		results.Delete(key)
		isLegacy, iommuFD := savedVFIOBackends(device.ContainerEdits)
		if isLegacy == iommuFD {
			return fmt.Errorf("native VF recovery requires an all-VFIO claim with a known backend for %s", device.DeviceName)
		}
		binding := owner.Devices[device.DeviceName]
		if binding == nil {
			deviceInfo := s.allocatable[device.DeviceName]
			if deviceInfo == nil || deviceInfo.Vfio == nil {
				return fmt.Errorf("non-owned VFIO device %s is unavailable", device.DeviceName)
			}
			info := *deviceInfo.Vfio
			if err := validatePreparedVFIOIdentity(device.DeviceName, &info, s.directBinding(uid, device.DeviceName), nil, cp.VfioConversions[uid][device.DeviceName]); err != nil {
				return err
			}
			if _, err := liveVFIOCDIEdits(&info, iommuFD); err != nil {
				return err
			}
			continue
		}
		if err := validateNativeVfioBinding(device.DeviceName, binding); err != nil {
			return err
		}
		if err := s.checkNativeRecoveryExclusive(uid, device.DeviceName, binding.PCIAddress, cp); err != nil {
			return err
		}
		driver, err := amdgpu.GetPCIDriver(binding.PCIAddress)
		if err != nil {
			return err
		}
		if driver != "" && driver != consts.VFIODriverName {
			return fmt.Errorf("native VF %s is bound to foreign driver %q", binding.PCIAddress, driver)
		}
		if _, err := checkOwnedVFIOOverride(binding.PCIAddress); err != nil {
			return err
		}
		if isLegacy {
			if _, err := isolatedVFIOGroup(binding.PCIAddress); err != nil {
				return err
			}
		}
		legacy[device.DeviceName] = isLegacy
		needsBind = needsBind || driver == ""
	}
	if results.Len() != 0 || len(legacy) != len(owner.Devices) {
		return fmt.Errorf("incomplete native VF allocation for claim %s", uid)
	}

	// Use the same GIM discovery and metadata as initial publication, but stage
	// only this claim's exact VFs.
	mapping, err := amdgpu.GetVFMapping()
	if err != nil {
		return err
	}
	for _, group := range mapping {
		for _, vf := range group {
			name := directVFIOName(vf.PCIAddress)
			binding := owner.Devices[name]
			if binding == nil || vf.ParentPCIAddress != binding.PFAddress {
				continue
			}
			info := newGIMVFIODevice(vf, amdgpu.ReadPFCapacity(vf.ParentPCIAddress))
			info.preConfigureDriver = ""
			staged[name] = &AllocatableDevice{Vfio: info}
		}
	}
	if len(staged) != len(owner.Devices) {
		return fmt.Errorf("waiting for GIM to expose all native VFs for claim %s", uid)
	}
	if err := s.ensureNativeVFIOManager(); err != nil {
		return err
	}
	if needsBind {
		if err := s.vfioManager.ensureVFIODriver(); err != nil {
			return err
		}
	}
	names := sets.KeySet(staged).UnsortedList()
	slices.Sort(names)
	for _, name := range names {
		if err := s.vfioManager.bindOwnedNativeVF(name, owner.Devices[name], legacy[name]); err != nil {
			return fmt.Errorf("recover native VF %s: %w", name, err)
		}
	}

	// allocatable is only visible under the state lock. Roll back the staged
	// entries if the spec or desired inventory cannot be submitted.
	old := make(AllocatableDevices)
	for name, device := range staged {
		old[name] = s.allocatable[name]
		s.allocatable[name] = device
	}
	rollback := func() {
		for name, device := range old {
			if device == nil {
				delete(s.allocatable, name)
			} else {
				s.allocatable[name] = device
			}
		}
	}
	if err := s.restorePreparedVFIOCDI(claim, cp); err != nil {
		rollback()
		return err
	}
	if s.driver != nil {
		if err := s.driver.republishResourcesLocked(context.Background()); err != nil {
			rollback()
			return err
		}
	}
	return nil
}

// ensureNativeVFIOManager retries initialization without loading kernel modules.
func (s *DeviceState) ensureNativeVFIOManager() error {
	if !featuregates.Enabled(featuregates.VFIOPassthrough) {
		return fmt.Errorf("VFIO is disabled")
	}
	if s.vfioManager == nil {
		manager, err := NewVfioPciManager()
		if err != nil {
			return err
		}
		s.vfioManager = manager
	}
	return nil
}

func (s *DeviceState) nativeRecoveryReady(uid string, owner *NativeVfioClaim) bool {
	if s.validatePreparedNativeVfio(uid) != nil {
		return false
	}
	for _, binding := range owner.Devices {
		override, err := nativeVFOverride(binding.PCIAddress)
		if err != nil || override != "" {
			return false
		}
	}
	return true
}

func (s *DeviceState) checkNativeRecoveryExclusive(uid, name, pci string, cp *CheckpointV1) error {
	for otherUID, devices := range cp.PreparedClaims {
		if otherUID == uid {
			continue
		}
		for _, device := range devices {
			if device == nil {
				return fmt.Errorf("invalid prepared device for claim %s", otherUID)
			}
			live := s.allocatable[device.DeviceName]
			if device.DeviceName == name || live != nil && live.GetPCIAddress() == pci {
				return fmt.Errorf("native VF %s is held by another prepared claim", pci)
			}
		}
	}
	for _, devices := range cp.VfioConversions {
		for _, conversion := range devices {
			if conversion != nil && conversion.PCIAddress == pci {
				return fmt.Errorf("native VF %s is held by a VFIO conversion", pci)
			}
		}
	}
	for _, owner := range cp.DirectVfioBindings {
		for _, binding := range owner.Devices {
			if binding.PCIAddress == pci {
				return fmt.Errorf("native VF %s is held by a direct VFIO claim", pci)
			}
		}
	}
	return nil
}
