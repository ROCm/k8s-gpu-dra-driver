#!/usr/bin/env bash

# Copyright (c) Advanced Micro Devices, Inc. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#

# techsupport-dump.sh - collect a tech-support archive for the AMD GPU DRA
# driver. Needs only kubectl (or oc) and a working kubeconfig (KUBECONFIG is
# honoured). Strictly best-effort: a failing command is recorded in
# errors.txt / SUMMARY.txt and never aborts the run.
#
# How node-level data is collected (decision, based on what the DaemonSet in
# helm-charts-k8s/templates/kubeletplugin.yaml actually grants):
#
#   The `plugin` container is privileged and mounts, at their host paths, the
#   kubelet plugins dir, the plugins_registry dir, the CDI dir, /dev, /sys and
#   /lib/modules. It is NOT hostPID, does not mount /var/log/journal, /run or
#   the host root, and its image (ubi-minimal) ships only libamd_smi.so, not
#   the amd-smi CLI. Therefore:
#
#     kubectl exec into plugin pod : plugin dir, registry dir and CDI spec
#                                    listings, CDI spec contents, lsmod
#                                    (kmod is installed), dmesg (privileged;
#                                    needs util-linux in the image).
#     node debug pod (chroot /host): kubelet journal (journalctl) and
#                                    amd-smi (host install; the image has no
#                                    CLI). Also used as a fallback for every
#                                    exec item that failed, e.g. when the
#                                    plugin pod is CrashLooping.
#
#   The debug pod (kubectl debug node/..., sysadmin profile) is the only
#   object this script creates in the cluster; it is deleted afterwards, also
#   on Ctrl-C. Everything else is get/describe/logs/exec.
#
# Secrets are never requested.

set -u
umask 077

VERSION="1"
KUBECTL_CMD="${KUBECTL:-kubectl}"
NAMESPACE=""
SELECTOR="app.kubernetes.io/component=kubeletplugin"
WEBHOOK_SELECTOR="app.kubernetes.io/component=webhook"
OUT_BASE="."
NODE_FILTER=""
SINCE="24h"
TAIL="10000"
DEBUG_IMAGE=""
DEBUG_TIMEOUT=180
CMD_TIMEOUT=120
NO_NODE_DEBUG=0
KUBELET_UNIT=""
DEFAULT_DEBUG_IMAGE="docker.io/busybox:1.36"
# Substrings identifying DRA-related kubelet journal lines.
JOURNAL_GREP='dra|resource\.k8s\.io|NodePrepareResources|NodeUnprepareResources|PrepareResources|UnprepareResources|plugin_manager|pluginmanager|plugins_registry|gpu\.amd\.com|ResourceClaim|cdi'

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]

Collect logs, manifests and node state for the AMD GPU DRA driver into a
timestamped directory and a .tgz archive. Best-effort and read-only (apart
from one temporary node debug pod per node).

Options:
  -n, --namespace NS     Namespace of the driver (default: auto-detect by label
                         across all namespaces)
  -l, --selector SEL     Label selector of the kubelet-plugin pods
                         (default: $SELECTOR)
  -o, --output-dir DIR   Where to create the output (default: current dir)
      --node NAME        Only collect node-level data for this node
                         (repeatable or comma separated; default: all nodes
                         running a plugin pod)
      --since DUR        Log/journal window, e.g. 30m, 6h (default: $SINCE)
      --tail N           Max log lines per container (default: $TAIL)
      --kubectl CMD      kubectl binary, e.g. "oc" or "kubectl --context foo"
                         (default: \$KUBECTL or kubectl)
      --debug-image IMG  Image for the node debug pod (default: the DaemonSet's
                         driver-init image, else $DEFAULT_DEBUG_IMAGE)
      --kubelet-unit UNIT  systemd unit for the kubelet journal (default:
                         kubelet; if absent on the host, the first existing
                         of k3s, k3s-agent, rke2-server, rke2-agent)
      --no-node-debug    Never create a node debug pod (journal and amd-smi
                         will then be missing)
      --timeout SECS     Per-command timeout (default: $CMD_TIMEOUT)
  -h, --help             Show this help

