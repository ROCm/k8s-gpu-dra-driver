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
# driver. Needs only bash >= 3.2 (the macOS default works) and kubectl (or oc)
# with a working kubeconfig (KUBECONFIG is honoured). Strictly best-effort: a
# failing command is recorded in errors.txt / SUMMARY.txt and never aborts the
# run.
#
# How node-level data is collected (decision, based on what the DaemonSet in
# helm-charts-k8s/templates/kubeletplugin.yaml actually grants):
#
#   The `plugin` container is privileged and mounts, at their host paths, the
#   kubelet plugins dir, the plugins_registry dir, the CDI dir, /dev, /sys and
#   /lib/modules. It is NOT hostPID, does not mount /var/log/journal, /run or
#   the host root, and its image (ubi-minimal) ships only libamd_smi.so, not
#   the amd-smi CLI and not dmesg. Therefore:
#
#     kubectl exec into plugin pod : plugin dir, registry dir and CDI spec
#                                    listings, CDI spec contents, the plugin
#                                    checkpoint.json, lsmod (kmod is
#                                    installed).
#     node debug pod (chroot /host): kubelet journal (journalctl), amd-smi
#                                    (host install; the image has no CLI) and
#                                    dmesg (the image has none). Also used as
#                                    a fallback for every exec item that
#                                    failed, e.g. when the plugin pod is
#                                    CrashLooping, and for nodes that run no
#                                    plugin pod. With --no-node-debug none of
#                                    these is collected, except that dmesg is
#                                    still attempted via exec (and is
#                                    expected to fail on the stock image).
#
#   The debug pod (kubectl debug node/..., sysadmin profile) is the only
#   object this script creates in the cluster; it is deleted afterwards, also
#   on Ctrl-C. Everything else is get/describe/logs/exec. Nothing is written
#   on the node.
#
# Secrets are never requested.

case "${BASH_VERSION:-}" in
  ''|[012].*|3.[01].*)
    echo "techsupport-dump.sh needs bash 3.2 or newer (found: ${BASH_VERSION:-not bash})" >&2
    exit 1 ;;
esac

set -u
umask 077

VERSION="2"
KUBECTL_CMD="${KUBECTL:-kubectl}"
NAMESPACE=""
# Default selectors: the chart's name label plus the component label (the
# component label alone is also used by other charts).
SELECTOR="app.kubernetes.io/name=k8s-gpu-dra-driver,app.kubernetes.io/component=kubeletplugin"
SELECTOR_GIVEN=0
WEBHOOK_SELECTOR="app.kubernetes.io/name=k8s-gpu-dra-driver,app.kubernetes.io/component=webhook"
OUT_BASE="."
NODE_FILTER=""
SINCE="24h"
TAIL="10000"
JOURNAL_LINES="20000"
DEBUG_IMAGE=""
DEBUG_IMAGE_GIVEN=0
DEBUG_TIMEOUT=180
CMD_TIMEOUT=120
NO_NODE_DEBUG=0
KUBELET_UNIT=""
DEFAULT_DEBUG_IMAGE="docker.io/busybox:1.36"
CKPT_MAX_BYTES=1048576
# Substrings identifying DRA-related kubelet journal lines.
JOURNAL_GREP='dra|resource\.k8s\.io|NodePrepareResources|NodeUnprepareResources|PrepareResources|UnprepareResources|plugin_manager|pluginmanager|plugins_registry|gpu\.amd\.com|ResourceClaim|cdi'

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]

Collect logs, manifests and node state for the AMD GPU DRA driver into a
timestamped directory and a .tgz archive. Best-effort and read-only (apart
from one temporary node debug pod per node). Needs bash >= 3.2 and kubectl.

