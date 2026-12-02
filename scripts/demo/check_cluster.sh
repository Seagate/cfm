#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# check_cluster.sh - Preflight for the vLLM-on-DRA demo.
#
# Read-only: inspects the cluster and reports whether it can run the demo.
# Creates and deletes nothing except short-lived `kubectl debug` pods for the
# on-node checks (skip those with DEMO_SKIP_NODE_PROBES=true).
#
# Exit status:
#   0  no failures (warnings are tolerated — start_kv_cache_offload_demo.sh installs the
#      things that are merely missing, e.g. the NVIDIA device plugin)
#   1  at least one hard failure; the demo will not work until it is fixed
#
# Usage:
#   bash scripts/demo/check_cluster.sh
#   DEMO_SKIP_NODE_PROBES=true bash scripts/demo/check_cluster.sh
#
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/config/demo-params.sh"

PASS=0
WARN=0
FAIL=0

pass() { echo "  [OK]   $*"; PASS=$((PASS + 1)); }
warn() { echo "  [WARN] $*"; WARN=$((WARN + 1)); }
fail() { echo "  [FAIL] $*"; FAIL=$((FAIL + 1)); }
info() { echo "  [--]   $*"; }

section() { echo ""; echo "--- $* ---"; }

echo "=== Preflight for the vLLM-on-DRA demo ==="
echo "  Namespace     : $DEMO_NAMESPACE"
echo "  Worker nodes  : $DEMO_WORKER_NODES"
echo "  Claim         : $DEMO_CLAIM_NAME (${DEMO_CLAIM_CAPACITY_MIB} MiB, share-count ${DEMO_CLAIM_SHARE_COUNT})"
echo "  vLLM replicas : $DEMO_VLLM_REPLICAS"

# ---------------------------------------------------------------
section "Local tooling"
# ---------------------------------------------------------------
for tool in kubectl helm; do
    if command -v "$tool" >/dev/null 2>&1; then
        pass "$tool found ($(command -v "$tool"))"
    else
        fail "$tool not found — required"
    fi
done
for tool in jq python3 curl; do
    if command -v "$tool" >/dev/null 2>&1; then
        pass "$tool found"
    else
        warn "$tool not found — used for output formatting and assertions"
    fi
done

# ---------------------------------------------------------------
section "Cluster connectivity"
# ---------------------------------------------------------------
if kubectl cluster-info >/dev/null 2>&1; then
    pass "connected to cluster (context: $(kubectl config current-context 2>/dev/null || echo unknown))"
else
    fail "cannot reach the cluster — check kubectl config current-context"
    echo ""
    echo "=== Preflight aborted: no cluster ==="
    exit 1
fi

if kubectl auth can-i create namespace >/dev/null 2>&1; then
    pass "context has cluster-admin-ish rights (can create namespaces)"
else
    warn "context may lack admin rights; the demo creates cluster-scoped objects (DeviceClass, CRDs, ClusterRoles)"
fi

# ---------------------------------------------------------------
section "DRA support"
# ---------------------------------------------------------------
# The plugin's client libraries target resource.k8s.io/v1, which is GA in v1.34+
# and available behind a feature gate earlier. Everything DRA hinges on this.
if kubectl get --raw /apis/resource.k8s.io/v1 >/dev/null 2>&1; then
    pass "resource.k8s.io/v1 is served"

    for res in resourceclaims resourceslices deviceclasses; do
        if kubectl api-resources --api-group=resource.k8s.io 2>/dev/null | grep -qw "$res"; then
            pass "  $res available"
        else
            fail "  $res not available in resource.k8s.io — DRA is only partially enabled"
        fi
    done
else
    fail "resource.k8s.io/v1 is not served — enable DRA (K8s v1.34+, or the DynamicResourceAllocation feature gate + API group)"
fi