Output: <output-dir>/dra-techsupport-<timestamp>/ and .tgz next to it.
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    -n|--namespace)  NAMESPACE="${2:-}"; shift 2 ;;
    -l|--selector)   SELECTOR="${2:-}"; shift 2 ;;
    -o|--output-dir) OUT_BASE="${2:-}"; shift 2 ;;
    --node)          NODE_FILTER="${NODE_FILTER},${2:-}"; shift 2 ;;
    --since)         SINCE="${2:-}"; shift 2 ;;
    --tail)          TAIL="${2:-}"; shift 2 ;;
    --kubectl)       KUBECTL_CMD="${2:-}"; shift 2 ;;
    --debug-image)   DEBUG_IMAGE="${2:-}"; shift 2 ;;
    --kubelet-unit)  KUBELET_UNIT="${2:-}"; shift 2 ;;
    --no-node-debug) NO_NODE_DEBUG=1; shift ;;
    --timeout)       CMD_TIMEOUT="${2:-}"; shift 2 ;;
    -h|--help)       usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

# Values end up in remote shell snippets: validate strictly.
case "$SINCE" in ''|*[!0-9smh]*) echo "--since must look like 30m, 6h, 90s" >&2; exit 2 ;; esac
case "$SINCE" in *[smh]) ;; *) echo "--since must end in s, m or h" >&2; exit 2 ;; esac
case "$TAIL" in ''|*[!0-9]*) echo "--tail must be a number" >&2; exit 2 ;; esac
case "$CMD_TIMEOUT" in ''|*[!0-9]*) echo "--timeout must be a number" >&2; exit 2 ;; esac
if [ -n "$KUBELET_UNIT" ] && ! [[ "$KUBELET_UNIT" =~ ^[A-Za-z0-9_.@-]+$ ]]; then
  echo "invalid --kubelet-unit: $KUBELET_UNIT" >&2; exit 2
fi
if [ -n "$NAMESPACE" ] && ! [[ "$NAMESPACE" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]]; then
  echo "invalid namespace: $NAMESPACE" >&2; exit 2
fi

# shellcheck disable=SC2206  # intentional word splitting ("kubectl --context x")
K=($KUBECTL_CMD)
if ! command -v "${K[0]}" >/dev/null 2>&1; then
  echo "error: '${K[0]}' not found in PATH" >&2
  exit 1
fi
IS_OC=0
[ "$(basename "${K[0]}")" = "oc" ] && IS_OC=1

TS="$(date -u +%Y%m%dT%H%M%SZ)"
NAME="dra-techsupport-$TS"
mkdir -p "$OUT_BASE" || { echo "cannot create $OUT_BASE" >&2; exit 1; }
OUT="$(cd "$OUT_BASE" && pwd)/$NAME"
mkdir -p "$OUT"/{cluster,dra,nodes,pods} || exit 1
SUMMARY="$OUT/SUMMARY.txt"
ERRORS="$OUT/errors.txt"
: >"$ERRORS"
printf 'status\trc\tlabel\tfile\n' >"$OUT/.items.tsv"

HAVE_TIMEOUT=0
command -v timeout >/dev/null 2>&1 && HAVE_TIMEOUT=1

DEBUG_PODS=()   # "ns/name" of debug pods we created, for cleanup
cleanup_debug_pods() {
  local p
  for p in "${DEBUG_PODS[@]+"${DEBUG_PODS[@]}"}"; do
    "${K[@]}" delete pod -n "${p%%/*}" "${p#*/}" --now --wait=false >/dev/null 2>&1
  done
  DEBUG_PODS=()
}
trap 'cleanup_debug_pods' EXIT
trap 'echo "interrupted, cleaning up" >&2; cleanup_debug_pods; exit 130' INT TERM

log() { echo "[techsupport] $*" >&2; }

# run LABEL OUTFILE CMD...  : run CMD with stdout+stderr in OUTFILE, record the
# result, return CMD's exit code. SOFT=1 marks a failure as "n/a" (expected
# when e.g. a container has no previous instance) instead of an error.
SOFT=0
PENDING=()          # deferred exec failures: key<TAB>label<TAB>rc<TAB>file<TAB>first line
declare -A HOST_OK=()  # "node:section" -> 1 when the host collection succeeded
run() {
  local label="$1" out="$2" rc=0 status first
  shift 2
  mkdir -p "$(dirname "$out")"
  if [ "$HAVE_TIMEOUT" = 1 ]; then
    timeout "$CMD_TIMEOUT" "$@" >"$out" 2>&1 </dev/null || rc=$?
  else
    "$@" >"$out" 2>&1 </dev/null || rc=$?
  fi
  record "$label" "$out" "$rc"
  return "$rc"
}