Options:
  -n, --namespace NS     Namespace of the driver (default: auto-detect by label
                         across all namespaces)
  -l, --selector SEL     Label selector of the kubelet-plugin pods
                         (default: $SELECTOR).
                         The webhook selector is derived from it by replacing
                         "kubeletplugin" with "webhook" (needed e.g. when the
                         chart uses nameOverride).
  -o, --output-dir DIR   Where to create the output (default: current dir)
      --node NAME        Only collect node-level data for this node
                         (repeatable or comma separated; default: all nodes
                         running a plugin pod). A node without a plugin pod is
                         collected through the debug pod using default paths.
      --since DUR        Log/journal window, e.g. 30m, 6h (default: $SINCE)
      --tail N           Max log lines per container (default: $TAIL)
      --journal-lines N  Max kubelet journal lines per node (default:
                         $JOURNAL_LINES)
      --kubectl CMD      kubectl binary, e.g. "oc" or "kubectl --context foo"
                         (default: \$KUBECTL or kubectl)
      --debug-image IMG  Image for the node debug pod (default: the DaemonSet's
                         driver-init image, else $DEFAULT_DEBUG_IMAGE).
                         Not applied with oc.
      --debug-timeout SECS  Wait for the debug pod to finish (default: $DEBUG_TIMEOUT)
      --kubelet-unit UNIT  systemd unit for the kubelet journal (default:
                         kubelet; if absent on the host, the first existing
                         of k3s, k3s-agent, rke2-server, rke2-agent)
      --no-node-debug    Never create a node debug pod (kubelet journal,
                         amd-smi and dmesg will then be missing)
      --timeout SECS     Per-command timeout (default: $CMD_TIMEOUT)
  -h, --help             Show this help

Output: <output-dir>/dra-techsupport-<timestamp>/ and .tgz next to it.
EOF
}

# need_value OPTION ARGC : every option taking a value must be followed by one.
need_value() {
  if [ "$2" -lt 2 ]; then
    echo "$1 needs a value" >&2
    exit 2
  fi
}

while [ $# -gt 0 ]; do
  case "$1" in
    -n|--namespace)  need_value "$1" $#; NAMESPACE="$2"; shift 2 ;;
    -l|--selector)   need_value "$1" $#; SELECTOR="$2"; SELECTOR_GIVEN=1; shift 2 ;;
    -o|--output-dir) need_value "$1" $#; OUT_BASE="$2"; shift 2 ;;
    --node)          need_value "$1" $#; NODE_FILTER="${NODE_FILTER},$2"; shift 2 ;;
    --since)         need_value "$1" $#; SINCE="$2"; shift 2 ;;
    --tail)          need_value "$1" $#; TAIL="$2"; shift 2 ;;
    --journal-lines) need_value "$1" $#; JOURNAL_LINES="$2"; shift 2 ;;
    --kubectl)       need_value "$1" $#; KUBECTL_CMD="$2"; shift 2 ;;
    --debug-image)   need_value "$1" $#; DEBUG_IMAGE="$2"; DEBUG_IMAGE_GIVEN=1; shift 2 ;;
    --debug-timeout) need_value "$1" $#; DEBUG_TIMEOUT="$2"; shift 2 ;;
    --kubelet-unit)  need_value "$1" $#; KUBELET_UNIT="$2"; shift 2 ;;
    --no-node-debug) NO_NODE_DEBUG=1; shift ;;
    --timeout)       need_value "$1" $#; CMD_TIMEOUT="$2"; shift 2 ;;
    -h|--help)       usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

# Values end up in remote shell snippets: validate strictly.
case "$SINCE" in ''|*[!0-9smh]*) echo "--since must look like 30m, 6h, 90s" >&2; exit 2 ;; esac
case "$SINCE" in *[smh]) ;; *) echo "--since must end in s, m or h" >&2; exit 2 ;; esac
case "$TAIL" in ''|*[!0-9]*) echo "--tail must be a number" >&2; exit 2 ;; esac
case "$JOURNAL_LINES" in ''|*[!0-9]*) echo "--journal-lines must be a number" >&2; exit 2 ;; esac
case "$CMD_TIMEOUT" in ''|*[!0-9]*) echo "--timeout must be a number" >&2; exit 2 ;; esac
case "$DEBUG_TIMEOUT" in ''|*[!0-9]*) echo "--debug-timeout must be a number" >&2; exit 2 ;; esac
if [ -n "$KUBELET_UNIT" ] && ! [[ "$KUBELET_UNIT" =~ ^[A-Za-z0-9_.@-]+$ ]]; then
  echo "invalid --kubelet-unit: $KUBELET_UNIT" >&2; exit 2
fi
if [ -n "$NAMESPACE" ] && ! [[ "$NAMESPACE" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]]; then
  echo "invalid namespace: $NAMESPACE" >&2; exit 2
fi
if [ "$SELECTOR_GIVEN" = 1 ]; then
  WEBHOOK_SELECTOR="${SELECTOR//kubeletplugin/webhook}"
fi

# shellcheck disable=SC2206  # intentional word splitting ("kubectl --context x")
K=($KUBECTL_CMD)
if ! command -v "${K[0]}" >/dev/null 2>&1; then
  echo "error: '${K[0]}' not found in PATH" >&2
  exit 1
