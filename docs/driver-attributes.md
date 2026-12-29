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
- `productName` (string): Product name (normalized). Read from sysfs
  `product_name`, falling back to the AMD SMI market name when the sysfs value
  is empty or missing. Spaces and `/` become `_` and parentheses are removed.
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

## Sharing a full GPU by memory

With the `WholeGPUSharing` feature gate on, each full GPU is published with
`allowMultipleAllocations: true`, so several ResourceClaims can be allocated
the same GPU through consumable capacity (`DRAConsumableCapacity`, beta and on
by default since Kubernetes 1.36). A claim requests part of the GPU's `memory`,
and the scheduler places it only on a GPU whose unclaimed memory covers the
request:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: engine-a
spec:
  devices:
    requests:
    - name: gpu
      exactly:
        deviceClassName: gpu.amd.com
        capacity:
          requests:
            memory: 24Gi
```

This is the device a Strix Halo publishes with the gate on:

```yaml
- name: gpu-1-128
  allowMultipleAllocations: true
  attributes:
    type:
      string: amdgpu
    # ...
  capacity:
    memory:
      value: 65579952Ki
      requestPolicy:
        default: 64000Mi
        validRange:
          min: 256Mi
          step: 256Mi
    computeUnits:
      value: "40"
      requestPolicy:
        default: "0"
        validRange:
          min: "0"
    simdUnits:
      value: "80"
      requestPolicy:
        default: "0"
        validRange:
          min: "0"
