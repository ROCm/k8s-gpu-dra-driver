# AMD GPU DRA Driver — Device Attributes and Capabilities

This document summarizes what the AMD GPU DRA driver exposes through
Kubernetes Dynamic Resource Allocation (DRA) ResourceSlices and how to
interpret those attributes and capacities when selecting devices.

The driver discovers AMD GPUs present on a node and advertises them as DRA
Devices. It supports:
- Full, unpartitioned GPUs
- Pre-partitioned devices (for platforms that expose partitions)
- Auto-partition mode (virtual partition devices created on-demand)

Device selection can then use DRA attributes to target either full GPUs or
partitions.

## Device identity and naming

- Full GPU / partition canonical name: `gpu-<cardIndex>-<renderIndex>`
  (e.g., `gpu-0-128`)
- Auto-partition canonical name: `gpu-<gpuIndex>-<computeMode>-<memoryMode>`
  (e.g., `gpu-0-cpx-nps4`)

## Device types (full GPU vs partition)

The driver distinguishes full GPUs from partitions via the `type` attribute:
- Full GPU: `type = amdgpu`
- Partition: `type = amdgpu-partition`

You can use this attribute in a claim's `DeviceSelector` to select only
full GPUs or only partitions.

## Attributes for a full GPU

The following attributes are attached to each full GPU device:
- `type` (string): `amdgpu`
- `deviceID` (string): PCI device ID from sysfs (e.g., `0x740f`). All GPUs
  of the same model share the same `deviceID`.
- `gfxTarget` (string): the GPU's LLVM target name, as ROCm names it, from
  KFD's `gfx_target_version` (e.g., `gfx942` or `gfx1151`); omitted when KFD
  reports none. A gfx1250 at ASIC revision 0 (A0) is `gfx1250-strict`, as
  ROCm's runtime reports it unless `HSA_DISABLE_GFX12_STRICT=1`
- `productName` (string): Product name (normalized)
- `driverVersion` (semver): Kernel driver version
- `partitionProfile` (string): For platforms that support partitioning, the
  current compute+memory profile (e.g., `spx_nps1`); omitted on devices
  that do not support partitioning
- `numaNode` (int): NUMA node the GPU is attached to (read from sysfs)
- `resource.kubernetes.io/pciBusID` (string): PCI bus address in extended BDF
  notation (e.g., `0000:19:00.0`). Standard Kubernetes attribute. Unique per
  physical GPU — use this for same-parent or different-parent constraints.
- `resource.kubernetes.io/pcieRoot` (string): PCIe root complex (e.g.,
  `pci0000:00`). Standard Kubernetes attribute for topology-aware scheduling.

Capacity values for full GPUs:
- `memory` (quantity, bytes): Advertised VRAM size. When VRAM cannot be read, the
  driver publishes `0`. Zero is a sentinel for an unknown/unreadable value, not a
  measured physical capacity.
- `computeUnits` (quantity): Number of compute units (CUs)
- `simdUnits` (quantity): Number of SIMD units

Workloads which require a minimum amount of VRAM should explicitly select a
positive capacity, and should guard the reference so the selector does not abort
allocation on a device that has no `memory` capacity:

```cel
cel.bind(cap, device.capacity["gpu.amd.com"],
  has(cap.memory) && cap.memory.compareTo(quantity("16Gi")) >= 0)
```

A selector that references a capacity a device does not publish is an evaluation
error that aborts the whole allocation, not a simple non-match, so the
`has(cap.memory)` guard keeps the selector robust as other device types are
added. This driver always publishes `memory` (`0` when unreadable), so the guard
is precautionary here and matters mainly for capacities other drivers may leave
unset. Devices with unknown VRAM remain allocatable to claims which do not
reference memory.

## Attributes for a partition

