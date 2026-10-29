# Troubleshooting Guide

This guide helps cluster administrators diagnose common issues with the AMD GPU DRA driver and provides guidance for reporting problems.

## Quick diagnostic commands

Run these commands first when something isn't working:

```bash
# Check driver pod status
kubectl get pods -n <namespace> -l app.kubernetes.io/name=k8s-gpu-dra-driver

# Check driver pod logs
kubectl logs -n <namespace> <pod> -c plugin

# Check init container logs (if pod is stuck initializing)
kubectl logs -n <namespace> <pod> -c driver-init

# List ResourceSlices published by the driver
kubectl get resourceslices -o wide

# Inspect a specific ResourceSlice's attributes and capacities
kubectl get resourceslice <name> -o yaml

# Check ResourceClaim allocation status
kubectl get resourceclaim <name> -o yaml

# Check pod events for scheduling or claim errors
kubectl describe pod <name>
```

To collect everything below in one archive for a bug report, run the
[tech-support script](#collecting-tech-support) instead.

## Common issues

### Driver pod stuck in Init state

**Symptom:** Pod shows `Init:0/1` and the init container keeps restarting.

**Cause:** The `amdgpu` kernel module is not loaded on the node. The init container waits for `/sys/class/kfd` and `/sys/module/amdgpu/drivers/` to appear before allowing the driver to start.

**Resolution:**
1. Check if the kernel driver is loaded: `lsmod | grep amdgpu`
2. If missing, install the ROCm or `amdgpu-dkms` package for your distribution.
3. Verify the devices appear: `ls /sys/class/kfd/kfd/topology/nodes/`

### No ResourceSlices appearing

**Symptom:** `kubectl get resourceslices` returns no entries for a node where GPUs are expected.

**Cause:** The driver cannot discover GPUs via sysfs.

**Resolution:**
1. Check the driver pod logs for discovery errors: `kubectl logs -n <namespace> <pod> -c plugin`
2. Verify GPU hardware is visible on the node: `ls /sys/class/kfd/kfd/topology/nodes/`
3. Ensure the DaemonSet is scheduled to the correct nodes — check `nodeSelector` and `tolerations` in your Helm values.

### Expected attributes missing from ResourceSlices

**Symptom:** A CEL selector referencing an attribute fails, or an attribute you expect (based on documentation or examples) is absent from the ResourceSlice YAML.

**Cause:** The driver reads device attributes from sysfs at discovery time. If sysfs does not expose a particular attribute for your GPU model, it will not appear in the ResourceSlice. Documentation and examples may reference attributes that are not available on all hardware.

**Resolution:**
1. Inspect the ResourceSlice to see which attributes are actually published for your hardware:
   ```bash
   kubectl get resourceslice <name> -o yaml
   ```
2. Adjust your CEL selectors to reference only attributes that are present.
3. Check driver logs for `VRAM info not available ... reporting 0`. The corresponding ResourceSlice keeps the `memory` capacity key with a value of zero. This indicates that VRAM discovery failed; it does not mean that the GPU physically has no memory.

### ResourceClaim stuck Pending

**Symptom:** A ResourceClaim stays in Pending state and the pod referencing it is also Pending.

**Cause:** No available device matches the claim's CEL selector, or no ResourceSlices exist.

**Resolution:**
1. Verify ResourceSlices are published (see diagnostic commands above).
2. Compare the claim's CEL selector against actual device attributes in the ResourceSlice.
3. Common mistakes:
   - Referencing attributes not available on the hardware (see "Expected attributes missing" above).
   - Using wrong attribute names or values.
   - Requesting more GPUs than are available on any single node.

### Pod stuck Pending after ResourceClaim is allocated

**Symptom:** The ResourceClaim shows as allocated, but the pod remains Pending or fails to start.

**Cause:** Possible issues with CDI spec generation, kubelet plugin communication, or device preparation.

**Resolution:**
1. Check the driver pod logs for errors during device preparation:
   ```bash
   kubectl logs -n <namespace> <pod> -c plugin | grep -i "prepare\|error"
   ```
2. Verify CDI specs are being written to the configured path (default: `/var/run/cdi`).
3. Check kubelet logs on the node for DRA-related errors.

### Partition-related issues

**Symptom:** Partition devices do not appear in ResourceSlices, or partition claims remain Pending.

**Cause:** GPUs must be pre-partitioned before the driver can discover them. The driver does not dynamically create or modify GPU partitions.

**Resolution:**
1. Verify GPUs are partitioned: `amd-smi partition --list`
2. Partition GPUs before deploying the driver. See the [AMD GPU Operator partitioning guide](https://instinct.docs.amd.com/projects/gpu-operator/en/latest/dcm/applying-partition-profiles.html).
3. After partitioning, restart the driver pods to trigger re-discovery.
4. See the partition examples in [docs/demo.md](demo.md) for the expected setup.

## Known limitations

- **No dynamic GPU partitioning:** GPUs must be pre-partitioned before driver deployment. The driver discovers existing partitions but does not create, modify, or remove them.
- **Kubernetes 1.32+ required:** The DRA APIs used by this driver require Kubernetes 1.32 or later. The specific API version (`v1`, `v1beta2`, `v1beta1`) varies by Kubernetes version — the Helm chart auto-detects this.
- **Sysfs-dependent attributes:** Device attributes are read from sysfs at discovery time. Attributes not exposed by the kernel driver or hardware will not appear in ResourceSlices. Documentation and examples may reference attributes that are not available on all GPU models.
- **Unreadable VRAM:** When sysfs does not report a valid VRAM size, the driver publishes `memory: 0` and logs a warning. Memory-aware claims should require a positive capacity behind an existence guard (see the selector example in the driver attributes reference). Restart the driver after correcting the underlying sysfs/driver issue so discovery runs again.

## Collecting tech-support

`scripts/techsupport-dump.sh` collects the logs, manifests and node state
needed to debug a failed DRA run into a single `.tgz`. It needs only `bash`
3.2 or newer (the macOS default works) and `kubectl` (or `oc`) with your
kubeconfig (`KUBECONFIG` is honoured). It is best-effort:
a command that fails is recorded in `errors.txt` and the run continues, so it
also works when the plugin pod is CrashLooping or a `resource.k8s.io` kind is
not served by your cluster. It only reads from the cluster, apart from one
short-lived node debug pod per GPU node (see below). Secrets are never read.

```bash
# From a clone of this repository, or download the script from the main branch
curl -fsSLO https://raw.githubusercontent.com/ROCm/k8s-gpu-dra-driver/main/scripts/techsupport-dump.sh
chmod +x techsupport-dump.sh

./techsupport-dump.sh                       # auto-detects the driver namespace
./techsupport-dump.sh -n kube-amd-gpu --since 2h --node gpu-node-1
./techsupport-dump.sh --kubectl oc -o /tmp  # OpenShift, custom output dir
```

The OpenShift (`oc`) path has not been validated on a real OpenShift cluster.
With `oc`, the node debug pod uses `oc debug`'s own default image and
`--debug-image` is not applied.

The script prints the archive path when done, for example
`./dra-techsupport-20260101T120000Z.tgz`.

| Flag | Meaning |
|---|---|
| `-n, --namespace NS` | Driver namespace (default: found by label across all namespaces) |
| `-l, --selector SEL` | Plugin pod label selector (default `app.kubernetes.io/name=k8s-gpu-dra-driver,app.kubernetes.io/component=kubeletplugin`). The webhook selector is derived from it by replacing `kubeletplugin` with `webhook`. Set this if the chart uses `nameOverride`. |
| `-o, --output-dir DIR` | Where to write the directory and archive (default: current directory) |
| `--node NAME` | Only collect node-level data for this node (repeatable). A node without a plugin pod is still collected through the debug pod with default paths (with a warning); a node that does not exist is reported as a failure |
| `--since DUR` / `--tail N` | Log and kubelet journal window (default `24h`) and max lines per container (default `10000`) |
| `--journal-lines N` | Max kubelet journal lines per node (default `20000`). The journal travels through the debug pod's container log, which kubelet rotates at about 10 MiB, so a very large value can get truncated; truncated sections are reported as FAIL |
| `--kubectl CMD` | Client to use, e.g. `oc` or `"kubectl --context foo"` |
| `--debug-image IMG` | Image for the node debug pod (default: the DaemonSet's `driver-init` image) |
| `--kubelet-unit UNIT` | systemd unit for the kubelet journal. Default: `kubelet`, else the first existing of `k3s`, `k3s-agent`, `rke2-server`, `rke2-agent`; the unit used is the first line of `kubelet-journal-dra.txt` |
| `--debug-timeout SECS` | How long to wait for the debug pod to finish (default `180`) |
| `--no-node-debug` | Do not create the node debug pod (kubelet journal, `amd-smi` and `dmesg` are then missing) |
| `--timeout SECS` | Per-command timeout (default `120`) |

### What is collected

```
dra-techsupport-<timestamp>/
  SUMMARY.txt        every item with ok / n/a / FAIL status
  errors.txt         one line per failed command
  cluster/           Kubernetes version, nodes, API versions, all events
  dra/               ResourceSlices, DeviceClasses, ResourceClaims,
                     ResourceClaimTemplates (all namespaces, yaml + wide),
                     plugin DaemonSet (yaml, describe), image/args/env/feature
                     gates in use, namespace events, webhook Deployment and
                     webhook configuration (if installed)
  pods/<pod>/        pod.yaml, describe, events, and logs/<container>.log and
                     <container>.previous.log for all init and regular containers
  nodes/<node>/      node.yaml (taints, cordon state), describe, events,
                     kubelet-journal-dra.txt, plugin-registry-dir.txt,
                     plugins-dir.txt, cdi-specs.txt, checkpoint.json, lsmod.txt,
                     dmesg.txt, amd-smi-list.txt, amd-smi-partition.txt
```

Node-level data is read from the plugin pod with `kubectl exec` where the pod
has access: the kubelet plugin and registry directories, the CDI directory and
spec contents, the driver's `checkpoint.json` (prepared claims and device,
partition and PCI identifiers; no credentials; capped at 1 MiB) and `lsmod`.
The plugin pod cannot see the kubelet journal and its image contains neither
the `amd-smi` command nor `dmesg`, so the kubelet journal, `amd-smi` and
`dmesg`, plus any `exec` item that failed (for example when the plugin pod is
CrashLooping), are collected with a temporary `kubectl debug node/<node>` pod
that runs `chroot /host`. With `--no-node-debug` none of these is collected
(`dmesg` is still attempted via `exec` and is expected to fail on the stock
image). The debug pod needs permission to create a privileged pod in the driver
namespace and a host-installed `amd-smi` (looked up on `PATH`, `/opt/rocm/bin`,
`/opt/rocm-*/bin` and `/opt/rocm/core-*/bin`); if either is missing the
corresponding file records the reason and the item is marked FAIL in
`SUMMARY.txt`. Nothing is written on the node. `SUMMARY.txt` records the
`--kubectl` command with credential-style flags (`--token`, `--password`,
`--client-key`, `--client-certificate`, `--as*`) masked.

### Attaching to a bug report

Review the archive if your cluster data is sensitive (pod specs, node names
and kernel logs are included), then attach the `.tgz` to the
[GitHub issue](https://github.com/ROCm/k8s-gpu-dra-driver/issues/new?template=bug_report.md)
or Jira ticket together with the description described in
[Reporting issues](#reporting-issues). If the file is too large, re-run with a
smaller `--since`, `--tail` or `--node`.

## Reporting issues

When opening a GitHub issue, include the following information to help us diagnose the problem quickly.

### Environment

- Kubernetes version: `kubectl version`
- Helm chart version: `helm list -n <namespace>`
- GPU model and count: `amd-smi list` or `lspci | grep AMD`
- Node OS and kernel version: `uname -a`
- AMD GPU kernel driver version: `modinfo amdgpu | grep ^version`

### Diagnostic output

Run the [tech-support script](#collecting-tech-support) and attach the
resulting archive. It contains everything listed below. To collect by hand
instead:

- Driver pod logs: `kubectl logs -n <namespace> <pod> -c plugin`
- ResourceSlice listing: `kubectl get resourceslices -o yaml`
- ResourceClaim status (if applicable): `kubectl get resourceclaim <name> -o yaml`
- Pod describe output (if applicable): `kubectl describe pod <name>`

### Description

- What you expected to happen
- What actually happened
- Steps to reproduce

Use the [bug report issue template](https://github.com/ROCm/k8s-gpu-dra-driver/issues/new?template=bug_report.md) for a structured format.

## VFIO passthrough troubleshooting

### No VFIO devices in ResourceSlice

The `VFIOPassthrough` feature gate must be enabled:

```bash
--feature-gates=VFIOPassthrough=true
```

Verify with: `kubectl get resourceslices -o json | jq '.items[].spec.devices[].attributes["gpu.amd.com"].type'` — look for `vfio` entries.

### IOMMU not enabled

```bash
ls /sys/kernel/iommu_groups/
```

If empty or missing, IOMMU is not enabled. Add `amd_iommu=on` to the kernel
cmdline and reboot. Without IOMMU, the VFIO manager will not initialize.

### GIM driver not loaded (no VFs discovered)

```bash
lsmod | grep gim
ls /sys/bus/pci/drivers/gim/
```

GIM must be loaded for SR-IOV VF discovery. VFs appear as `virtfn*` symlinks
under the GIM-managed PF in sysfs.

### vfio_pci module not loaded

```bash
lsmod | grep vfio_pci
```

If not loaded: `modprobe vfio_pci`. The driver logs a warning at startup but
continues without it — pre-bound devices still work, but on-demand binding
will fail.

### PF has no `type=vfio` entry

**Symptom:** A GPU appears as `type=amdgpu` but has no `type=vfio` entry, or a
PF bound to `vfio-pci` is missing from the ResourceSlice. The plugin log has
`Not advertising <bdf> for VFIO passthrough: N active SR-IOV VFs` or
`Skipping PF <bdf> for VFIO passthrough: N active SR-IOV VFs`.

**Cause:** The PF has SR-IOV VFs enabled (`sriov_numvfs` > 0). A partitioned PF
cannot be passed through, so the driver does not advertise it for VFIO.

**Resolution:** Allocate the VFs instead, or remove them and restart the plugin
so discovery runs again:

```bash
cat /sys/bus/pci/devices/<bdf>/sriov_numvfs
echo 0 > /sys/bus/pci/devices/<bdf>/sriov_numvfs
```

If a claim for such a PF was already scheduled, Prepare fails with
`cannot passthrough PF <bdf>: N active VFs must be removed first`.

### GPU unavailable after VFIO allocation

**Symptom:** A claim for a compute GPU (`type=amdgpu`) stays Pending even
though the GPU is listed in the ResourceSlice, while the VFIO entry of the same
physical GPU (or vice versa) is allocated.

**Cause:** This is expected behavior. Dual-entry advertising creates both a
compute and a VFIO entry for each GPU that is not an SR-IOV VF. Both entries
consume the same capacity-1 `fn-<pci-addr>` counter, so the scheduler never
allocates the same physical GPU for compute and passthrough at once.

**Resolution:** The other entry becomes allocatable again when the claim is
released. No action is needed. To see which counter the entries share:

```bash
kubectl get resourceslices -o json | jq '.items[].spec.devices[]? | {name, consumesCounters}'
```

### VFIO device cannot be allocated — VF slots exhausted

**Symptom:** A ResourceClaim for a VFIO device stays Pending even though
VFIO devices appear in the ResourceSlice.

**Cause:** All `vf-slots` counters for the PF are consumed by existing
allocations. The scheduler cannot allocate more VFs (or the PF) until
slots are freed.

**Resolution:**
1. Check counter consumption: `kubectl get resourceslices -o yaml` and
   look for `sharedCounters` and `consumesCounters` entries.
2. Release existing VFIO claims to free slots.
3. If a PF is allocated (consuming all slots), no VFs can be allocated
   until the PF claim is released.

### Device stuck on vfio-pci after VM deletion

If `Unconfigure` fails during Unprepare, the device remains bound to `vfio-pci`.
Check the driver logs for errors:

```bash
kubectl logs <driver-pod> | grep -i "unconfigure\|unbind"
```

Manual recovery: unbind from vfio-pci and rebind to the original driver:

```bash
echo <pci-addr> > /sys/bus/pci/drivers/vfio-pci/unbind
echo <pci-addr> > /sys/bus/pci/drivers/amdgpu/bind
```