fi
IS_OC=0
[ "$(basename "${K[0]}")" = "oc" ] && IS_OC=1
if [ "$IS_OC" = 1 ] && [ "$DEBUG_IMAGE_GIVEN" = 1 ]; then
  echo "warning: --debug-image is not applied with oc (oc debug uses its own default image)" >&2
fi

# mask_cmd WORDS... : print the command line with credential-style flag values
# masked, so SUMMARY.txt never stores a token passed via --kubectl.
mask_cmd() {
  local out="" w mask_next=0
  for w in "$@"; do
    if [ "$mask_next" = 1 ]; then out="$out ***"; mask_next=0; continue; fi
    case "$w" in
      --token=*|--password=*|--client-key=*|--client-certificate=*|--as=*|--as-group=*|--as-uid=*)
        out="$out ${w%%=*}=***" ;;
      --token|--password|--client-key|--client-certificate|--as|--as-group|--as-uid)
        out="$out $w"; mask_next=1 ;;
      *) out="$out $w" ;;
    esac
  done
  printf '%s' "${out# }"
}
KUBECTL_DISPLAY="$(mask_cmd "${K[@]}")"

TS="$(date -u +%Y%m%dT%H%M%SZ)"
NAME="dra-techsupport-$TS"
mkdir -p "$OUT_BASE" || { echo "cannot create $OUT_BASE" >&2; exit 1; }
OUT="$(cd "$OUT_BASE" && pwd)/$NAME"
mkdir -p "$OUT/cluster" "$OUT/dra" "$OUT/nodes" "$OUT/pods" || exit 1
SUMMARY="$OUT/SUMMARY.txt"
ERRORS="$OUT/errors.txt"
: >"$ERRORS"
printf 'status\trc\tlabel\tfile\n' >"$OUT/.items.tsv"

HAVE_TIMEOUT=0
command -v timeout >/dev/null 2>&1 && HAVE_TIMEOUT=1

DEBUG_PODS=""   # space separated "ns/name" of debug pods we created, for cleanup
cleanup_debug_pods() {
  local p
  for p in $DEBUG_PODS; do
    "${K[@]}" delete pod -n "${p%%/*}" "${p#*/}" --now --wait=false >/dev/null 2>&1
  done
  DEBUG_PODS=""
}
trap 'cleanup_debug_pods' EXIT
trap 'echo "interrupted, cleaning up" >&2; cleanup_debug_pods; exit 130' INT TERM

log() { echo "[techsupport] $*" >&2; }

# add_row STATUS RC LABEL FILE [ERRORTEXT]: one item row; FAIL also goes to errors.txt.
add_row() {
  printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >>"$OUT/.items.tsv"
  if [ "$1" = FAIL ]; then
    printf '%s (rc=%s): %s\n' "$3" "$2" "${5:-failed}" >>"$ERRORS"
  fi
}

# run LABEL OUTFILE CMD...  : run CMD with stdout+stderr in OUTFILE, record the
# result, return CMD's exit code. SOFT=1 marks a failure as "n/a" (expected
# when e.g. a container has no previous instance) instead of an error.
SOFT=0
ABSENT_HIT=0
PENDING=()           # deferred exec failures: key<TAB>label<TAB>rc<TAB>file<TAB>first line
HOST_OK_LIST=" "     # " node:section " entries whose host collection succeeded
run() {
  local label="$1" out="$2" rc=0
  shift 2
  mkdir -p "$(dirname "$out")"
  if [ "$HAVE_TIMEOUT" = 1 ]; then
    timeout "$CMD_TIMEOUT" "$@" >"$out" 2>&1 </dev/null || rc=$?
  else
    "$@" >"$out" 2>&1 </dev/null || rc=$?
  fi
  ABSENT_HIT=0
  record "$label" "$out" "$rc"
  # A path that does not exist is a final answer, not a reason to fall back.
  [ "$ABSENT_HIT" = 1 ] && return 0
  return "$rc"
}