The following attributes are attached to each GPU partition device:
- `type` (string): `amdgpu-partition`
- `deviceID` (string): PCI device ID of the parent GPU (same value as the
  parent's `deviceID`, since partitions share the same physical device)
- `gfxTarget` (string): the parent GPU's LLVM target name (e.g., `gfx942`)
- `productName` (string): parent product name
- `driverVersion` (semver): inherited from parent
- `partitionProfile` (string): compute+memory profile of the partition
- `numaNode` (int): NUMA node inherited from the parent GPU
- `resource.kubernetes.io/pciBusID` (string): PCI bus address of the parent
  GPU. Identical for all partitions from the same physical device — use this
  to match or distinguish parents.
- `resource.kubernetes.io/pcieRoot` (string): parent's PCIe root complex

Capacity values for partitions:
- `memory` (quantity, bytes): VRAM capacity attributed to the partition, or `0`
  when it cannot be read (the same unknown/unreadable sentinel as for full GPUs)
- `computeUnits` (quantity): number of CUs attributed to the partition
- `simdUnits` (quantity): number of SIMD units attributed to the partition

## How to select full GPUs vs partitions in claims

Use the `type` attribute selector in your ResourceClass/Claim to differentiate.
Examples (simplified):

Select only full GPUs:
```yaml
spec:
  devices:
    requests:
    - name: gpu
      deviceClassName: gpu.amd.com
      selectors:
        - cel:
            expression: 'device.attributes["gpu.amd.com"].type == "amdgpu"'
```

Select only partitions:
```yaml
spec:
  devices:
    requests:
    - name: gpu
      deviceClassName: gpu.amd.com
      selectors:
        - cel:
            expression: 'device.attributes["gpu.amd.com"].type == "amdgpu-partition"'
```

You may also combine with capacities and other attributes (e.g., the `memory`
capacity, or the `deviceID`, `productName`, `gfxTarget`, and PCIe topology
attributes) depending on scheduling needs.

### Select GPUs by architecture

ROCm libraries and applications are built for a list of LLVM targets, so
`gfxTarget` selects the GPUs an image supports, including on GPUs that publish
no `productName`. Guard the reference, as for `memory` above, since the
attribute is omitted when KFD reports no target:

```yaml
selectors:
  - cel:
      expression: >-
        cel.bind(attrs, device.attributes["gpu.amd.com"],
          has(attrs.gfxTarget) && attrs.gfxTarget in ["gfx1100", "gfx1151", "gfx1201"])
```

### Request multiple partitions from the same parent GPU

To ensure two (or more) partitions come from the SAME physical GPU, use
`constraints.matchAttribute: resource.kubernetes.io/pciBusID` across multiple
named requests. Each request selects a single partition, and the constraint
enforces that the PCI bus address (and therefore the parent GPU) matches:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: two-partitions-same-parent
spec:
  devices:
    requests:
    - name: p0
      exactly:
        deviceClassName: gpu.amd.com
        allocationMode: ExactCount
        count: 1
        selectors:
          - cel:
              expression: 'device.attributes["gpu.amd.com"].type == "amdgpu-partition"'
    - name: p1
      exactly:
        deviceClassName: gpu.amd.com
        allocationMode: ExactCount
        count: 1
        selectors:
          - cel:
              expression: 'device.attributes["gpu.amd.com"].type == "amdgpu-partition"'
    constraints:
    - matchAttribute: resource.kubernetes.io/pciBusID
      requests: ["p0", "p1"]
```

Notes:
- This does not require hard-coding a specific PCI address; the scheduler
  will choose a parent that has enough partitions to satisfy all listed
  requests where possible.
- If you instead want partitions from DIFFERENT parents, use
  `constraints.distinctAttribute: resource.kubernetes.io/pciBusID`.

## NUMA-aware GPU scheduling

The `numaNode` attribute reports the NUMA node each GPU is attached to. Use it
to co-locate GPUs on the same NUMA node and reduce memory-access latency for
CPU-GPU workloads.

The recommended pattern is `constraints.matchAttribute` — the scheduler picks
any NUMA node but guarantees every matched request lands on the same one:

```yaml
spec:
  devices:
    requests:
      - name: g0
        deviceClassName: gpu.amd.com
      - name: g1
        deviceClassName: gpu.amd.com
      - name: g2
        deviceClassName: gpu.amd.com
      - name: g3
        deviceClassName: gpu.amd.com
    constraints:
      - matchAttribute: gpu.amd.com/numaNode
        requests: ["g0", "g1", "g2", "g3"]
```

See `example/example-numa-aligned-gpus.yaml` for a complete working example
that uses this pattern to run two tensor-parallel vLLM replicas, each pinned to
a single NUMA node.

If you need GPUs from a *specific* NUMA node, add a CEL selector instead:

```yaml
selectors:
  - cel:
      expression: 'device.attributes["gpu.amd.com"].numaNode == 0'
```

## Auto-partition mode (virtual partition devices) [Beta]

When auto-partition is enabled (the `AutoPartition` feature gate, set via
`--feature-gates=AutoPartition=true` or `FEATURE_GATES=AutoPartition=true`), the
driver advertises virtual partition devices for every valid compute+memory
partition combination on each partitionable GPU. Non-partitionable GPUs are
still advertised as normal full GPU devices.

This mode requires Kubernetes 1.36+ with DRA beta features enabled.

> **Do not run the Device Config Manager (DCM) on nodes where auto-partition is
> enabled.** In auto-partition mode the DRA driver is the sole owner of GPU
> partitioning: it decides the partition layout dynamically at claim-prepare time
> and reconfigures the hardware via `amd-smi`. DCM is a second partitioning
> authority that sets a fixed layout out-of-band. Running both against the same
> GPUs makes them fight over the hardware — the DRA driver will repartition a GPU
> that DCM configured (and vice-versa), producing incorrect layouts, failed
> reloads, and workloads landing on the wrong partition. Pick one: use DCM for
> statically pre-partitioned nodes, or auto-partition for dynamic partitioning —
> never both on the same node.

### How it works

1. On startup the driver discovers physical GPUs.
2. For each GPU that supports compute partitioning, it generates one virtual
   device per valid compute+memory combination:
   - `spx-nps1` -- full GPU (1 partition)
   - `dpx-nps1`, `dpx-nps2` -- dual partition (2 partitions)
   - `qpx-nps1` -- quad partition (4 partitions)
   - `cpx-nps1` -- 8-way compute partition, single memory domain
   - `cpx-nps4` -- 8-way compute partition, 4-way memory domain
3. When a ResourceClaim is allocated and prepared, the driver calls `amd-smi`
   to set the requested compute and memory partition modes on the physical GPU.
4. Per-GPU shared counters (mutex) prevent conflicting partition modes from
   being allocated on the same GPU simultaneously.
5. Device taints (`NoExecute`) are applied to devices whose memory mode
   conflicts with the currently active memory mode on the node. Taints are
   removed when all allocations are released.

### Auto-partition device naming

Virtual devices are named `gpu-<gpuIndex>-<computeMode>-<memoryMode>`, for
example `gpu-0-cpx-nps4` or `gpu-1-spx-nps1`.

### Device types in auto-partition mode

The `type` attribute on auto-partition devices uses the same values as normal
devices to maintain compatibility with existing selectors:
- `type = amdgpu` for SPX mode (full GPU, 1 partition)
- `type = amdgpu-partition` for DPX/QPX/CPX modes (partitioned)

### Attributes for an auto-partition device

- `type` (string): `amdgpu` or `amdgpu-partition` (see above)
- `computePartition` (string): compute partition mode -- one of `spx`, `dpx`,
  `qpx`, `cpx`
- `memoryPartition` (string): memory partition mode -- one of `nps1`, `nps2`,
  `nps4`
- `gpuIndex` (int): physical GPU index on the node (0-based, sorted by PCI
  address)
- `pciAddr` (string): PCI bus address of the physical GPU
- `productName` (string): product name of the physical GPU
- `deviceID` (string): PCI device ID of the physical GPU (e.g., `0x740f`)
- `gfxTarget` (string): LLVM target name of the physical GPU (e.g., `gfx942`)
- `driverVersion` (semver): kernel driver version (normalized to semver)
- `driverVersionFull` (string): full kernel driver version string
- `numaNode` (int): NUMA node the GPU is attached to
- Topology attributes: `resource.kubernetes.io/pciBusID` and
  `resource.kubernetes.io/pcieRoot` (when derivable)

### Capacity values for auto-partition devices

- `partitions` (quantity): number of partitions this configuration creates
  (1 for SPX, 2 for DPX, 4 for QPX, 8 for CPX). This is a consumable capacity --
  multiple allocations can share the same partition configuration up to this
  count. A default request of 1 is applied when no explicit request is made.
- `memory` (quantity, bytes), `computeUnits` (quantity) and `simdUnits`
  (quantity): see below.

For devices with more than one partition, the published `value` of `memory`,
`computeUnits` and `simdUnits` is the total across all partitions of that
configuration (per-partition amount multiplied by the partition count). The
per-partition amount is published in `requestPolicy.default`, which is also the
only valid request value; each allocation consumes one partition's worth. For
SPX (1 partition) there is no `requestPolicy` and `value` is the whole GPU.

Per-partition memory is estimated as whole-GPU VRAM divided by the partition
count. In NPS1 this matches what the kernel reports. In NPS2 and NPS4 the memory
domains are not guaranteed to be equal in size, so the kernel's per-partition
figure can differ from the estimate by a few MiB (measured 8 MiB for `dpx-nps2`
on MI350X).

To select by per-partition size, request the amount in `capacity.requests`
on the claim. The request is checked against each device's `requestPolicy`: it
is rounded up to the nearest valid value, and a device whose valid values are
all smaller is ineligible. A multi-partition device has a single valid value
(one partition's share), so the request below matches only configurations whose
per-partition memory is at least 30Gi. SPX devices have no `requestPolicy`, so
they match when the whole GPU is at least that large.

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: gpu-30gi-per-partition
spec:
  devices:
    requests:
    - name: gpu
      exactly:
        deviceClassName: gpu.amd.com
        capacity:
          requests:
            memory: 30Gi
```

A CEL selector on `device.capacity["gpu.amd.com"].memory` compares against the
device total, not one partition's share, so do not use it alone to select by
partition size.

### Shared counters

Each partitionable GPU has a shared counter set named `gpu-<gpuIndex>-mutex`
with a single counter `partition-mode` of capacity 1. Every virtual partition
device for that GPU consumes this counter, so the scheduler ensures only one
partition configuration can be active per GPU at a time.

### Memory partition taints

When the first partition allocation on a node sets the memory mode (e.g.,
`nps4`), all virtual partition devices with a different memory mode receive a
`NoExecute` taint with key `gpu.amd.com/memory-partition-conflict`. This
prevents the scheduler from allocating incompatible memory modes. When all
partition allocations are released, taints are removed and any memory mode
becomes available again.

### Enabling auto-partition via Helm

> **Drain the node before enabling or disabling this feature gate.**
> Enabling it changes how GPUs are advertised: physical GPU devices are replaced
> by synthetic partition devices. Allocations made before the switch are not
> tracked by the partition state, so a claim prepared afterwards can repartition
> a GPU that an existing pod is still using, resetting it mid-workload. The same
> applies when turning the gate back off.

Enable the `AutoPartition` feature gate in your Helm values:

```yaml
featureGates:
  AutoPartition: true
```

Or via command line:
```bash
helm install amd-gpu-driver ./helm-charts-k8s \
  --set featureGates.AutoPartition=true
```

### Selecting auto-partition devices in claims

Request a specific partition configuration using `computePartition` and
`memoryPartition` attribute selectors:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: cpx-partition
spec:
  devices:
    requests:
    - name: gpu
      deviceClassName: gpu.amd.com
      selectors:
        - cel:
            expression: 'device.attributes["gpu.amd.com"].computePartition == "cpx"'
        - cel:
            expression: 'device.attributes["gpu.amd.com"].memoryPartition == "nps4"'
```

Request a full GPU (SPX mode):

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: full-gpu
spec:
  devices:
    requests:
    - name: gpu
      deviceClassName: gpu.amd.com
      selectors:
        - cel:
            expression: 'device.attributes["gpu.amd.com"].computePartition == "spx"'
```

### Migrating from the device plugin

If your workloads currently request partitioned GPUs from the AMD GPU device
plugin using extended resource names such as `amd.com/cpx_nps4`, see
[Migrating partitioned-GPU workloads from the device plugin to DRA](device-plugin-to-dra-partitions.md)
for the mapping to DRA ResourceClaims. The DRA driver does not advertise
per-partition extended resource names; partition configurations are selected via
claim attributes instead.

## Current capabilities and notes

- Discovery: the driver walks the relevant sysfs paths to find AMD GPUs and
  (when present) additional exposed partitions (e.g., on platforms that publish
  partition nodes). It correlates DRM indices and KFD topology to enrich device
  information (VRAM, SIMD/CU counts).
- Pre-partitioned devices: supported and reported as distinct DRA Devices with
  their own identity and capacities. Partitions share the same `pciBusID`
  as their parent GPU, enabling same-parent and different-parent constraint
  patterns.
- Auto-partition mode: when enabled, the driver advertises virtual partition
  devices for all valid compute+memory combinations and dynamically partitions
  GPUs at claim-prepare time via `amd-smi`. Shared counters and device taints
  enforce partition mode exclusivity. Requires Kubernetes 1.36+.
- Topology hinting: `resource.kubernetes.io/pcieRoot` and
  `resource.kubernetes.io/pciBusID` standard attributes enable topology-aware
  scheduling.
- NUMA node discovery: the driver reads the NUMA node for each GPU from sysfs
  and exposes it as an integer attribute for NUMA-aware scheduling.
- Unreadable metrics: when VRAM cannot be read reliably, the driver publishes a
  `memory` capacity of `0` (a sentinel for unknown, not a real size) rather than
  guessing. Memory-aware claims should require a positive capacity behind an
  existence guard (see the selector example above).

## VFIO passthrough devices

When the `VFIOPassthrough` feature gate is enabled, the driver advertises VFIO
passthrough devices with `type = vfio`. These come from two sources:

1. **Dual-entry siblings** — each compute GPU (`type=amdgpu`) that is not an
   SR-IOV VF also appears as a VFIO device (`type=vfio`) for PF passthrough.
2. **GIM SR-IOV VFs** — VFs created by the GIM driver appear as VFIO devices
   with `isVF=true`.

### Attributes for a VFIO device

| Attribute | Type | Description |
|-----------|------|-------------|
| `type` | string | Always `vfio` |
| `numaNode` | int | NUMA node affinity |
| `iommuGroup` | string | IOMMU group number |
| `pciAddr` | string | PCI BDF address (e.g., `0000:1b:02.0`) |
| `isVF` | bool | `true` for SR-IOV VFs, `false` for PF passthrough |
| `productName` | string | GPU product name (e.g., `Instinct_MI300X`) |
| `deviceID` | string | PCI device ID (e.g., `0x740f`) |
| `vendorID` | string | PCI vendor ID (`0x1002` for AMD) |

`isVF` is published only on `type=vfio` devices. Compute devices, including
VFs bound to `amdgpu`, omit it, so guard references to `isVF` with `has(...)`
when a selector may also evaluate compute devices.

Standard topology attributes (`resource.kubernetes.io/pciBusID`,
`resource.kubernetes.io/pcieRoot`) are also published when available.

Devices advertised as `type=vfio` do not publish `partitionProfile`. For GIM
VFs, the active accelerator partition mode cannot be determined from the VF
count. A VF may expose multiple logical compute partitions inside its guest,
but remains one allocatable PCI VF.

### Capacity for VFIO devices

GIM VFs publish per-VF capacity computed as the PF's total capacity divided
equally by the number of active VFs:

- `memory` (quantity, bytes): PF VRAM / NumVFs
- `computeUnits` (quantity): PF CUs / NumVFs
- `simdUnits` (quantity): PF SIMDs / NumVFs

Dual-entry PF siblings publish the full PF capacity. Pre-bound PF-passthrough
devices (already on `vfio-pci` at discovery) have no capacity data.

The capacity map is omitted entirely when all three values are zero.

### Selecting VFIO devices

When `VFIOPassthrough` is enabled, the Helm chart creates the
`gpu.amd.com-vfio` DeviceClass for direct VFIO claims. Its selector is:

```yaml
selectors:
- cel:
    expression: >-
      device.driver == 'gpu.amd.com' &&
      device.attributes['gpu.amd.com'].type == 'vfio'
```

Use `deviceClassName: gpu.amd.com-vfio` for direct claims. Compute claims and
`VfioDeviceConfig` conversions use `gpu.amd.com` instead. Deployments with
externally managed DeviceClasses need the same compute/VFIO class split.

To select only GIM VFs within `gpu.amd.com-vfio`, add this expression to
`requests[].exactly.selectors[].cel.expression`:

```cel
has(device.attributes['gpu.amd.com'].isVF) &&
device.attributes['gpu.amd.com'].isVF
```

To select only PF passthrough devices, use:

```cel
has(device.attributes['gpu.amd.com'].isVF) &&
!device.attributes['gpu.amd.com'].isVF
```

### Dual-entry advertising and sibling exclusion

When `VFIOPassthrough` is enabled, each compute GPU that is not an SR-IOV VF (a
PF, or a GPU without SR-IOV) appears in the ResourceSlice as both a compute
device (`type=amdgpu`) and a VFIO device (`type=vfio`). The scheduler allocates
whichever type the claim requests. A `type=vfio` entry claimed without a
`VfioDeviceConfig` gets the default VFIO configuration.

If the plugin restarts while a direct VFIO claim has rebound its PF to
`vfio-pci`, it publishes that PF's VFIO entry alone until release. Release
returns the PF to `amdgpu`, rediscovers both entries, and republishes their
shared exclusion counter. A PF whose release is still failing is withheld
until cleanup succeeds.

Compute VFs (SR-IOV VFs bound to `amdgpu`) are advertised only as
`type=amdgpu`. Unbound GIM VFs are discovered separately and advertised only as
`type=vfio`. To use a compute VF for passthrough, claim it with a
`VfioDeviceConfig`, which converts it during Prepare.

Sibling exclusion is bidirectional and enforced by the scheduler at allocation
time: both entries of a GPU consume the same capacity-1 counter (see below),
so once either one is allocated the other cannot be. Both entries stay in the
ResourceSlice while the plugin is running; the one that is not allocated
simply cannot be satisfied until the claim is released. This relies on KEP-4815
partitionable devices (`DRAPartitionableDevices`, beta and enabled by default
since Kubernetes 1.36).

Pre-bound PF-passthrough devices (GPUs already bound to `vfio-pci` at discovery
time, e.g., by the GPU Operator) are different. They appear as VFIO-only
devices with no compute sibling and no sibling exclusion counter.

**PFs with active VFs.** A PF whose `sriov_numvfs` is greater than 0 is already
partitioned and cannot be passed through. The driver does not advertise a
`type=vfio` entry for it, neither a dual-entry sibling nor a pre-bound PF, and
logs `Not advertising <bdf> for VFIO passthrough` or
`Skipping PF <bdf> for VFIO passthrough` at startup. Prepare also refuses such a
PF with `active VFs must be removed first`, which covers VFs enabled after
discovery. Discovery runs once at plugin startup, so restart the plugin after
changing `sriov_numvfs` to refresh the ResourceSlice.

If an existing `sriov_numvfs` value cannot be read or parsed, the driver
withholds that PF's VFIO entry and rejects PF binding at Prepare. GIM VFs are
withheld unless their PF has a valid count at least as large as its `virtfn*`
link count. Compute entries remain available.

### KEP-4815 SharedCounters for mutual exclusion

The driver publishes one `SharedCounterSet` for each PCI function advertised
as both a compute GPU and a VFIO device:

- **Counter set name:** `pf-<pci-addr>-counter-set` (PCI address in DNS label
  form, e.g., `pf-0000-0a-00-0-counter-set`)
- **`fn-<pci-addr>`** (functions with dual entries): value 1. The compute and
  the VFIO entry of that PCI function each consume 1, so only one of them can
  be allocated at a time.

GIM VFs, pre-bound VFIO PFs, and compute GPUs without a VFIO sibling consume
no shared counters. Counter sets are published in their own ResourceSlices,
at most 8 per slice.

---

If you need additional attributes or different representations, please open an
issue discussing your use case.

For troubleshooting missing attributes or unexpected values, see the
[Troubleshooting Guide](troubleshooting.md#expected-attributes-missing-from-resourceslices).
