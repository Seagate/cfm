#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# start_kv_cache_offload_demo.sh - Bring up vLLM with the CXL KV-cache offload
# region delivered by Kubernetes DRA instead of a hostPath device.
#
# Mirrors the llm-d optimized-baseline bring-up with one substitution: the DAX
# device is not hard-passed. Both vLLM replicas
# consume a single shared ResourceClaim; the cfm dra-plugin composes a region on
# the CMA blade, maps it to every consuming node's blade port, and each node's
# cxl-host materializes a device_dax node plus a CDI spec the kubelet injects.
#
# Self-contained: from a bare cluster this deploys the CFM DRA stack (cfm-service,
# dra-plugin, cxl-host) via the bundled deploy.sh, then
# the NVIDIA device plugin, the claim, and vLLM.
#
# Usage:
#   bash scripts/demo/start_kv_cache_offload_demo.sh
#
#   DEMO_DEPLOY_CFM_STACK=false bash scripts/demo/start_kv_cache_offload_demo.sh   # CFM already up
#   DEMO_SKIP_PREFLIGHT=true    bash scripts/demo/start_kv_cache_offload_demo.sh   # skip check_cluster.sh
#
# See README.md for the full variable table, and config/demo-params.sh for defaults.
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

source "$SCRIPT_DIR/config/demo-params.sh"

step() { echo ""; echo "=== $* ==="; }
ok()   { echo "  [OK] $*"; }
note() { echo "  [--] $*"; }
warn() { echo "  [WARN] $*"; }
die()  { echo "  [FAIL] $*" >&2; exit 1; }

echo "=== vLLM KV-cache offload & reuse demo (DAX via DRA) ==="
echo "  Namespace   : $DEMO_NAMESPACE"
echo "  Nodes       : $DEMO_WORKER_NODES"
echo "  Claim       : $DEMO_CLAIM_NAME  ${DEMO_CLAIM_CAPACITY_MIB} MiB  share-count=${DEMO_CLAIM_SHARE_COUNT}"
echo "  vLLM        : ${DEMO_VLLM_IMAGE}:${DEMO_VLLM_IMAGE_TAG}  x${DEMO_VLLM_REPLICAS}"
echo "  Model       : $DEMO_MODEL_PATH"
echo "  CFM stack   : deploy=$DEMO_DEPLOY_CFM_STACK"

# ---------------------------------------------------------------
step "1. Preflight"
# ---------------------------------------------------------------
if [ "${DEMO_SKIP_PREFLIGHT:-false}" = "true" ]; then
    note "skipped (DEMO_SKIP_PREFLIGHT=true)"
else
    # Warnings are expected on a bare cluster (no device plugin yet, no CFM
    # stack), so only a hard failure stops us.
    if bash "$SCRIPT_DIR/check_cluster.sh"; then
        ok "preflight passed"
    else
        die "preflight reported failures; fix them or re-run with DEMO_SKIP_PREFLIGHT=true"
    fi
fi

# ---------------------------------------------------------------
step "2. Namespace"
# ---------------------------------------------------------------
kubectl create namespace "$DEMO_NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
ok "namespace $DEMO_NAMESPACE ready"

# ---------------------------------------------------------------
step "3. Secrets"
# ---------------------------------------------------------------
# Registry pull secret. Same name the CFM stack's deploy.sh uses, so one secret
# serves both the CFM images and the vLLM image from the same registry.
kubectl -n "$DEMO_NAMESPACE" create secret docker-registry "$DEMO_PULL_SECRET" \
    --docker-server="$DEMO_REGISTRY" \
    --docker-username="$DEMO_REGISTRY_USER" \
    --docker-password="$DEMO_REGISTRY_PASSWORD" \
    --docker-email="$DEMO_REGISTRY_EMAIL" \
    --dry-run=client -o yaml | kubectl apply -f -
ok "pull secret $DEMO_PULL_SECRET"