# record LABEL OUTFILE RC
record() {
  local label="$1" out="$2" rc="$3" status first rel
  rel="${out#"$OUT"/}"
  if [ "$rc" != 0 ] && [ "${DEFER:-0}" = 1 ]; then
    # Exec attempt that may be superseded by host collection: decided later
    # in resolve_pending.
    first="$(head -n 1 "$out" 2>/dev/null | cut -c1-200)"
    PENDING+=("$DEFKEY"$'\t'"$label"$'\t'"$rc"$'\t'"$rel"$'\t'"$first")
    return
  fi
  if [ "$rc" = 0 ]; then
    status=ok
  elif [ "$SOFT" = 1 ]; then
    status=n/a
  else
    status=FAIL
    first="$(head -n 1 "$out" 2>/dev/null | cut -c1-200)"
    printf '%s (rc=%s): %s\n' "$label" "$rc" "${first:-no output}" >>"$ERRORS"
  fi
  printf '%s\t%s\t%s\t%s\n' "$status" "$rc" "$label" "$rel" >>"$OUT/.items.tsv"
}

# Quote a value for safe embedding in a single-quoted remote sh snippet.
shq() { printf "'%s'" "${1//\'/\'\\\'\'}"; }

kget() { # kget LABEL OUTFILE ARGS... : kubectl get ... (stdout+stderr to file)
  local label="$1" out="$2"
  shift 2
  run "$label" "$out" "${K[@]}" "$@"
}

#-----------------------------------------------------------------------------
# Cluster
#-----------------------------------------------------------------------------
log "output: $OUT"
kget "kubernetes version"        "$OUT/cluster/version.yaml"        version -o yaml
kget "nodes (wide)"              "$OUT/cluster/nodes-wide.txt"      get nodes -o wide
kget "api-resources resource.k8s.io" "$OUT/cluster/api-resources-dra.txt" api-resources --api-group=resource.k8s.io -o wide
kget "api-versions"              "$OUT/cluster/api-versions.txt"    api-versions
kget "events (all namespaces)"   "$OUT/cluster/events-all.txt"      get events -A --sort-by=.lastTimestamp -o wide

#-----------------------------------------------------------------------------
# DRA resources (CRD kinds / API versions may be absent: failure is recorded,
# not fatal)
#-----------------------------------------------------------------------------
for kind in resourceslices deviceclasses resourceclaims resourceclaimtemplates; do
  kget "$kind (yaml)" "$OUT/dra/$kind.yaml" get "$kind.resource.k8s.io" -A -o yaml
  kget "$kind (wide)" "$OUT/dra/$kind.txt"  get "$kind.resource.k8s.io" -A -o wide
done
# DeviceClass/ResourceSlice are cluster-scoped; -A is accepted and ignored.

#-----------------------------------------------------------------------------
# Locate the driver namespace and pods
#-----------------------------------------------------------------------------
if [ -z "$NAMESPACE" ]; then
  nss="$("${K[@]}" get pods -A -l "$SELECTOR" -o jsonpath='{range .items[*]}{.metadata.namespace}{"\n"}{end}' 2>"$OUT/.detect.err" | sort -u)"
  if [ -z "$nss" ]; then
    printf 'namespace auto-detect (selector %s): no pods found. %s\n' "$SELECTOR" "$(head -n 1 "$OUT/.detect.err")" >>"$ERRORS"
    printf 'FAIL\t1\tnamespace auto-detect\t-\n' >>"$OUT/.items.tsv"
    log "could not find kubelet-plugin pods; use --namespace/--selector. Collecting cluster-level data only."
  else
    NAMESPACE="$(printf '%s\n' "$nss" | head -n 1)"
    if [ "$(printf '%s\n' "$nss" | wc -l)" -gt 1 ]; then
      log "plugin pods found in several namespaces ($(printf '%s' "$nss" | tr '\n' ' ')); using $NAMESPACE (override with --namespace)"
      printf 'multiple namespaces matched (%s); used %s\n' "$(printf '%s' "$nss" | tr '\n' ' ')" "$NAMESPACE" >>"$ERRORS"
    fi
  fi
  rm -f "$OUT/.detect.err"
fi