# record LABEL OUTFILE RC
record() {
  local label="$1" out="$2" rc="$3" first rel
  rel="${out#"$OUT"/}"
  ABSENT_HIT=0
  if [ "$rc" != 0 ] && [ "$(head -n 1 "$out" 2>/dev/null | cut -c1-7)" = "ABSENT:" ]; then
    ABSENT_HIT=1
    add_row "n/a" "$rc" "$label" "$rel (not present on node: plugin has not created it)"
    return 0
  fi
  if [ "$rc" != 0 ] && [ "${DEFER:-0}" = 1 ]; then
    # Exec attempt that may be superseded by host collection: decided later
    # in resolve_pending.
    first="$(head -n 1 "$out" 2>/dev/null | cut -c1-200)"
    PENDING+=("$DEFKEY"$'\t'"$label"$'\t'"$rc"$'\t'"$rel"$'\t'"$first")
    return 0
  fi
  if [ "$rc" = 0 ]; then
    add_row ok 0 "$label" "$rel"
  elif [ "$SOFT" = 1 ]; then
    add_row "n/a" "$rc" "$label" "$rel"
  else
    first="$(head -n 1 "$out" 2>/dev/null | cut -c1-200)"
    add_row FAIL "$rc" "$label" "$rel" "${first:-no output}"
  fi
}

# Quote a value for safe embedding in a single-quoted remote sh snippet.
shq() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"; }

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
    add_row FAIL 1 "namespace auto-detect" "-" "no pods found for selector $SELECTOR. $(head -n 1 "$OUT/.detect.err")"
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
    i=0
    while [ "$i" -lt "${#PLUGIN_PODS[@]}" ]; do
      p="${PLUGIN_PODS[$i]}"
      echo "== pod $p (node ${PLUGIN_NODES[$i]})"
      "${K[@]}" get pod -n "$NAMESPACE" "$p" -o go-template="$POD_TMPL" 2>&1
      fg="$("${K[@]}" get pod -n "$NAMESPACE" "$p" -o jsonpath='{.spec.containers[?(@.name=="plugin")].env[?(@.name=="FEATURE_GATES")].value}' 2>/dev/null)"
      if [ -n "$fg" ]; then echo "feature gates (FEATURE_GATES env): $fg"; else echo "feature gates: (none set, defaults)"; fi
      i=$((i + 1))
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
  i=0
  while [ "$i" -lt "${#PLUGIN_PODS[@]}" ]; do collect_pod "${PLUGIN_PODS[$i]}"; i=$((i + 1)); done
  i=0
  while [ "$i" -lt "${#WEBHOOK_PODS[@]}" ]; do collect_pod "${WEBHOOK_PODS[$i]}"; i=$((i + 1)); done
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
# (Not used with oc, which keeps its own default image.)
if [ "$IS_OC" = 0 ] && [ -z "$DEBUG_IMAGE" ] && [ -n "$NAMESPACE" ]; then
  DEBUG_IMAGE="$("${K[@]}" get daemonset -n "$NAMESPACE" -l "$SELECTOR" -o jsonpath='{.items[0].spec.template.spec.initContainers[?(@.name=="driver-init")].image}' 2>/dev/null)"
fi
[ -n "$DEBUG_IMAGE" ] || DEBUG_IMAGE="$DEFAULT_DEBUG_IMAGE"

