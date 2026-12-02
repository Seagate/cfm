#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# stop_pd_disaggregation_demo.sh - Tear down the P/D disaggregation demo.
#
# Order matters. The composed region on the CMA blade is freed by the
# dra-plugin's ClaimController when the ResourceClaim is deleted (it holds a
# finalizer for exactly this purpose). So the claim must be deleted, and its
# deletion must be observed to complete, BEFORE the dra-plugin and cfm-service
# are torn down — otherwise nothing is left to free the region and 512 GiB
# stays allocated on the blade until someone frees it by hand.
#
# Usage:
#   bash scripts/demo/stop_pd_disaggregation_demo.sh
#
#   DEMO_KEEP_CFM_STACK=true bash scripts/demo/stop_pd_disaggregation_demo.sh   # leave CFM running
#   DEMO_KEEP_GPU_PLUGIN=true bash scripts/demo/stop_pd_disaggregation_demo.sh  # leave nvdp installed
#
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

source "$SCRIPT_DIR/config/demo-params.sh"

step() { echo ""; echo "=== $* ==="; }
ok()   { echo "  [OK] $*"; }
note() { echo "  [--] $*"; }
warn() { echo "  [WARN] $*"; }

echo "=== Tearing down the P/D disaggregation demo ==="
echo "  Namespace     : $DEMO_NAMESPACE"
echo "  Keep CFM stack: $DEMO_KEEP_CFM_STACK"

# ---------------------------------------------------------------
step "1. Delete the prefill + decode deployments"
# ---------------------------------------------------------------
# Pods first: while a pod still references the claim it sits in
# status.reservedFor, and the claim cannot finish deleting.
kubectl -n "$DEMO_NAMESPACE" delete deployment "$DEMO_PD_PREFILL_DEPLOYMENT" \
    --ignore-not-found --timeout=120s 2>/dev/null || true
kubectl -n "$DEMO_NAMESPACE" delete deployment "$DEMO_PD_DECODE_DEPLOYMENT" \
    --ignore-not-found --timeout=120s 2>/dev/null || true
kubectl -n "$DEMO_NAMESPACE" delete serviceaccount \
    "pd-disaggregation-nvidia-gpu-vllm-sa" --ignore-not-found 2>/dev/null || true
kubectl -n "$DEMO_NAMESPACE" delete podmonitor "$DEMO_PD_DECODE_DEPLOYMENT" \
    --ignore-not-found 2>/dev/null || true
ok "vLLM deployments deleted"

echo "  waiting for prefill/decode pods to go away..."
for _ in $(seq 1 60); do
    REMAINING=$(kubectl -n "$DEMO_NAMESPACE" get pods -l 'llm-d.ai/role in (prefill,decode)' \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null | grep -c . || true)
    [ "$REMAINING" = "0" ] && break
    sleep 2
done
REMAINING=$(kubectl -n "$DEMO_NAMESPACE" get pods -l 'llm-d.ai/role in (prefill,decode)' \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null | grep -c . || true)
if [ "$REMAINING" = "0" ]; then
    ok "no prefill/decode pods remain"
else
    warn "$REMAINING pod(s) still terminating; claim deletion may take longer"
fi

# ---------------------------------------------------------------
step "2. Delete the ResourceClaim (this is what frees the blade region)"
# ---------------------------------------------------------------
# The finalizer the dra-plugin adds before composing the region. On claim
# deletion, the ClaimController calls FreeMemory and removes this finalizer
# so the object can be garbage-collected. The claim disappearing is the signal
# that the region actually came back on the blade.
FINALIZER_NAME="dra.cfm.seagate.com/free-memory"

if kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" >/dev/null 2>&1; then
    MEMORY_ID=$(kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" \
        -o jsonpath='{.status.devices[0].data.memoryId}' 2>/dev/null || echo "")
    note "region to free: ${MEMORY_ID:-unknown}"

    # Verify the finalizer is present before deleting — its absence means the
    # dra-plugin never composed this claim (or it was created outside the flow).
    CURRENT_FINALIZERS=$(kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" \
        -o jsonpath='{.metadata.finalizers}' 2>/dev/null || echo "")
    if echo "$CURRENT_FINALIZERS" | grep -qF "$FINALIZER_NAME"; then
        note "finalizer $FINALIZER_NAME present — deletion will trigger FreeMemory"
    else
        warn "finalizer $FINALIZER_NAME missing — region may not be freed on deletion"
        warn "  current finalizers: ${CURRENT_FINALIZERS:-<none>}"
    fi

    kubectl -n "$DEMO_NAMESPACE" delete resourceclaim "$DEMO_CLAIM_NAME" \
        --wait=false --ignore-not-found 2>/dev/null || true

    echo "  waiting for claim deletion (finalizer $FINALIZER_NAME to clear)..."
    FREED=false
    for _ in $(seq 1 "$DEMO_CLAIM_TIMEOUT"); do
        if ! kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" >/dev/null 2>&1; then
            FREED=true
            break
        fi
        sleep 1
    done

    if [ "$FREED" = "true" ]; then
        ok "claim gone — region ${MEMORY_ID:-} freed on the blade"
    else
        warn "claim $DEMO_CLAIM_NAME is still terminating after ${DEMO_CLAIM_TIMEOUT}s"
        REMAINING_FINALIZERS=$(kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" \
            -o jsonpath='{.metadata.finalizers}' 2>/dev/null || echo "<unreadable>")
        echo "    remaining finalizers: $REMAINING_FINALIZERS"
        if echo "$REMAINING_FINALIZERS" | grep -qF "$FINALIZER_NAME"; then
            warn "  $FINALIZER_NAME still held — dra-plugin has not completed FreeMemory yet"
        fi
        echo "    dra-plugin logs:"
        kubectl -n "$DEMO_NAMESPACE" logs -l app=dra-plugin --tail=30 2>/dev/null \
            | grep -i "free\|teardown\|finalizer" | sed 's/^/      /' || true
        warn "the region may still be allocated on the blade — check before reusing the capacity:"
        echo "      kubectl -n $DEMO_NAMESPACE exec deploy/cfm-service -- \\"
        echo "        curl -sk https://localhost:8080/cfm/v1/appliances/${DEMO_APPLIANCE_ID}/blades/${DEMO_BLADE_ID}/memory"
        if [ "$DEMO_KEEP_CFM_STACK" != "true" ]; then
            warn "keeping the CFM stack up so the free can still complete; re-run stop_pd_disaggregation_demo.sh once the claim clears"
            DEMO_KEEP_CFM_STACK=true
        fi
    fi
else
    note "no ResourceClaim $DEMO_CLAIM_NAME to delete"
fi

# ---------------------------------------------------------------
step "3. Uninstall the llm-d router"
# ---------------------------------------------------------------
helm uninstall "$DEMO_ROUTER_RELEASE" -n "$DEMO_NAMESPACE" 2>/dev/null || true
ok "router release $DEMO_ROUTER_RELEASE removed"

# ---------------------------------------------------------------
step "4. Delete demo secrets"
# ---------------------------------------------------------------
kubectl -n "$DEMO_NAMESPACE" delete secret llm-d-hf-token \
    --ignore-not-found 2>/dev/null || true
ok "llm-d-hf-token deleted"
# The pull secret is shared with the CFM stack, so only remove it when the whole
# stack is going away.
note "keeping $DEMO_PULL_SECRET (shared with the CFM stack)"

# ---------------------------------------------------------------
step "5. NVIDIA device plugin"
# ---------------------------------------------------------------
if [ "${DEMO_KEEP_GPU_PLUGIN:-false}" = "true" ]; then
    note "skipped (DEMO_KEEP_GPU_PLUGIN=true)"
else
    helm uninstall nvdp -n nvidia-device-plugin 2>/dev/null || true
    kubectl delete namespace nvidia-device-plugin --ignore-not-found --timeout=60s 2>/dev/null || true
    for node in $DEMO_WORKER_NODES; do
        kubectl label node "$node" nvidia.com/gpu.present- --overwrite >/dev/null 2>&1 || true
    done
    ok "nvidia-device-plugin removed and node labels cleared"
fi

# ---------------------------------------------------------------
step "6. CFM DRA stack"
# ---------------------------------------------------------------
if [ "$DEMO_KEEP_CFM_STACK" = "true" ]; then
    note "kept (DEMO_KEEP_CFM_STACK=true) — re-run start_pd_disaggregation_demo.sh with DEMO_DEPLOY_CFM_STACK=false for a fast restart"
else
    # Delete in reverse order: dra-plugin and cxl-host first (so slices are
    # unpublished), then cfm-service, then the namespace-level objects.
    # The dra-plugin leaves ResourceSlices in place on exit, so we delete them
    # explicitly after the DaemonSet is gone.
    kubectl -n "$DEMO_NAMESPACE" delete daemonset dra-plugin --ignore-not-found --timeout=60s 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete daemonset cxl-host --ignore-not-found --timeout=60s 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete deployment cfm-service --ignore-not-found --timeout=60s 2>/dev/null || true

    # Clean up namespace-scoped objects created by the manifests.
    kubectl -n "$DEMO_NAMESPACE" delete service cfm-service --ignore-not-found 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete configmap dra-plugin-config --ignore-not-found 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete configmap cxl-host-config --ignore-not-found 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete configmap cfm-service-config --ignore-not-found 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete pvc cfm-datastore-pvc --ignore-not-found 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete serviceaccount dra-plugin --ignore-not-found 2>/dev/null || true
    kubectl -n "$DEMO_NAMESPACE" delete secret "$DEMO_PULL_SECRET" --ignore-not-found 2>/dev/null || true

    # Cluster-scoped objects.
    kubectl delete clusterrolebinding dra-plugin --ignore-not-found 2>/dev/null || true
    kubectl delete clusterrole dra-plugin --ignore-not-found 2>/dev/null || true
    kubectl delete deviceclass "$DEMO_DEVICE_CLASS" --ignore-not-found 2>/dev/null || true

    # ResourceSlices are left in place when the dra-plugin exits; clean them now.
    kubectl delete resourceslice -l "$DEMO_SLICE_LABEL" --ignore-not-found 2>/dev/null || true

    # The hostPath PV created by deploy.sh.
    kubectl delete pv cfm-datastore-pv --ignore-not-found 2>/dev/null || true

    ok "CFM DRA stack removed"

    for node in $DEMO_WORKER_NODES; do
        kubectl label node "$node" "${DEMO_CXL_NODE_LABEL}-" --overwrite >/dev/null 2>&1 || true
    done
    ok "${DEMO_CXL_NODE_LABEL} labels cleared"
fi

# ---------------------------------------------------------------
step "7. Gateway API Inference Extension CRDs"
# ---------------------------------------------------------------
# Cluster-scoped and shared with any other llm-d guide on this cluster, so
# removal is opt-in.
if [ "${DEMO_DELETE_GAIE_CRDS:-false}" = "true" ]; then
    kubectl delete -f "https://github.com/kubernetes-sigs/gateway-api-inference-extension/releases/download/${DEMO_GAIE_VERSION}/v1-manifests.yaml" \
        --ignore-not-found 2>/dev/null || true
    ok "GAIE CRDs removed"
else
    note "kept (set DEMO_DELETE_GAIE_CRDS=true to remove — they are shared with other llm-d guides)"
fi

# ---------------------------------------------------------------
step "Remaining state"
# ---------------------------------------------------------------
kubectl -n "$DEMO_NAMESPACE" get pods 2>/dev/null | sed 's/^/  /' || true
echo ""
echo "  ResourceClaims:"
kubectl -n "$DEMO_NAMESPACE" get resourceclaim 2>/dev/null | sed 's/^/  /' || echo "    none"
echo "  ResourceSlices:"
kubectl get resourceslice -l "$DEMO_SLICE_LABEL" 2>/dev/null | sed 's/^/  /' || echo "    none"

echo ""
echo "=== Teardown complete ==="