PLUGIN_PODS=()    # pod names
PLUGIN_NODES=()   # parallel: node of each pod
WEBHOOK_PODS=()
if [ -n "$NAMESPACE" ]; then
  log "namespace: $NAMESPACE"
  # Plugin pods: "pod node" pairs.
  while read -r p n; do
    [ -n "$p" ] || continue
    PLUGIN_PODS+=("$p"); PLUGIN_NODES+=("$n")
  done < <("${K[@]}" get pods -n "$NAMESPACE" -l "$SELECTOR" -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.nodeName}{"\n"}{end}' 2>/dev/null)
  while read -r p; do
    [ -n "$p" ] && WEBHOOK_PODS+=("$p")
  done < <("${K[@]}" get pods -n "$NAMESPACE" -l "$WEBHOOK_SELECTOR" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null)

  kget "driver pods (wide)"    "$OUT/dra/driver-pods.txt"        get pods -n "$NAMESPACE" -o wide
  kget "plugin daemonset yaml" "$OUT/dra/plugin-daemonset.yaml"  get daemonset -n "$NAMESPACE" -l "$SELECTOR" -o yaml
  kget "plugin daemonset describe" "$OUT/dra/plugin-daemonset-describe.txt" describe daemonset -n "$NAMESPACE" -l "$SELECTOR"
  kget "events in $NAMESPACE"  "$OUT/dra/events-$NAMESPACE.txt"  get events -n "$NAMESPACE" --sort-by=.lastTimestamp -o wide
  # Webhook is a separate, optional Deployment (webhook.enabled=false by default).
  kget "webhook deployment yaml"   "$OUT/dra/webhook-deployment.yaml" get deployment -n "$NAMESPACE" -l "$WEBHOOK_SELECTOR" -o yaml
  kget "webhook configuration yaml" "$OUT/dra/webhook-configuration.yaml" get validatingwebhookconfiguration -l "$WEBHOOK_SELECTOR" -o yaml

  # go-template: valueFrom env entries print their source, never a value.
  POD_TMPL='{{range .spec.initContainers}}init {{.name}}: image={{.image}}{{"\n"}}{{end}}{{range .spec.containers}}container {{.name}}: image={{.image}} command={{if .command}}{{.command}}{{else}}[]{{end}} args={{if .args}}{{.args}}{{else}}[]{{end}}{{"\n"}}{{range .env}}  env {{.name}}={{if .valueFrom}}{{if .valueFrom.fieldRef}}<fieldRef: {{.valueFrom.fieldRef.fieldPath}}>{{else if .valueFrom.resourceFieldRef}}<resourceFieldRef: {{.valueFrom.resourceFieldRef.resource}}>{{else if .valueFrom.secretKeyRef}}<secretKeyRef: {{.valueFrom.secretKeyRef.name}}/{{.valueFrom.secretKeyRef.key}}>{{else if .valueFrom.configMapKeyRef}}<configMapKeyRef: {{.valueFrom.configMapKeyRef.name}}/{{.valueFrom.configMapKeyRef.key}}>{{else}}<valueFrom: other>{{end}}{{else}}{{.value}}{{end}}{{"\n"}}{{end}}{{end}}{{range .status.containerStatuses}}status {{.name}}: imageID={{.imageID}} ready={{.ready}} restarts={{.restartCount}}{{"\n"}}{{end}}'
  # Driver config in use: image, command, args, env (feature gates, paths).
  # The chart passes feature gates only via the FEATURE_GATES env var of the plugin container.
  # Env is read from the pod spec only, never from Secrets.
  {
    echo "# image / command / args / env as seen in the running plugin pods"
    for i in "${!PLUGIN_PODS[@]}"; do
      p="${PLUGIN_PODS[$i]}"; fg=""
      echo "== pod $p (node ${PLUGIN_NODES[$i]})"
      "${K[@]}" get pod -n "$NAMESPACE" "$p" -o go-template="$POD_TMPL" 2>&1
      fg="$("${K[@]}" get pod -n "$NAMESPACE" "$p" -o jsonpath='{.spec.containers[?(@.name=="plugin")].env[?(@.name=="FEATURE_GATES")].value}' 2>/dev/null)"
      if [ -n "$fg" ]; then echo "feature gates (FEATURE_GATES env): $fg"; else echo "feature gates: (none set, defaults)"; fi
    done
    echo "== daemonset default container images"
    "${K[@]}" get daemonset -n "$NAMESPACE" -l "$SELECTOR" -o jsonpath='{range .items[*]}{range .spec.template.spec.initContainers[*]}init {.name}: {.image}{"\n"}{end}{range .spec.template.spec.containers[*]}{.name}: {.image}{"\n"}{end}{end}' 2>&1
  } >"$OUT/dra/plugin-config-summary.txt"
  record "plugin config summary (image/args/env/feature gates)" "$OUT/dra/plugin-config-summary.txt" 0

  # Per-pod data (plugin and webhook pods).
  collect_pod() { # collect_pod POD
    local p="$1" d="$OUT/pods/$1" cs c
    kget "pod $p yaml"     "$d/pod.yaml"      get pod -n "$NAMESPACE" "$p" -o yaml
    kget "pod $p describe" "$d/describe.txt"  describe pod -n "$NAMESPACE" "$p"
    kget "pod $p events"   "$d/events.txt"    get events -n "$NAMESPACE" --field-selector "involvedObject.name=$p" --sort-by=.lastTimestamp -o wide
    # init containers first, then regular containers
    cs="$("${K[@]}" get pod -n "$NAMESPACE" "$p" -o jsonpath='{range .spec.initContainers[*]}{.name}{"\n"}{end}{range .spec.containers[*]}{.name}{"\n"}{end}' 2>/dev/null)"
    for c in $cs; do
      kget "pod $p logs ($c)" "$d/logs/$c.log" logs -n "$NAMESPACE" "$p" -c "$c" --tail="$TAIL" --since="$SINCE" --timestamps
      # Previous instance: absent unless the container restarted (CrashLoop).
      SOFT=1 kget "pod $p previous logs ($c)" "$d/logs/$c.previous.log" logs -n "$NAMESPACE" "$p" -c "$c" --previous --tail="$TAIL" --timestamps
    done
  }
  for p in "${PLUGIN_PODS[@]+"${PLUGIN_PODS[@]}"}" "${WEBHOOK_PODS[@]+"${WEBHOOK_PODS[@]}"}"; do
    collect_pod "$p"
  done