# node_debug NODE OUTFILE PAYLOAD : run PAYLOAD (sh) chrooted into the host
# through a temporary debug pod; stdout/stderr land in OUTFILE. On failure
# DEBUG_REASON says why (used for the per-item FAIL rows).
DEBUG_REASON=""
node_debug() {
  local node="$1" out="$2" payload="$3" created pod phase i rc=0 prof="--profile=sysadmin" attempt
  DEBUG_REASON=""
  mkdir -p "$(dirname "$out")"
  if [ "$IS_OC" = 1 ]; then
    # oc debug streams output and removes its pod itself.
    if [ "$HAVE_TIMEOUT" = 1 ]; then
      timeout "$DEBUG_TIMEOUT" "${K[@]}" debug "node/$node" -- chroot /host sh -c "$payload" >"$out" 2>&1 </dev/null || rc=$?
    else
      "${K[@]}" debug "node/$node" -- chroot /host sh -c "$payload" >"$out" 2>&1 </dev/null || rc=$?
    fi
    [ "$rc" = 0 ] || DEBUG_REASON="oc debug exited with rc=$rc (timeout ${DEBUG_TIMEOUT}s)"
    return "$rc"
  fi
  pod=""
  for attempt in 1 2; do
    created="$("${K[@]}" debug "node/$node" -n "$NAMESPACE" --image="$DEBUG_IMAGE" $prof -- chroot /host sh -c "$payload" 2>&1 </dev/null)"
    pod="$(printf '%s\n' "$created" | grep -o 'node-debugger-[A-Za-z0-9.-]*' | head -n 1)"
    [ -n "$pod" ] && break
    # Older kubectl without --profile: retry once without it.
    if [ -n "$prof" ] && printf '%s' "$created" | grep -qi 'unknown flag'; then
      prof=""
      continue
    fi
    break
  done
  if [ -z "$pod" ]; then
    printf '%s\n' "$created" >"$out"
    DEBUG_REASON="debug pod not created: $(printf '%s' "$created" | head -n 1 | cut -c1-160)"
    return 1
  fi
  DEBUG_PODS="$DEBUG_PODS $NAMESPACE/$pod"
  phase=""
  i=0
  while [ "$i" -lt "$DEBUG_TIMEOUT" ]; do
    phase="$("${K[@]}" get pod -n "$NAMESPACE" "$pod" -o jsonpath='{.status.phase}' 2>/dev/null)"
    case "$phase" in Succeeded|Failed) break ;; esac
    sleep 2
    i=$((i + 2))
  done
  "${K[@]}" logs -n "$NAMESPACE" "$pod" >"$out" 2>&1 || rc=$?
  if [ "$phase" != Succeeded ] && [ "$phase" != Failed ]; then
    DEBUG_REASON="debug pod $pod timed out after ${DEBUG_TIMEOUT}s (phase=${phase:-unknown})"
    echo "[techsupport] $DEBUG_REASON" >>"$out"
    rc=1
  fi
  if "${K[@]}" delete pod -n "$NAMESPACE" "$pod" --now --wait=false >/dev/null 2>&1; then
    DEBUG_PODS="${DEBUG_PODS/ $NAMESPACE\/$pod/}"
  fi
  return "$rc"
}

# split_sections FILE DIR STATUSFILE : split "@@@BEGIN name" / "@@@END name
# rc=N" marked output into DIR/<name>.txt (or DIR/<name> when the name has an
# extension). STATUSFILE gets one "name<TAB>begin<TAB>end<TAB>rc" line per
# section seen. Lines of an END whose BEGIN is missing (log rotation) are kept
# with a truncation note.
split_sections() {
  awk -v dir="$2" '
    function fname(n) { return dir "/" n (n ~ /\./ ? "" : ".txt") }
    /^@@@BEGIN / {
      if (f != "") close(f)
      cur = $2; f = fname(cur); printf "" > f; begin[cur] = 1; buf = ""; next
    }
    /^@@@END / {
      n = $2; r = $3; sub(/^rc=/, "", r)
      if (cur == n) { close(f) }
      else {
        if (f != "") close(f)
        f2 = fname(n)
        printf "[techsupport] truncated: BEGIN marker lost (container log rotated?); surviving tail follows\n" > f2
        printf "%s", buf >> f2
        close(f2)
      }
      endm[n] = 1; rc[n] = r; cur = ""; f = ""; buf = ""; next
    }
    cur != "" { print >> f; next }
    { buf = buf $0 "\n" }
    END {
      if (f != "") close(f)
      for (n in endm) print n "\t" ((n in begin) ? 1 : 0) "\t1\t" rc[n]
      for (n in begin) if (!(n in endm)) print n "\t1\t0\t"
    }
  ' "$1" >"$3"
}

# host_section NAME CMD : append a section running CMD on the host to the
# payload and remember that it is expected back.
NODE_PAYLOAD=""
NODE_EXPECTED=""
host_section() {
  NODE_PAYLOAD="$NODE_PAYLOAD{ echo \"@@@BEGIN $1\"; ( $2 ) 2>&1; echo \"@@@END $1 rc=\$?\"; }; "
  NODE_EXPECTED="$NODE_EXPECTED $1"
}

# Scripts shared by the exec path and the host fallback. They exit 0 when the
# listing itself worked, so an empty dir or a trailing subdirectory is fine.
# A path that simply does not exist (plugin never started) prints a first line
# "ABSENT: ..." and exits 3; record()/the host section loop turn that into n/a
# rather than FAIL. Any other error (permission denied, debug pod failure) is
# still a FAIL.
CDI_SCRIPT='[ -d "$1" ] || { echo "ABSENT: $1 does not exist"; exit 3; }; ls -la "$1" || exit 1; for f in "$1"/*; do if [ -f "$f" ]; then echo "=== $f"; cat "$f"; fi; done; exit 0'
# Plugin checkpoint: <pluginsdir>/gpu.amd.com/checkpoint.json (cmd/gpu-kubeletplugin:
# DriverPluginPath + DriverPluginCheckpointFile). Holds prepared claim/device
# names, CDI device IDs, device-node paths, partition and VFIO/PCI state only.
CKPT_SCRIPT='f="$1/gpu.amd.com/checkpoint.json"; [ -f "$f" ] || { echo "ABSENT: $f does not exist"; exit 3; }; sz=$(wc -c < "$f"); head -c '"$CKPT_MAX_BYTES"' "$f"; [ "$sz" -le '"$CKPT_MAX_BYTES"' ] || echo "[techsupport] truncated at '"$CKPT_MAX_BYTES"' bytes (file is $sz bytes)"; exit 0'