# A dummy HF token is fine: the model comes from the local share and the pod sets
# TRANSFORMERS_OFFLINE/HF_HUB_OFFLINE. The secret must exist regardless because
# the deployment references it.
kubectl -n "$DEMO_NAMESPACE" create secret generic llm-d-hf-token \
    --from-literal=HF_TOKEN="$DEMO_HF_TOKEN" \
    --dry-run=client -o yaml | kubectl apply -f -
ok "secret llm-d-hf-token"

# ---------------------------------------------------------------
step "4. CFM DRA stack (cfm-service, dra-plugin, cxl-host)"
# ---------------------------------------------------------------
if [ "$DEMO_DEPLOY_CFM_STACK" = "true" ]; then
    [ -f "$SCRIPT_DIR/deploy.sh" ] \
        || die "$SCRIPT_DIR/deploy.sh not found"

    # deploy.sh owns the cfm-service/cxl-host manifests, the datastore PV, and
    # the appliance/blade/host registration against the BMC. Translate our
    # DEMO_* names into the DRA_* ones it reads.
    DRA_NAMESPACE="$DEMO_NAMESPACE" \
    DRA_CFM_SERVICE_IMAGE="$DEMO_CFM_SERVICE_IMAGE" \
    DRA_DRA_PLUGIN_IMAGE="$DEMO_DRA_PLUGIN_IMAGE" \
    DRA_CXL_HOST_IMAGE="$DEMO_CXL_HOST_IMAGE" \
    DRA_CFM_REGISTRY="$DEMO_REGISTRY" \
    DRA_CFM_REGISTRY_USER="$DEMO_REGISTRY_USER" \
    DRA_CFM_REGISTRY_PASSWORD="$DEMO_REGISTRY_PASSWORD" \
    DRA_BMC_IP="$DEMO_BMC_IP" \
    DRA_BMC_USER="$DEMO_BMC_USER" \
    DRA_BMC_PASSWORD="$DEMO_BMC_PASSWORD" \
    DRA_DEPLOY_CXL_HOST=true \
    DRA_LABEL_NODES=true \
        bash "$SCRIPT_DIR/deploy.sh"
    ok "CFM DRA stack deployed and registered"
else
    note "skipped (DEMO_DEPLOY_CFM_STACK=false) — assuming cfm-service/dra-plugin/cxl-host are up and registered"
fi

# The cxl-host DaemonSet only schedules onto labelled nodes; make sure the GPU
# workers are labelled even when the auto-discovery in deploy.sh missed them
# (it looks for existing DAX devices, and regions are materialized on demand).
for node in $DEMO_WORKER_NODES; do
    kubectl label node "$node" "${DEMO_CXL_NODE_LABEL}=true" --overwrite >/dev/null
done
ok "workers labelled ${DEMO_CXL_NODE_LABEL}=true"

# ---------------------------------------------------------------
step "5. DeviceClass"
# ---------------------------------------------------------------
# Cluster-scoped and referenced by name from the claim. Nothing in the CFM suite
# creates it, so a missing DeviceClass shows up as a permanently pending claim.
kubectl apply -f "$SCRIPT_DIR/manifests/deviceclass.yaml"
ok "DeviceClass $DEMO_DEVICE_CLASS applied"

# ---------------------------------------------------------------
step "6. Wait for the dra-plugin to publish ResourceSlices"
# ---------------------------------------------------------------
# The claim cannot be allocated until a slice advertises the blade. Waiting here
# turns "pod Pending forever" into a clear failure at the right step.
SLICE_READY=false
for _ in $(seq 1 "$DEMO_CLAIM_TIMEOUT"); do
    if kubectl get resourceslice -l "$DEMO_SLICE_LABEL" \
        -o jsonpath='{.items[0].metadata.name}' >/dev/null 2>&1; then
        SLICE_NAME=$(kubectl get resourceslice -l "$DEMO_SLICE_LABEL" \
            -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || echo "")
        if [ -n "$SLICE_NAME" ]; then
            SLICE_READY=true
            break
        fi
    fi
    sleep 1
done