fi

#-----------------------------------------------------------------------------
# Nodes
#-----------------------------------------------------------------------------
want_node() { # honour --node filter
  [ -z "$NODE_FILTER" ] && return 0
  case ",$NODE_FILTER," in *",$1,"*) return 0 ;; esac
  return 1
}

# Image for the node debug pod: reuse the already-pulled driver-init image.
if [ -z "$DEBUG_IMAGE" ] && [ -n "$NAMESPACE" ]; then
  DEBUG_IMAGE="$("${K[@]}" get daemonset -n "$NAMESPACE" -l "$SELECTOR" -o jsonpath='{.items[0].spec.template.spec.initContainers[?(@.name=="driver-init")].image}' 2>/dev/null)"
fi
[ -n "$DEBUG_IMAGE" ] || DEBUG_IMAGE="$DEFAULT_DEBUG_IMAGE"

# node_debug NODE OUTFILE PAYLOAD : run PAYLOAD (sh) chrooted into the host
# through a temporary debug pod; stdout/stderr land in OUTFILE.
node_debug() {
  local node="$1" out="$2" payload="$3" created pod phase i rc=0 prof="--profile=sysadmin"
  mkdir -p "$(dirname "$out")"
  if [ "$IS_OC" = 1 ]; then
    # oc debug streams output and removes its pod itself.
    if [ "$HAVE_TIMEOUT" = 1 ]; then
      timeout "$DEBUG_TIMEOUT" "${K[@]}" debug "node/$node" -- chroot /host sh -c "$payload" >"$out" 2>&1 </dev/null || rc=$?
    else
      "${K[@]}" debug "node/$node" -- chroot /host sh -c "$payload" >"$out" 2>&1 </dev/null || rc=$?
    fi
    return "$rc"
  fi
  for _ in 1 2; do
    created="$("${K[@]}" debug "node/$node" -n "$NAMESPACE" --image="$DEBUG_IMAGE" $prof -- chroot /host sh -c "$payload" 2>&1 </dev/null)"
    pod="$(printf '%s\n' "$created" | grep -o 'node-debugger-[A-Za-z0-9.-]*' | head -n 1)"
    [ -n "$pod" ] && break
    # Older kubectl without --profile: retry once without it.
    if [ -n "$prof" ] && printf '%s' "$created" | grep -qi 'unknown flag'; then
      prof=""
      continue
    fi
    printf '%s\n' "$created" >"$out"
    return 1
  done
  [ -n "$pod" ] || { printf '%s\n' "$created" >"$out"; return 1; }
  DEBUG_PODS+=("$NAMESPACE/$pod")
  phase=""
  for ((i = 0; i < DEBUG_TIMEOUT; i += 2)); do
    phase="$("${K[@]}" get pod -n "$NAMESPACE" "$pod" -o jsonpath='{.status.phase}' 2>/dev/null)"
    case "$phase" in Succeeded|Failed) break ;; esac
    sleep 2
  done
  "${K[@]}" logs -n "$NAMESPACE" "$pod" >"$out" 2>&1 || rc=$?
  if [ "$phase" != Succeeded ] && [ "$phase" != Failed ]; then
    echo "[techsupport] debug pod $pod did not finish within ${DEBUG_TIMEOUT}s (phase=${phase:-unknown})" >>"$out"
    rc=1
  fi
  "${K[@]}" delete pod -n "$NAMESPACE" "$pod" --now --wait=false >/dev/null 2>&1 && unset 'DEBUG_PODS[${#DEBUG_PODS[@]}-1]'
  return "$rc"
}