# node_paths NODE PODNAME : set REGDIR/PLUGDIR/CDIDIR from the plugin pod's env
# (or the DaemonSet template when there is no pod on the node).
node_paths() {
  local pod="$1" var envname val
  REGDIR=/var/lib/kubelet/plugins_registry; PLUGDIR=/var/lib/kubelet/plugins; CDIDIR=/var/run/cdi
  for var in REGDIR:KUBELET_REGISTRAR_DIRECTORY_PATH PLUGDIR:KUBELET_PLUGINS_DIRECTORY_PATH CDIDIR:CDI_ROOT; do
    envname="${var#*:}"
    if [ -n "$pod" ]; then
      val="$("${K[@]}" get pod -n "$NAMESPACE" "$pod" -o jsonpath="{.spec.containers[?(@.name==\"plugin\")].env[?(@.name==\"$envname\")].value}" 2>/dev/null)"
    elif [ -n "$NAMESPACE" ]; then
      val="$("${K[@]}" get daemonset -n "$NAMESPACE" -l "$SELECTOR" -o jsonpath="{.items[0].spec.template.spec.containers[?(@.name==\"plugin\")].env[?(@.name==\"$envname\")].value}" 2>/dev/null)"
    else
      val=""
    fi
    [ -n "$val" ] || continue
    case "${var%%:*}" in
      REGDIR) REGDIR="$val" ;;
      PLUGDIR) PLUGDIR="$val" ;;
      CDIDIR) CDIDIR="$val" ;;
    esac
  done
}

NODE_CUR=""
collect_node_inner() { # collect_node_inner NODE PODNAME ("" when no plugin pod)
  local node="$1" pod="$2" d="$OUT/nodes/$1" need="" raw st name file label line begin end rc reason
  local journal_cmd amdsmi_cmd EX
  NODE_CUR="$node"
  log "node $node (plugin pod ${pod:-none})"
  kget "node $node yaml"     "$d/node.yaml"      get node "$node" -o yaml
  kget "node $node describe" "$d/describe.txt"   describe node "$node"
  kget "node $node events"   "$d/events.txt"     get events -A --field-selector "involvedObject.kind=Node,involvedObject.name=$node" --sort-by=.lastTimestamp -o wide

  node_paths "$pod"

  # 1) exec into the plugin container (mounts: registry, plugins, CDI, /sys, /lib/modules).
  if [ -n "$pod" ]; then
    EX=("${K[@]}" exec -n "$NAMESPACE" "$pod" -c plugin --)
    DEFER=1 DEFKEY="$node:plugin-registry-dir" run "node $node: registry dir ($REGDIR)" "$d/plugin-registry-dir.txt" "${EX[@]}" ls -laR "$REGDIR" || need="$need registry"
    DEFER=1 DEFKEY="$node:plugins-dir" run "node $node: plugins dir ($PLUGDIR)" "$d/plugins-dir.txt" "${EX[@]}" ls -laR "$PLUGDIR" || need="$need plugins"
    DEFER=1 DEFKEY="$node:cdi-specs" run "node $node: CDI dir ($CDIDIR)" "$d/cdi-specs.txt" "${EX[@]}" sh -c "$CDI_SCRIPT" sh "$CDIDIR" || need="$need cdi"
    DEFER=1 DEFKEY="$node:checkpoint.json" run "node $node: checkpoint.json" "$d/checkpoint.json" "${EX[@]}" sh -c "$CKPT_SCRIPT" sh "$PLUGDIR" || need="$need checkpoint"
    DEFER=1 DEFKEY="$node:lsmod" run "node $node: lsmod" "$d/lsmod.txt" "${EX[@]}" lsmod || need="$need lsmod"
    # The plugin image has no dmesg binary: when a debug pod is allowed,
    # collect it on the host directly; exec is only the --no-node-debug path.
    if [ "$NO_NODE_DEBUG" = 1 ]; then
      DEFER=1 DEFKEY="$node:dmesg" run "node $node: dmesg" "$d/dmesg.txt" "${EX[@]}" dmesg || need="$need dmesg"
    else
      need="$need dmesg"
    fi
  else
    need=" registry plugins cdi checkpoint lsmod dmesg"
  fi

  # 2) node debug pod: journal + amd-smi always; exec failures as fallback.
  if [ "$NO_NODE_DEBUG" = 1 ]; then
    add_row FAIL 0 "node $node: kubelet journal, amd-smi" "(skipped)" "skipped: --no-node-debug"
    return 0
  fi
  if [ -z "$NAMESPACE" ]; then
    add_row FAIL 0 "node $node: kubelet journal, amd-smi, dmesg (host)" "(skipped)" "no namespace known, cannot start debug pod"
    return 0
  fi
  # Everything below runs on the host through the chroot and is read-only:
  # no temp files, no writes (output is streamed back via the pod log).
  IFS= read -r -d '' journal_cmd <<'EOS' || true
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
( journalctl -u "$u" --no-pager --since @SINCE@ 2>&1; echo "@@JRC=$?" ) | grep -Ei -e @PAT@ -e '^@@JRC=' | tail -n @LINES@ | awk '/^@@JRC=/{rc=substr($0,7)+0;next}{print}END{if(rc!=0)print "journalctl exited with status " rc; exit rc}'
EOS
  journal_cmd="${journal_cmd//@UNIT@/$(shq "$KUBELET_UNIT")}"
  journal_cmd="${journal_cmd//@SINCE@/$(shq "-$SINCE")}"
  journal_cmd="${journal_cmd//@PAT@/$(shq "$JOURNAL_GREP")}"
  journal_cmd="${journal_cmd//@LINES@/$JOURNAL_LINES}"
  IFS= read -r -d '' amdsmi_cmd <<'EOS' || true
command -v amd-smi >/dev/null 2>&1 || { echo "amd-smi not found on host. Checked PATH=$PATH (includes /usr/bin) and /opt/rocm/bin /opt/rocm-*/bin /opt/rocm/core-*/bin"; exit 127; }
echo "# $(command -v amd-smi)"
amd-smi @ARGS@
EOS
  NODE_PAYLOAD='PATH="$PATH:/usr/bin:/usr/sbin:/sbin:/usr/local/bin"; for d in /opt/rocm/bin /opt/rocm-*/bin /opt/rocm/core-*/bin; do [ -d "$d" ] && PATH="$PATH:$d"; done; export PATH; '
  NODE_EXPECTED=""
  host_section kubelet-journal-dra "$journal_cmd"
  host_section amd-smi-list "${amdsmi_cmd//@ARGS@/list}"
  host_section amd-smi-partition "${amdsmi_cmd//@ARGS@/partition}"
  case "$need" in *registry*)   host_section plugin-registry-dir "ls -laR $(shq "$REGDIR")" ;; esac
  case "$need" in *plugins*)    host_section plugins-dir "ls -laR $(shq "$PLUGDIR")" ;; esac
  case "$need" in *cdi*)        host_section cdi-specs "sh -c $(shq "$CDI_SCRIPT") sh $(shq "$CDIDIR")" ;; esac
  case "$need" in *checkpoint*) host_section checkpoint.json "sh -c $(shq "$CKPT_SCRIPT") sh $(shq "$PLUGDIR")" ;; esac
  case "$need" in *lsmod*)      host_section lsmod "lsmod" ;; esac
  case "$need" in *dmesg*)      host_section dmesg "dmesg" ;; esac

  raw="$d/.debug-raw.txt"
  node_debug "$node" "$raw" "$NODE_PAYLOAD" || true
  st="$d/.sections.tsv"
  split_sections "$raw" "$d" "$st"
  mv "$raw" "$d/debug-raw.txt"

  # One row per expected section, whatever happened: complete (BEGIN and END),
  # truncated (END without BEGIN), incomplete (BEGIN without END) or missing.
  for name in $NODE_EXPECTED; do
    case "$name" in *.*) file="$d/$name" ;; *) file="$d/$name.txt" ;; esac
    line="$(awk -F'\t' -v n="$name" '$1 == n { print $2 "\t" $3 "\t" $4 }' "$st")"
    label="node $node: $name (host)"
    if [ -z "$line" ]; then
      reason="${DEBUG_REASON:-section missing from debug pod output}"
      printf '[techsupport] %s\n' "$reason" >"$file"
      add_row FAIL 1 "$label" "${file#"$OUT"/}" "$reason"
      continue
    fi
    IFS=$'\t' read -r begin end rc <<<"$line"
    if [ "$end" = 0 ]; then
      reason="${DEBUG_REASON:-section incomplete: END marker missing (output cut short)}"
      printf '[techsupport] %s\n' "$reason" >>"$file"
      add_row FAIL 1 "$label" "${file#"$OUT"/}" "$reason"
    elif [ "$begin" = 0 ]; then
      add_row FAIL "${rc:-1}" "$label" "${file#"$OUT"/}" "truncated: BEGIN marker lost (container log rotated?)"
    elif [ "${rc:-1}" = 0 ]; then
      add_row ok 0 "$label" "${file#"$OUT"/}"
      HOST_OK_LIST="$HOST_OK_LIST$node:$name "
    elif [ "$(head -n 1 "$file" | cut -c1-7)" = "ABSENT:" ]; then
      add_row "n/a" "${rc:-1}" "$label" "${file#"$OUT"/} (not present on node: plugin has not created it)"
      HOST_OK_LIST="$HOST_OK_LIST$node:$name "
    else
      add_row FAIL "${rc:-1}" "$label" "${file#"$OUT"/}" "$(head -n 1 "$file" | cut -c1-200)"
    fi
  done
  rm -f "$st"
  # Fallback files simply overwrite the failed exec output with the host-side result.
  return 0
}