```

- Memory is counted, not capped. Every claim on a GPU gets the same device
  nodes (`/dev/kfd` and the GPU's `card` and `renderD` nodes), and nothing
  stops a container from using more memory than its claim requested. A
  workload that does can cause out-of-memory errors in the others, so size
  each one to stay within its request.
- A claim that requests no `memory` consumes all of it (the `default`, which
  is the GPU's memory rounded down to 256Mi), so it still gets the GPU to
  itself, and prepare treats it as exclusive. To use a GPU alone, don't set a
  `memory` request.
- Requests are rounded up to a multiple of 256Mi; a request below 256Mi,
  including `0`, consumes 256Mi. A request for the GPU's full `value` is
  rounded up past it (65579952Ki becomes 64256Mi on a Strix Halo), so it can
  never be allocated.
- Compute is time-shared, not divided: a claim consumes no `computeUnits` or
  `simdUnits` unless it requests them, and requesting them only counts them.
- A share can't be converted to VFIO. A claim with a `VfioDeviceConfig` must
  not set a `memory` request.
- On an APU, `memory` is the GPU's local memory as KFD reports it: the GTT
  size when the BIOS carve-out is smaller than GTT (65579952Ki on a Strix Halo
  with a 512 MiB carve-out), otherwise the carve-out. That is the pool ROCm
  allocates from. GTT is system RAM, which Kubernetes also counts as node
  memory.
- A GPU whose memory reads as `0` stays exclusive. Partitions and
  auto-partition devices are unaffected.
- The gate can be turned on or off while claims are running. The scheduler
  doesn't place a share beside a claim allocated with the gate off, or a
  claim allocated with the gate off beside a share, and prepare refuses both.
  Each waits until the GPU is free.

See `example/example-memory-shares.yaml` for two pods sharing one GPU.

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

1. On startup the driver queries AMD SMI accelerator partition profiles
   for each physical GPU by PCI address. Each profile specifies its compute
   mode, compatible memory modes and number of partitions.
2. The driver advertises one virtual device per supported compute and memory
   pair. Memory mode applies across the node, so the driver keeps only memory
   modes supported by every partitionable GPU on that node. A GPU with neither
   `current_compute_partition` nor XCP children remains a whole device even
   if AMD SMI lists profiles. The driver also accepts `NOT_SUPPORTED` and
   `NOT_YET_IMPLEMENTED` for these GPUs. A read error on an existing control
   prevents discovery until the driver can verify the compute mode.
3. During claim preparation the driver sets the requested memory mode on the
   node and waits for all partitionable GPUs to report that mode across kubelet
   retries. It then applies the compute mode to the selected GPU. Preparation
   verifies the compute mode, including SPX, before creating the claim's CDI
   specification. For partitioned modes, the number of visible devices must
   match the profile before the driver maps the assigned slot. The driver
   holds the reservation and polls for up to one second. If verification still
   fails, it releases the reservation and kubelet retries preparation.
4. Per-GPU shared counters (mutex) prevent conflicting partition modes from
   being allocated on the same GPU simultaneously.
5. Device taints (`NoExecute`) are applied to devices whose memory mode
   conflicts with the currently active memory mode on the node. Taints are
   removed when all allocations are released.

For example, the following profiles were observed on individual systems.
Check the ResourceSlices on your cluster for the available devices.

| GPU | Compute mode | Compatible memory modes | Shares |
| --- | --- | --- | --- |
| MI350P | CPX | NPS1 | 4 |
| MI350X | CPX | NPS1, NPS2 | 8 |
| MI300X | QPX | NPS1, NPS4 | 4 |
| MI300X | CPX | NPS1, NPS4 | 8 |

**Upgrade note for MI300X.** With the profiles observed on MI300X, the driver
no longer advertises `gpu-N-dpx-nps2` and now advertises `gpu-N-qpx-nps4`
on nodes that support NPS4. Review claims and templates that select DPX/NPS2
before upgrading. QPX/NPS4 changes both the partition count and memory layout.

The complete profile list can include modes that require a driver reload.
For example, a GPU in NPS2 can advertise `spx-nps1` even if the current
`available_compute_partition` file omits SPX. If a reload fails to converge
within ten minutes, the next retry reports the requested memory mode and
the PCI addresses and actual modes of the GPUs that have yet to switch.

If the plugin restarts during a checkpointed reload, it retries GPU discovery
once per second until the reserved GPUs are available or the original
ten-minute deadline expires. A restart does not reset the deadline.

Discovery skips profiles with unusable counts or memory masks. An unexpected
AMD SMI query error, conflicting counts for the same pair, or a partitionable
GPU without usable profiles prevents startup. Check the plugin logs for the
affected GPU and verify AMD SMI access on the node. Use the ROCm and amdgpu
versions supported by your DRA driver release.

### Auto-partition device naming

Virtual devices are named `gpu-<gpuIndex>-<computeMode>-<memoryMode>`, for
example `gpu-0-cpx-nps4` or `gpu-1-spx-nps1`.

### Device types in auto-partition mode

The `type` attribute on auto-partition devices uses the same values as normal
devices to maintain compatibility with existing selectors:
- `type = amdgpu` for SPX mode (full GPU, 1 partition)
- `type = amdgpu-partition` for DPX/TPX/QPX/CPX modes (partitioned)

### Attributes for an auto-partition device

- `type` (string): `amdgpu` or `amdgpu-partition` (see above)
- `computePartition` (string): compute partition mode -- one of `spx`, `dpx`,
  `tpx`, `qpx`, `cpx`
- `memoryPartition` (string): memory partition mode -- one of `nps1`, `nps2`,
  `nps4`, `nps8`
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

- `partitions` is the share count reported by the GPU's AMD SMI profile.
  Each allocation consumes one share by default.
- `memory` (quantity, bytes), `computeUnits` (quantity) and `simdUnits`
  (quantity): see below.

For devices with more than one partition, the published `value` of `memory`,
`computeUnits` and `simdUnits` is the total across all partitions of that
configuration (per-partition amount multiplied by the partition count). The
per-partition amount is published in `requestPolicy.default`, which is also the
only valid request value. Each allocation consumes one partition's worth.
Single-share devices omit `requestPolicy` and report the whole GPU's capacity.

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
per-partition memory is at least 30Gi. Single-share devices match
when the whole GPU is at least that large.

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

A node uses one GPU memory partition mode at a time. The first partition
allocation sets the mode for all GPUs on the node. The driver applies a
`NoExecute` taint with key `gpu.amd.com/memory-partition-conflict` to virtual
partition devices that require a different memory mode. A Pod already running
in the active mode keeps running when a conflicting claim arrives. The driver
removes the taints when the last partition allocation on the node is released.

For example, suppose two Pods request `cpx-nps4` and `spx-nps1` at the same
time. If the scheduler places them on different nodes, both can run. If it
places both on the same node before the taints are visible, whichever claim
the driver reserves first sets the memory mode and its Pod can run. Kubernetes
evicts the other Pod with the event reason `DeviceTaintManagerEviction`.

Kubernetes deletes an evicted bare Pod, even if another node is available.
Use a Job or Deployment if the workload needs a controller to create a
replacement Pod.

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

When the `VFIOPassthrough` feature gate is enabled, the driver discovers GIM
SR-IOV VFs and advertises them as VFIO passthrough devices with `type = vfio`.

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

Standard topology attributes (`resource.kubernetes.io/pciBusID`,
`resource.kubernetes.io/pcieRoot`) are also published when available.

### Selecting VFIO devices

```yaml
selectors:
- cel:
    expression: >-
      device.driver == 'gpu.amd.com' &&
      device.attributes['gpu.amd.com'].type == 'vfio'
```

---

If you need additional attributes or different representations, please open an
issue discussing your use case.

For troubleshooting missing attributes or unexpected values, see the
[Troubleshooting Guide](troubleshooting.md#expected-attributes-missing-from-resourceslices).