# The scheduler needs the DRA plugin active, and the kubelet needs
# DynamicResourceAllocation on, or claims allocate but pods never get devices.
SERVER_MINOR=$(kubectl version -o json 2>/dev/null | python3 -c \
    'import json,sys; print(json.load(sys.stdin)["serverVersion"]["minor"].rstrip("+"))' 2>/dev/null || echo "")
if [ -n "$SERVER_MINOR" ]; then
    if [ "$SERVER_MINOR" -ge 34 ] 2>/dev/null; then
        pass "server is v1.${SERVER_MINOR} (DRA GA)"
    elif [ "$SERVER_MINOR" -ge 32 ] 2>/dev/null; then
        warn "server is v1.${SERVER_MINOR} — DRA is beta here; confirm the feature gate is on for apiserver, scheduler AND kubelet"
    else
        fail "server is v1.${SERVER_MINOR} — too old for resource.k8s.io/v1"
    fi
else
    info "could not determine server version"
fi

# ---------------------------------------------------------------
section "Worker nodes"
# ---------------------------------------------------------------
for node in $DEMO_WORKER_NODES; do
    if ! kubectl get node "$node" >/dev/null 2>&1; then
        fail "node $node not found (override with DEMO_WORKER_NODES)"
        continue
    fi
    READY=$(kubectl get node "$node" \
        -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || echo "")
    if [ "$READY" = "True" ]; then
        pass "node $node is Ready"
    else
        fail "node $node is not Ready (Ready=$READY)"
    fi

    # The hostname label is what the published ResourceSlice's nodeSelector
    # matches on, so a node missing it can never satisfy a claim.
    HOSTNAME_LABEL=$(kubectl get node "$node" \
        -o jsonpath='{.metadata.labels.kubernetes\.io/hostname}' 2>/dev/null || echo "")
    if [ "$HOSTNAME_LABEL" = "$node" ]; then
        pass "  kubernetes.io/hostname=$node"
    else
        fail "  kubernetes.io/hostname is '$HOSTNAME_LABEL', not '$node' — the ResourceSlice nodeSelector will not match this node"
    fi

    CPU=$(kubectl get node "$node" -o jsonpath='{.status.allocatable.cpu}' 2>/dev/null || echo "")
    info "  allocatable cpu=$CPU (each vLLM pod requests 32)"

    GPU=$(kubectl get node "$node" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>/dev/null || echo "")
    if [ -n "$GPU" ] && [ "$GPU" != "0" ]; then
        pass "  nvidia.com/gpu=$GPU"
    else
        warn "  no nvidia.com/gpu allocatable yet"
    fi
done

# Report whether any worker is missing GPUs. start_kv_cache_offload_demo.sh installs
# the NVIDIA device plugin if needed — this script stays read-only.
GPU_MISSING=false
for node in $DEMO_WORKER_NODES; do
    GPU=$(kubectl get node "$node" -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>/dev/null || echo "")
    if [ -z "$GPU" ] || [ "$GPU" = "0" ]; then
        GPU_MISSING=true
        break
    fi
done
if [ "$GPU_MISSING" = "true" ]; then
    warn "some worker(s) have no nvidia.com/gpu allocatable — start_kv_cache_offload_demo.sh will install the NVIDIA device plugin"
fi

NODE_COUNT=$(echo "$DEMO_WORKER_NODES" | wc -w)
if [ "$DEMO_VLLM_REPLICAS" -gt "$NODE_COUNT" ]; then
    fail "DEMO_VLLM_REPLICAS=$DEMO_VLLM_REPLICAS exceeds $NODE_COUNT worker node(s); anti-affinity allows at most one replica per node"
else
    pass "replica count $DEMO_VLLM_REPLICAS fits across $NODE_COUNT worker node(s)"
fi

if [ "$DEMO_VLLM_REPLICAS" -gt "$DEMO_CLAIM_SHARE_COUNT" ]; then
    fail "DEMO_VLLM_REPLICAS=$DEMO_VLLM_REPLICAS exceeds share-count $DEMO_CLAIM_SHARE_COUNT; a replica would land on a node the region is not mapped to"