# resolve_pending: an exec attempt whose host fallback succeeded is n/a
# (superseded); otherwise it is a real failure.
resolve_pending() {
  local e key label rc rel first i=0
  while [ "$i" -lt "${#PENDING[@]}" ]; do
    e="${PENDING[$i]}"
    i=$((i + 1))
    IFS=$'\t' read -r key label rc rel first <<<"$e"
    case "$HOST_OK_LIST" in
      *" $key "*) add_row "n/a" "$rc" "$label" "$rel (superseded by host collection)" ;;
      *)          add_row FAIL "$rc" "$label" "$rel" "${first:-no output}" ;;
    esac
  done
  PENDING=()
}
collect_node() { collect_node_inner "$@"; resolve_pending; }

SEEN_LIST=" "
i=0
while [ "$i" -lt "${#PLUGIN_NODES[@]}" ]; do
  n="${PLUGIN_NODES[$i]}"
  pod="${PLUGIN_PODS[$i]}"
  i=$((i + 1))
  [ -n "$n" ] || continue
  want_node "$n" || continue
  case "$SEEN_LIST" in *" $n "*) continue ;; esac
  SEEN_LIST="$SEEN_LIST$n "
  collect_node "$n" "$pod"
done

# --node for a node that runs no plugin pod: collect what the debug pod can
# reach, with default paths; warn if the node does not exist at all.
for n in $(printf '%s' "$NODE_FILTER" | tr ',' ' '); do
  case "$SEEN_LIST" in *" $n "*) continue ;; esac
  SEEN_LIST="$SEEN_LIST$n "
  if "${K[@]}" get node "$n" -o name >/dev/null 2>&1; then
    log "warning: no plugin pod on node $n; collecting node data through the debug pod with default paths"
    collect_node "$n" ""
  else
    log "warning: node $n not found"
    add_row FAIL 1 "node $n" "-" "node not found"
  fi
done

#-----------------------------------------------------------------------------
# Summary + archive
#-----------------------------------------------------------------------------
NFAIL="$(grep -c '^FAIL' "$OUT/.items.tsv")"
if [ "$IS_OC" = 1 ]; then
  DEBUG_IMAGE_LINE="(oc default; --debug-image is not applied with oc)"
else
  DEBUG_IMAGE_LINE="$DEBUG_IMAGE"
fi
{
  echo "AMD GPU DRA driver tech-support dump (techsupport-dump.sh v$VERSION)"
  echo "collected (UTC): $TS"
  echo "kubectl:         $KUBECTL_DISPLAY"
  echo "namespace:       ${NAMESPACE:-<not found>}"
  echo "selector:        $SELECTOR"
  echo "nodes:          $SEEN_LIST"
  echo "log window:      since=$SINCE tail=$TAIL journal-lines=$JOURNAL_LINES"
  echo "debug image:     $DEBUG_IMAGE_LINE"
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