if [ "$SLICE_READY" != "true" ]; then
    echo ""
    echo "  dra-plugin logs:"
    kubectl -n "$DEMO_NAMESPACE" logs -l app=dra-plugin --tail=30 2>/dev/null | sed 's/^/    /' || true
    die "no ResourceSlice published within ${DEMO_CLAIM_TIMEOUT}s — is an appliance/blade registered with cfm-service?"
fi
ok "ResourceSlice published: $SLICE_NAME"

# A slice with spec.nodeName pins all consumers of a claim to one node, which
# breaks the shared-claim demo. Fail loudly rather than 30 minutes later.
PINNED_NODE=$(kubectl get resourceslice "$SLICE_NAME" \
    -o jsonpath='{.spec.nodeName}' 2>/dev/null || echo "")
if [ -n "$PINNED_NODE" ]; then
    die "ResourceSlice $SLICE_NAME sets spec.nodeName=$PINNED_NODE — it is node-pinned, so both replicas would be forced onto one node. Rebuild and redeploy the dra-plugin image."
fi
SLICE_NODES=$(kubectl get resourceslice "$SLICE_NAME" \
    -o jsonpath='{.spec.nodeSelector.nodeSelectorTerms[0].matchExpressions[0].values}' 2>/dev/null || echo "")
ok "slice is cluster-scoped over nodes: $SLICE_NODES"

# ---------------------------------------------------------------
step "7. NVIDIA device plugin"
# ---------------------------------------------------------------
helm repo add nvdp https://nvidia.github.io/k8s-device-plugin >/dev/null 2>&1 || true
helm repo update >/dev/null
helm upgrade -i nvdp nvdp/nvidia-device-plugin \
    --namespace nvidia-device-plugin --create-namespace >/dev/null
ok "nvidia-device-plugin installed"

# The plugin's default nodeAffinity wants this label, normally set by NFD or the
# GPU Operator. Without it the DaemonSet never schedules.
for node in $DEMO_WORKER_NODES; do
    kubectl label node "$node" nvidia.com/gpu.present=true --overwrite >/dev/null
done
ok "workers labelled nvidia.com/gpu.present=true"

echo "  waiting for GPUs to register..."
GPU_READY=0
for _ in $(seq 1 120); do
    GPU_READY=0
    for node in $DEMO_WORKER_NODES; do
        GPU=$(kubectl get node "$node" \
            -o jsonpath='{.status.allocatable.nvidia\.com/gpu}' 2>/dev/null || echo "0")
        if [ -n "$GPU" ] && [ "$GPU" != "0" ]; then
            GPU_READY=$((GPU_READY + 1))
        fi
    done
    [ "$GPU_READY" -ge "$DEMO_VLLM_REPLICAS" ] && break
    sleep 2
done
if [ "$GPU_READY" -ge "$DEMO_VLLM_REPLICAS" ]; then
    ok "$GPU_READY node(s) advertising nvidia.com/gpu"
else
    die "only $GPU_READY node(s) advertise nvidia.com/gpu but $DEMO_VLLM_REPLICAS replica(s) each need one"
fi

# ---------------------------------------------------------------
step "8. Shared ResourceClaim"
# ---------------------------------------------------------------
# Applied before the Deployment so the claim object exists when the scheduler
# first considers the pods. Allocation itself only happens once a pod references
# it — DRA allocates on demand, not on claim creation.
sed -e "s|__NAME__|${DEMO_CLAIM_NAME}|g" \
    -e "s|__NAMESPACE__|${DEMO_NAMESPACE}|g" \
    -e "s|__CAPACITY_MIB__|${DEMO_CLAIM_CAPACITY_MIB}|g" \
    -e "s|__SHARE_COUNT__|${DEMO_CLAIM_SHARE_COUNT}|g" \
    -e "s|__QOS__|${DEMO_CLAIM_QOS}|g" \
    -e "s|__DEVICE_CLASS__|${DEMO_DEVICE_CLASS}|g" \
    "$SCRIPT_DIR/manifests/resourceclaim.yaml" \
    | kubectl apply -f -