# split_sections FILE DIR : split "@@@BEGIN name" / "@@@END name rc=N" marked
# output into DIR/name.txt and record each section.
split_sections() {
  local raw="$1" dir="$2" line name rc
  awk -v dir="$dir" '
    /^@@@BEGIN / { f = dir "/" $2 ".txt"; printf "" > f; next }
    /^@@@END /   { if (f != "") close(f); f = ""; next }
    f != ""      { print >> f }
  ' "$raw"
  while read -r line; do
    name="$(printf '%s' "$line" | awk '{print $2}')"
    rc="$(printf '%s' "$line" | sed -n 's/.*rc=\([0-9]*\).*/\1/p')"
    record "node $NODE_CUR: $name (host)" "$dir/$name.txt" "${rc:-1}"
    [ "${rc:-1}" = 0 ] && HOST_OK["$NODE_CUR:$name"]=1
  done < <(grep '^@@@END ' "$raw")
}

# host_section NAME CMD : payload fragment running CMD on the host.
host_section() {
  printf '{ echo "@@@BEGIN %s"; ( %s ) 2>&1; echo "@@@END %s rc=$?"; }; ' "$1" "$2" "$1"
}

NODE_CUR=""
collect_node_inner() { # collect_node_inner NODE PODNAME
  local node="$1" pod="$2" d="$OUT/nodes/$1" regdir plugdir cdidir need="" payload raw
  NODE_CUR="$node"
  log "node $node (plugin pod ${pod:-none})"
  kget "node $node yaml"     "$d/node.yaml"      get node "$node" -o yaml
  kget "node $node describe" "$d/describe.txt"   describe node "$node"
  kget "node $node events"   "$d/events.txt"     get events -A --field-selector "involvedObject.kind=Node,involvedObject.name=$node" --sort-by=.lastTimestamp -o wide

  regdir=/var/lib/kubelet/plugins_registry; plugdir=/var/lib/kubelet/plugins; cdidir=/var/run/cdi
  if [ -n "$pod" ]; then
    local v
    for v in "KUBELET_REGISTRAR_DIRECTORY_PATH regdir" "KUBELET_PLUGINS_DIRECTORY_PATH plugdir" "CDI_ROOT cdidir"; do
      local val
      val="$("${K[@]}" get pod -n "$NAMESPACE" "$pod" -o jsonpath="{.spec.containers[?(@.name==\"plugin\")].env[?(@.name==\"${v%% *}\")].value}" 2>/dev/null)"
      [ -n "$val" ] && printf -v "${v##* }" '%s' "$val"
    done
  fi

  # 1) exec into the plugin container (mounts: registry, plugins, CDI, /sys, /lib/modules).
  local EX=("${K[@]}" exec -n "$NAMESPACE" "$pod" -c plugin --)
  if [ -n "$pod" ]; then
    DEFER=1 DEFKEY="$node:plugin-registry-dir" run "node $node: registry dir ($regdir)" "$d/plugin-registry-dir.txt" "${EX[@]}" ls -laR "$regdir" || need="$need registry"
    DEFER=1 DEFKEY="$node:plugins-dir" run "node $node: plugins dir ($plugdir)" "$d/plugins-dir.txt"          "${EX[@]}" ls -laR "$plugdir" || need="$need plugins"
    DEFER=1 DEFKEY="$node:cdi-specs" run "node $node: CDI dir ($cdidir)"      "$d/cdi-specs.txt" "${EX[@]}" sh -c 'ls -la "$1"; for f in "$1"/*; do [ -f "$f" ] && { echo "=== $f"; cat "$f"; }; done' sh "$cdidir" || need="$need cdi"
    DEFER=1 DEFKEY="$node:lsmod" run "node $node: lsmod"  "$d/lsmod.txt" "${EX[@]}" lsmod || need="$need lsmod"
    # The plugin image has no dmesg binary: when a debug pod is allowed,
    # collect it on the host directly; exec is only the --no-node-debug path.
    if [ "$NO_NODE_DEBUG" != 1 ] && [ -n "$NAMESPACE" ]; then
      need="$need dmesg"
    else
      DEFER=1 DEFKEY="$node:dmesg" run "node $node: dmesg"  "$d/dmesg.txt" "${EX[@]}" dmesg || need="$need dmesg"
    fi
  else
    need=" registry plugins cdi lsmod dmesg"
  fi

  # 2) node debug pod: journal + amd-smi always; exec failures as fallback.
  if [ "$NO_NODE_DEBUG" = 1 ]; then
    printf 'FAIL\t0\tnode %s: kubelet journal, amd-smi\t(skipped: --no-node-debug)\n' "$node" >>"$OUT/.items.tsv"
    printf 'node %s: journal/amd-smi skipped (--no-node-debug)\n' "$node" >>"$ERRORS"
    return
  fi
  if [ -z "$NAMESPACE" ]; then
    printf 'node %s: no namespace known, cannot start debug pod\n' "$node" >>"$ERRORS"
    return
  fi
  # Everything below runs on the host through the chroot and is read-only:
  # no temp files, no writes (output is streamed back via the pod log).
  local journal_cmd amdsmi_cmd
  journal_cmd="$(cat <<'EOS'
command -v journalctl >/dev/null 2>&1 || { echo "journalctl not found on host"; exit 127; }
u=@UNIT@
note=""
if [ -z "$u" ]; then
  for c in kubelet k3s k3s-agent rke2-server rke2-agent; do
    if systemctl list-unit-files "$c.service" 2>/dev/null | grep -q "^$c\.service" || [ -e "/etc/systemd/system/$c.service" ] || [ -e "/usr/lib/systemd/system/$c.service" ] || [ -e "/lib/systemd/system/$c.service" ]; then u=$c; break; fi
  done
  [ -n "$u" ] || { u=kubelet; note=" (none of kubelet k3s k3s-agent rke2-server rke2-agent found; defaulted)"; }
fi
echo "# kubelet unit: $u$note"
( journalctl -u "$u" --no-pager --since @SINCE@ 2>&1; echo "@@JRC=$?" ) | grep -Ei -e @PAT@ -e '^@@JRC=' | tail -n 50000 | awk '/^@@JRC=/{rc=substr($0,7)+0;next}{print}END{if(rc!=0)print "journalctl exited with status " rc; exit rc}'
EOS
)"
  journal_cmd="${journal_cmd//@UNIT@/$(shq "$KUBELET_UNIT")}"
  journal_cmd="${journal_cmd//@SINCE@/$(shq "-$SINCE")}"
  journal_cmd="${journal_cmd//@PAT@/$(shq "$JOURNAL_GREP")}"
  amdsmi_cmd="$(cat <<'EOS'
command -v amd-smi >/dev/null 2>&1 || { echo "amd-smi not found on host. Checked PATH=$PATH (includes /usr/bin) and /opt/rocm/bin /opt/rocm-*/bin /opt/rocm/core-*/bin"; exit 127; }
echo "# $(command -v amd-smi)"
amd-smi @ARGS@
EOS
)"
  payload='PATH="$PATH:/usr/bin:/usr/sbin:/sbin:/usr/local/bin"; for d in /opt/rocm/bin /opt/rocm-*/bin /opt/rocm/core-*/bin; do [ -d "$d" ] && PATH="$PATH:$d"; done; export PATH; '
  payload+="$(host_section kubelet-journal-dra "$journal_cmd")"
  payload+="$(host_section amd-smi-list "${amdsmi_cmd//@ARGS@/list}")"
  payload+="$(host_section amd-smi-partition "${amdsmi_cmd//@ARGS@/partition}")"
  case "$need" in *registry*) payload+="$(host_section plugin-registry-dir "ls -laR $(shq "$regdir")")" ;; esac
  case "$need" in *plugins*)  payload+="$(host_section plugins-dir "ls -laR $(shq "$plugdir")")" ;; esac
  case "$need" in *cdi*)      payload+="$(host_section cdi-specs "ls -la $(shq "$cdidir"); for f in $(shq "$cdidir")/*; do [ -f \"\$f\" ] && { echo \"=== \$f\"; cat \"\$f\"; }; done")" ;; esac
  case "$need" in *lsmod*)    payload+="$(host_section lsmod "lsmod")" ;; esac
  case "$need" in *dmesg*)    payload+="$(host_section dmesg "dmesg")" ;; esac

  raw="$d/.debug-raw.txt"
  if node_debug "$node" "$raw" "$payload"; then :; else
    printf 'node %s: debug pod run returned non-zero (see nodes/%s/debug-raw.txt)\n' "$node" "$node" >>"$ERRORS"
  fi
  split_sections "$raw" "$d"
  mv "$raw" "$d/debug-raw.txt"
  # Sections that exec already satisfied are not duplicated; fallback files
  # simply overwrite the failed exec output with the host-side result.
}

# resolve_pending: an exec attempt whose host fallback succeeded is n/a
# (superseded); otherwise it is a real failure.
resolve_pending() {
  local e key label rc rel first
  for e in "${PENDING[@]+"${PENDING[@]}"}"; do
    IFS=$'\t' read -r key label rc rel first <<<"$e"
    if [ -n "${HOST_OK[$key]+x}" ]; then
      printf 'n/a\t%s\t%s\t%s (superseded by host collection)\n' "$rc" "$label" "$rel" >>"$OUT/.items.tsv"
    else
      printf '%s (rc=%s): %s\n' "$label" "$rc" "${first:-no output}" >>"$ERRORS"
      printf 'FAIL\t%s\t%s\t%s\n' "$rc" "$label" "$rel" >>"$OUT/.items.tsv"
    fi
  done
  PENDING=()
}
collect_node() { collect_node_inner "$@"; resolve_pending; }

declare -A SEEN=()
for i in "${!PLUGIN_NODES[@]}"; do
  n="${PLUGIN_NODES[$i]}"
  [ -n "$n" ] || continue
  want_node "$n" || continue
  [ -n "${SEEN[$n]+x}" ] && continue
  SEEN[$n]=1
  collect_node "$n" "${PLUGIN_PODS[$i]}"
done
if [ "${#SEEN[@]}" -eq 0 ] && [ -n "$NODE_FILTER" ]; then
  echo "no plugin pod on requested node(s): $NODE_FILTER" >>"$ERRORS"
fi

#-----------------------------------------------------------------------------
# Summary + archive
#-----------------------------------------------------------------------------
NFAIL="$(grep -c '^FAIL' "$OUT/.items.tsv")"
{
  echo "AMD GPU DRA driver tech-support dump (techsupport-dump.sh v$VERSION)"
  echo "collected (UTC): $TS"
  echo "kubectl:         $KUBECTL_CMD"
  echo "namespace:       ${NAMESPACE:-<not found>}"
  echo "selector:        $SELECTOR"
  echo "nodes:           ${!SEEN[*]}"
  echo "log window:      since=$SINCE tail=$TAIL"
  echo "debug image:     $DEBUG_IMAGE"
  echo
  echo "ok:   $(grep -c '^ok' "$OUT/.items.tsv")"
  echo "n/a:  $(grep -c '^n/a' "$OUT/.items.tsv") (expected absences, e.g. no previous container logs)"
  if [ "$NFAIL" -gt 0 ]; then echo "FAIL: $NFAIL (details in errors.txt)"; else echo "FAIL: 0"; fi
  echo
  column -t -s "$(printf '\t')" "$OUT/.items.tsv" 2>/dev/null || cat "$OUT/.items.tsv"
} >"$SUMMARY"
rm -f "$OUT/.items.tsv"
[ -s "$ERRORS" ] || echo "no errors" >"$ERRORS"

ARCHIVE="$OUT.tgz"
if tar -czf "$ARCHIVE" -C "$(dirname "$OUT")" "$NAME" 2>"$OUT.tar.err"; then
  rm -f "$OUT.tar.err"
  if [ "$NFAIL" -gt 0 ]; then log "failures: $NFAIL (see errors.txt)"; else log "no failures"; fi
  echo "$ARCHIVE"
else
  echo "error: failed to create archive: $(cat "$OUT.tar.err")" >&2
  echo "directory left at: $OUT" >&2
  exit 1
fi
exit 0