else
    pass "share-count $DEMO_CLAIM_SHARE_COUNT covers $DEMO_VLLM_REPLICAS replica(s)"
fi

# ---------------------------------------------------------------
section "On-node prerequisites (DAX devices, model share)"
# ---------------------------------------------------------------
if [ "${DEMO_SKIP_NODE_PROBES:-false}" = "true" ]; then
    info "skipped (DEMO_SKIP_NODE_PROBES=true)"
else
    # kubectl debug node/ creates a pod on the target node whose stdout goes
    # to the pod logs (not back through kubectl), so we read the result with
    # kubectl logs after the pod finishes.  --profile=sysadmin is required
    # so the host rootfs is mounted at /host.
    _debug_pod() {
        local dbg_node="$1" cmd="$2"
        local pod_name
        pod_name=$(kubectl debug --namespace=kube-system "node/$dbg_node" \
            --image=busybox:latest --profile=sysadmin \
            -- $cmd 2>&1 \
            | grep -oP 'node-debugger-[^ ]+' | head -1)
        if [ -z "$pod_name" ]; then
            echo ""
            return
        fi
        # Wait for the pod to finish (up to 30 s) and read its logs.
        kubectl -n kube-system wait \
            --for=jsonpath='{.status.phase}'=Succeeded "pod/$pod_name" \
            --timeout=30s >/dev/null 2>&1 || true
        local out
        out=$(kubectl -n kube-system logs "pod/$pod_name" 2>/dev/null || echo "")
        kubectl -n kube-system delete pod "$pod_name" \
            --ignore-not-found >/dev/null 2>&1 || true
        echo "$out"
    }

    for node in $DEMO_WORKER_NODES; do
        kubectl get node "$node" >/dev/null 2>&1 || continue

        # A CXL-attached node exposes the bus even before any region is composed.
        DAX_OUT=$(_debug_pod "$node" "chroot /host ls /sys/bus/dax/devices/")
        if echo "$DAX_OUT" | grep -q dax; then
            pass "node $node exposes DAX devices: $(echo "$DAX_OUT" | tr '\n' ' ')"
        else
            warn "node $node reports no DAX devices under /sys/bus/dax/devices (regions are materialized on demand, so this can be normal before the first claim)"
        fi

        MODEL_OUT=$(_debug_pod "$node" "chroot /host ls $DEMO_MODEL_HOST_DIR")
        if [ -n "$MODEL_OUT" ]; then
            pass "node $node has models at $DEMO_MODEL_HOST_DIR"
        else
            fail "node $node cannot list $DEMO_MODEL_HOST_DIR — the hostPath mount will fail and vLLM will not start"
        fi
    done
fi

# ---------------------------------------------------------------
section "CFM DRA stack"
# ---------------------------------------------------------------
if kubectl get namespace "$DEMO_NAMESPACE" >/dev/null 2>&1; then
    info "namespace $DEMO_NAMESPACE exists"

    for wl in "deployment/cfm-service" "daemonset/dra-plugin" "daemonset/cxl-host"; do
        if kubectl -n "$DEMO_NAMESPACE" get "$wl" >/dev/null 2>&1; then
            READY=$(kubectl -n "$DEMO_NAMESPACE" get "$wl" \
                -o jsonpath='{.status.readyReplicas}{.status.numberReady}' 2>/dev/null || echo "0")
            if [ -n "$READY" ] && [ "$READY" != "0" ]; then
                pass "$wl running ($READY ready)"
            else
                warn "$wl exists but nothing is ready"
            fi
        else
            info "$wl not deployed (start_kv_cache_offload_demo.sh deploys it when DEMO_DEPLOY_CFM_STACK=true)"
        fi
    done
else
    info "namespace $DEMO_NAMESPACE does not exist yet"
fi