ok "ResourceClaim $DEMO_CLAIM_NAME applied"

# ---------------------------------------------------------------
step "9. vLLM decode deployment"
# ---------------------------------------------------------------
# Render, then substitute the values that must stay in step with demo-params.sh.
# The claim name and model path also appear in the vendored YAML defaults so the
# directory still works with a plain `kubectl apply -k`.
kubectl kustomize "$SCRIPT_DIR/vllm-kv" \
    | sed -e "s|vllm-cxl-kv-shared|${DEMO_CLAIM_NAME}|g" \
          -e "s|${DEMO_MODEL_PATH_DEFAULT}|${DEMO_MODEL_PATH}|g" \
          -e "s|your-registry.example.com/project/llm-d-kv-cache:latest|${DEMO_VLLM_IMAGE}:${DEMO_VLLM_IMAGE_TAG}|g" \
          -e "s|name: cfm-registry-secret|name: ${DEMO_PULL_SECRET}|g" \
          -e "s|__MODEL_HOST_DIR__|${DEMO_MODEL_HOST_DIR}|g" \
    | kubectl apply -n "$DEMO_NAMESPACE" -f -
ok "vLLM manifests applied"

if [ "$DEMO_VLLM_REPLICAS" != "2" ]; then
    kubectl -n "$DEMO_NAMESPACE" scale deployment "$DEMO_VLLM_DEPLOYMENT" \
        --replicas="$DEMO_VLLM_REPLICAS" >/dev/null
    ok "scaled to $DEMO_VLLM_REPLICAS replica(s)"
fi

