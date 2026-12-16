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
	"encoding/json"

	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager/checksum"
)

type Checkpoint struct {
	Checksum checksum.Checksum `json:"checksum"`
	V1       *CheckpointV1     `json:"v1,omitempty"`
}

// CheckpointV1 is the persisted driver state.
//
// Every field must stay `omitempty`. VerifyChecksum re-marshals the decoded
// struct rather than hashing the bytes on disk, so a binary that does not know a
// field drops it and would compute a different checksum. With omitempty the JSON
// is byte-identical whenever the field is unset, which is what lets a driver
// predating these partition fields keep reading checkpoints written by this one.
type CheckpointV1 struct {
	PreparedClaims   PreparedClaims      `json:"preparedClaims,omitempty"`
	ActiveMemoryMode string              `json:"activeMemoryMode,omitempty"`
	GPUComputeModes  map[int]string      `json:"gpuComputeModes,omitempty"`
	MemoryReload     *MemoryReloadMarker `json:"memoryReload,omitempty"`

	// AssignedSlots records which partition slot each allocation share holds,
	// keyed gpuIndex -> shareKey -> slot. Persisted at reservation time so a
	// restart mid-Prepare (notably during an async memory reload) recovers the
	// reservation and its slot rather than losing them.
	AssignedSlots map[int]map[string]int `json:"assignedSlots,omitempty"`

	// VfioConversions records GPUs converted to VFIO on a claim's behalf,
	// keyed claimUID -> device name. An entry lives until the device has been
	// rebound to its original driver, so a restart can still return devices
	// for prepared claims and finish rebinds left by a failed Prepare.
	VfioConversions map[string]map[string]*VfioConversionRecord `json:"vfioConversions,omitempty"`

	// DirectVfioBindings records PFs rebound for direct type=vfio sibling
	// claims. Releasing keeps the full prepared claim available while Unprepare
	// finishes after a crash.
	DirectVfioBindings map[string]*DirectVfioClaim `json:"directVfioBindings,omitempty"`

	// NativeVfioBindings remembers initially unbound GIM VFs until their
	// claim has returned them to the unbound state and completed CDI cleanup.
	NativeVfioBindings map[string]*NativeVfioClaim `json:"nativeVfioBindings,omitempty"`
}

type NativeVfioClaim struct {
	Devices   map[string]*NativeVfioBinding `json:"devices"`
	Releasing bool                          `json:"releasing,omitempty"`
}

type NativeVfioBinding struct {
	PCIAddress string `json:"pciAddress"`
	PFAddress  string `json:"pfAddress"`
	VFIndex    int    `json:"vfIndex"`
	VendorID   string `json:"vendorID"`
	DeviceID   string `json:"deviceID"`
}

type DirectVfioClaim struct {
	Devices   map[string]*DirectVfioBinding `json:"devices"`
	Releasing bool                          `json:"releasing,omitempty"`
}

type DirectVfioBinding struct {
	PCIAddress     string `json:"pciAddress"`
	OriginalDriver string `json:"originalDriver"`
}

// VfioConversionRecord is the persisted form of one GPU->VFIO conversion: the
// original GPU's identity and attributes, plus the VFIO details needed to
// rebind it.
type VfioConversionRecord struct {
	PCIAddress       string `json:"pciAddress"`
	IsVF             bool   `json:"isVF,omitempty"`
	IOMMUGroup       string `json:"iommuGroup,omitempty"`
	CardIndex        int    `json:"cardIndex"`
	RenderIndex      int    `json:"renderIndex"`
	KFDID            string `json:"kfdID,omitempty"`
	DeviceID         string `json:"deviceID,omitempty"`
	GfxTarget        string `json:"gfxTarget,omitempty"`
	DriverVersion    string `json:"driverVersion,omitempty"`
	PartitionProfile string `json:"partitionProfile,omitempty"`
	ProductName      string `json:"productName,omitempty"`
	MemoryBytes      uint64 `json:"memoryBytes,omitempty"`
	ComputeUnits     int    `json:"computeUnits,omitempty"`
	SimdUnits        int    `json:"simdUnits,omitempty"`
	NumaNode         int    `json:"numaNode,omitempty"`
}

// MemoryReloadMarker records that a KMM-managed driver reload has been triggered
// for a memory partition change and is still converging. It persists across
// driver restarts so that a restart mid-reload resumes in the "poll for
// convergence" state instead of re-triggering the reload.
type MemoryReloadMarker struct {
	// Mode is the target memory partition mode (e.g. "nps4") being applied.
	Mode string `json:"mode"`
	// TriggeredAtUnix is the Unix timestamp (seconds) when the reload was
	// triggered, used to enforce a convergence deadline.
	TriggeredAtUnix int64 `json:"triggeredAtUnix"`
}

func newCheckpoint() *Checkpoint {
	pc := &Checkpoint{
		Checksum: 0,
		V1: &CheckpointV1{
			PreparedClaims: make(PreparedClaims),
		},
	}
	return pc
}

func (cp *Checkpoint) MarshalCheckpoint() ([]byte, error) {
	cp.Checksum = 0
	out, err := json.Marshal(*cp)
	if err != nil {
		return nil, err
	}
	cp.Checksum = checksum.New(out)
	return json.Marshal(*cp)
}

func (cp *Checkpoint) UnmarshalCheckpoint(data []byte) error {
	return json.Unmarshal(data, cp)
}

func (cp *Checkpoint) VerifyChecksum() error {
	ck := cp.Checksum
	cp.Checksum = 0
	defer func() {
		cp.Checksum = ck
	}()
	out, err := json.Marshal(*cp)
	if err != nil {
		return err
	}
	return ck.Verify(out)
}