# The cluster-scoped slice shape is what makes the shared claim work, so check
# it explicitly: a slice with spec.nodeName pins every consuming pod to one
# node and the shared claim cannot work.
if kubectl get resourceslice -l "$DEMO_SLICE_LABEL" >/dev/null 2>&1; then
    SLICE_COUNT=$(kubectl get resourceslice -l "$DEMO_SLICE_LABEL" \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null | grep -c . || true)
    if [ "$SLICE_COUNT" = "0" ]; then
        info "no CFM ResourceSlices published yet (the dra-plugin publishes them once appliances are registered)"
    else
        pass "$SLICE_COUNT CFM ResourceSlice(s) published"

        PINNED=$(kubectl get resourceslice -l "$DEMO_SLICE_LABEL" \
            -o jsonpath='{range .items[*]}{.metadata.name}{"="}{.spec.nodeName}{"\n"}{end}' 2>/dev/null \
            | grep -v '=$' || echo "")
        if [ -n "$PINNED" ]; then
            fail "these slices set spec.nodeName, which pins every consumer of a claim to one node:"
            echo "$PINNED" | sed 's/^/           /'
            fail "  the running dra-plugin predates cluster-scoped slices — rebuild and redeploy it"
        else
            pass "slices are cluster-scoped (spec.nodeSelector, not spec.nodeName)"
        fi

        for node in $DEMO_WORKER_NODES; do
            if kubectl get resourceslice -l "$DEMO_SLICE_LABEL" -o json 2>/dev/null \
                | grep -q "\"$node\""; then
                pass "  $node appears in a slice nodeSelector"
            else
                warn "  $node is in no slice nodeSelector — its cxl-host may not be registered with cfm-service under customId=$node"
            fi
        done
    fi
fi

if kubectl get deviceclass "$DEMO_DEVICE_CLASS" >/dev/null 2>&1; then
    pass "DeviceClass $DEMO_DEVICE_CLASS exists"
else
    info "DeviceClass $DEMO_DEVICE_CLASS not found (start_kv_cache_offload_demo.sh applies it)"
fi

# ---------------------------------------------------------------
section "Conflicting state"
# ---------------------------------------------------------------
if kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" >/dev/null 2>&1; then
    warn "ResourceClaim $DEMO_CLAIM_NAME already exists — stop_kv_cache_offload_demo.sh first, or the old region stays allocated on the blade"
else
    pass "no leftover ResourceClaim $DEMO_CLAIM_NAME"
fi

if kubectl -n "$DEMO_NAMESPACE" get deployment "$DEMO_VLLM_DEPLOYMENT" >/dev/null 2>&1; then
    warn "Deployment $DEMO_VLLM_DEPLOYMENT already exists — start will roll it, stop_kv_cache_offload_demo.sh removes it"
else
    pass "no leftover vLLM deployment"
fi

# Check for leftover per-replica NodePort services from a prior run.
LEFTOVER_SVCS=$(kubectl -n "$DEMO_NAMESPACE" get services -o name 2>/dev/null \
    | grep -c 'vllm-replica-' || true)
if [ "$LEFTOVER_SVCS" -gt 0 ] 2>/dev/null; then
    warn "$LEFTOVER_SVCS leftover vllm-replica-* service(s) from a prior run (start will recreate them)"
else
    pass "no leftover vLLM replica services"
fi

# ---------------------------------------------------------------
section "Optional integrations"
# ---------------------------------------------------------------
# (none currently — Prometheus PodMonitor was removed)

# ---------------------------------------------------------------
echo ""
echo "=== Preflight summary: $PASS passed, $WARN warning(s), $FAIL failure(s) ==="
if [ "$FAIL" -gt 0 ]; then
    echo "Fix the failures above before running start_kv_cache_offload_demo.sh."
    exit 1
fi
echo "Ready. Run: bash scripts/demo/start_kv_cache_offload_demo.sh"
exit 0