# ---------------------------------------------------------------
step "10. Wait for the claim to be allocated"
# ---------------------------------------------------------------
# This is the step that proves the DRA path worked end to end: the scheduler
# allocated from the slice, the dra-plugin composed a region via cfm-service, and
# cxl-host materialized DAX on each mapped node.
ALLOCATED=false
for _ in $(seq 1 "$DEMO_CLAIM_TIMEOUT"); do
    ALLOC=$(kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" \
        -o jsonpath='{.status.allocation}' 2>/dev/null || echo "")
    if [ -n "$ALLOC" ] && [ "$ALLOC" != "{}" ]; then
        ALLOCATED=true
        break
    fi
    sleep 1
done

if [ "$ALLOCATED" != "true" ]; then
    echo ""
    echo "  claim:"
    kubectl -n "$DEMO_NAMESPACE" describe resourceclaim "$DEMO_CLAIM_NAME" 2>/dev/null \
        | sed 's/^/    /' || true
    echo "  pod events:"
    kubectl -n "$DEMO_NAMESPACE" get events --field-selector type=Warning \
        --sort-by=.lastTimestamp 2>/dev/null | tail -20 | sed 's/^/    /' || true
    die "ResourceClaim $DEMO_CLAIM_NAME was not allocated within ${DEMO_CLAIM_TIMEOUT}s"
fi
ok "claim allocated"

MEMORY_ID=""
for _ in $(seq 1 30); do
    MEMORY_ID=$(kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" \
        -o jsonpath='{.status.devices[0].data.memoryId}' 2>/dev/null || echo "")
    [ -n "$MEMORY_ID" ] && break
    sleep 1
done
[ -n "$MEMORY_ID" ] && ok "CFM memory region: $MEMORY_ID"

# ---------------------------------------------------------------
step "11. Wait for the vLLM rollout"
# ---------------------------------------------------------------
echo "  (model load + torch.compile; up to ${DEMO_VLLM_TIMEOUT}s)"
if kubectl rollout status "deployment/$DEMO_VLLM_DEPLOYMENT" \
    -n "$DEMO_NAMESPACE" --timeout="${DEMO_VLLM_TIMEOUT}s"; then
    ok "vLLM ready"
else
    echo ""
    kubectl -n "$DEMO_NAMESPACE" get pods -l llm-d.ai/role=decode -o wide | sed 's/^/    /'
    echo "  recent logs:"
    kubectl -n "$DEMO_NAMESPACE" logs -l llm-d.ai/role=decode --tail=40 2>/dev/null \
        | sed 's/^/    /' || true
    die "vLLM rollout did not complete within ${DEMO_VLLM_TIMEOUT}s"
fi

# ---------------------------------------------------------------
step "12. Discover vLLM pod endpoints"
# ---------------------------------------------------------------
# Discover the running vLLM pods and their nodes so the verify script can
# reach them directly (no router). Per-replica NodePort services are exposed
# so the KV-reuse test can target specific pods.
VLLM_POD_LIST=$(kubectl -n "$DEMO_NAMESPACE" get pods -l llm-d.ai/role=decode \
    --field-selector status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || echo "")
if [ -z "$VLLM_POD_LIST" ]; then
    die "no Running vLLM pods found — check step 11"
fi

# Create per-replica NodePort services for targeted requests (KV-reuse test).
VLLM_URLS=()
POD_INDEX=0
for pod in $VLLM_POD_LIST; do
    SVC="vllm-replica-${POD_INDEX}"
    # Clean up any leftover service from a prior run.
    kubectl -n "$DEMO_NAMESPACE" delete service "$SVC" --ignore-not-found >/dev/null 2>&1 || true
    # Tag the pod and create a matching service.
    kubectl -n "$DEMO_NAMESPACE" label pod "$pod" \
        "llm-d.ai/replica-index=${POD_INDEX}" --overwrite >/dev/null 2>&1 || true
    kubectl -n "$DEMO_NAMESPACE" expose pod "$pod" \
        --name="$SVC" \
        --port=8000 \
        --target-port=8000 \
        --type=NodePort \
        >/dev/null 2>&1 || true

    NODE_PORT=""
    for _ in $(seq 1 30); do
        NODE_PORT=$(kubectl -n "$DEMO_NAMESPACE" get service "$SVC" \
            -o jsonpath='{.spec.ports[0].nodePort}' 2>/dev/null || echo "")
        [ -n "$NODE_PORT" ] && break
        sleep 1
    done
    if [ -n "$NODE_PORT" ]; then
        POD_NODE=$(kubectl -n "$DEMO_NAMESPACE" get pod "$pod" \
            -o jsonpath='{.spec.nodeName}' 2>/dev/null || echo "")
        WORKER_IP=$(kubectl get node "$POD_NODE" \
            -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || echo "")
        [ -n "$WORKER_IP" ] || WORKER_IP="$POD_NODE"
        VLLM_URLS+=("http://${WORKER_IP}:${NODE_PORT}")
        ok "replica ${POD_INDEX} ($pod on $POD_NODE) at http://${WORKER_IP}:${NODE_PORT}"
    else
        warn "could not get NodePort for replica ${POD_INDEX} ($SVC)"
    fi
    POD_INDEX=$((POD_INDEX + 1))
done

if [ ${#VLLM_URLS[@]} -eq 0 ]; then
    die "could not expose any vLLM replica via NodePort"
fi

# ---------------------------------------------------------------
step "13. Verify"
# ---------------------------------------------------------------
VLLM_URLS="${VLLM_URLS[*]}" bash "$SCRIPT_DIR/verify_kv_cache_offload_demo.sh"

echo ""
echo "=== Demo is up ==="
for i in $(seq 0 $(( ${#VLLM_URLS[@]} - 1 ))); do
    echo "  vLLM replica ${i} : ${VLLM_URLS[$i]}"
done
echo "  Model           : $DEMO_MODEL_PATH"
echo "  Shared region   : ${MEMORY_ID:-unknown} (${DEMO_CLAIM_CAPACITY_MIB} MiB, share-count ${DEMO_CLAIM_SHARE_COUNT})"
echo ""
echo "  Re-run the checks : bash scripts/demo/verify_kv_cache_offload_demo.sh"
echo "  Tear down         : bash scripts/demo/stop_kv_cache_offload_demo.sh"
