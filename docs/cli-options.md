# Command-Line Options

This document describes the command-line flags accepted by the
gpu-kubeletplugin binary shipped with the AMD GPU DRA driver.

## gpu-kubeletplugin

The kubelet DRA plugin binary that discovers AMD GPUs and serves resource
allocation requests.

### Driver flags

| Flag | Type | Default | Env Var | Description |
|------|------|---------|---------|-------------|
| `--node-name` | string | *(required)* | `NODE_NAME` | The name of the Kubernetes node this instance runs on. Auto-populated via the downward API (`spec.nodeName`) in the Helm chart; does not need to be set manually. |
| `--cdi-root` | string | `/etc/cdi` | `CDI_ROOT` | Absolute path to the directory where CDI spec files will be generated. |
| `--kubelet-registrar-directory-path` | string | `/var/lib/kubelet/plugins_registry` | `KUBELET_REGISTRAR_DIRECTORY_PATH` | Absolute path to the directory where kubelet stores plugin registrations. |
| `--kubelet-plugins-directory-path` | string | `/var/lib/kubelet/plugins` | `KUBELET_PLUGINS_DIRECTORY_PATH` | Absolute path to the directory where kubelet stores plugin data. |
| `--healthcheck-port` | int | `-1` | `HEALTHCHECK_PORT` | Port for the gRPC healthcheck service. A positive value uses that port, `0` allocates a random port, and a negative value disables the service. |

### Kubernetes client flags

| Flag | Type | Default | Env Var | Description |
|------|------|---------|---------|-------------|
| `--kubeconfig` | string | *(empty — uses in-cluster config)* | `KUBECONFIG` | Absolute path to a kubeconfig file. Required when running the driver out of cluster. |
| `--kube-api-qps` | float | `5` | `KUBE_API_QPS` | QPS to use while communicating with the Kubernetes API server. |
| `--kube-api-burst` | int | `10` | `KUBE_API_BURST` | Burst to use while communicating with the Kubernetes API server. |

### Logging flags

| Flag | Type | Default | Env Var | Description |
|------|------|---------|---------|-------------|
| `-v` | int | `0` | `V` | Log level verbosity. Higher values produce more output. |
| `--logging-format` | string | `text` | `LOGGING_FORMAT` | Log output format. Permitted formats: `text`, `json`. |
| `--log-flush-frequency` | duration | `5s` | `LOG_FLUSH_FREQUENCY` | Maximum number of seconds between log flushes. |
| `--vmodule` | string | *(empty)* | `VMODULE` | Comma-separated list of `pattern=N` settings for file-filtered logging (text format only). |

## Feature Gates

The driver supports Kubernetes-style feature gates via the `--feature-gates`
flag (or the `FEATURE_GATES` environment variable), a comma-separated list of
`Name=true|false` pairs. The single flag controls both the driver's own gates
and the standard Kubernetes logging gates (e.g. `ContextualLogging`). Unknown
names cause the plugin to fail at startup.

Gates are set via Helm:

```yaml
featureGates:
  ExampleFeature: true
```

or `helm ... --set featureGates.ExampleFeature=true`.

### Driver feature gates

| Gate | Default | Stage | Description |
|------|---------|-------|-------------|
| `VFIOPassthrough` | `false` | Alpha | Enables VFIO passthrough support. Discovers GIM SR-IOV VFs, binds to `vfio-pci` on demand during Prepare, generates CDI specs for `/dev/vfio/*` device nodes. Required for VM passthrough via KubeVirt. |
| `AutoPartition` | `false` | Alpha | Enable auto-partition mode. When enabled, the driver advertises all possible compute+memory partition configurations as virtual devices and dynamically partitions GPUs on demand via AMD SMI when a ResourceClaim is prepared. Requires Kubernetes 1.36+ with DRA beta features. GPUs that do not support partitioning are unaffected. |
| `WholeGPUSharing` | `false` | Alpha | Lets several ResourceClaims share one full GPU by memory. Full GPUs are published with `allowMultipleAllocations`, and a claim can request part of the `memory` capacity (`capacity.requests.memory`, in steps of 256Mi). A claim that requests no memory still gets the GPU to itself. The scheduler counts memory; nothing caps what a container uses. Requires Kubernetes 1.36+ (`DRAConsumableCapacity`). Partitions are unaffected. See [Sharing a full GPU by memory](driver-attributes.md#sharing-a-full-gpu-by-memory). |
| `DRAListTypeAttributes` | `false` | Alpha | Publishes list-valued DRA attributes, including the standard `resource.kubernetes.io/numaNode` list. Enable Kubernetes' same-named feature gate in the apiserver and scheduler before enabling this driver gate. |
