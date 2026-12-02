#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# deploy.sh - Deploy cfm-service, dra-plugin, and cxl-host to the K8s cluster.
#
# Prerequisites:
#   - kubectl configured with admin access to a K8s cluster with DRA support
#   - Three Docker images (cfm-service, dra-plugin, cxl-host) pushed to registry
#   - Cluster nodes can reach the private image registry
#   - CMA blade BMC is reachable from the cluster network
#
# Environment variables (all optional, see config/demo-params.sh for defaults):
#   DEMO_NAMESPACE            - K8s namespace (default: cfm-system)
#   DEMO_CFM_SERVICE_IMAGE    - Docker image for cfm-service
#   DEMO_DRA_PLUGIN_IMAGE     - Docker image for dra-plugin
#   DEMO_CXL_HOST_IMAGE       - Docker image for cxl-host
#   DEMO_REGISTRY              - Private registry host:port
#   DEMO_REGISTRY_USER         - Registry username
#   DEMO_REGISTRY_PASSWORD     - Registry password/token
#   DEMO_BMC_IP                - BMC IP address of the CMA blade
#   DEMO_BMC_USER              - BMC username
#   DEMO_BMC_PASSWORD          - BMC password
#   DRA_DEPLOY_CXL_HOST        - Set to "true" to deploy cxl-host DaemonSet (default: true)
#   DRA_LABEL_NODES            - Set to "true" to auto-label CXL-capable nodes (default: true)
#
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MANIFESTS="$SCRIPT_DIR/manifests"

# Load demo parameters
source "$SCRIPT_DIR/config/demo-params.sh"

# Defaults for cxl-host credentials (not in demo-params.sh)
CXL_HOST_USER="${CXL_HOST_USER:-admin}"
CXL_HOST_PASSWORD="${CXL_HOST_PASSWORD:-your-cxl-host-password}"

# Stable identifiers for appliance/blade registration.
# Defaults are defined in config/demo-params.sh (DEMO_APPLIANCE_ID / DEMO_BLADE_ID).
# deploy.sh historically used APPLIANCE_ID / BLADE_ID; keep backward compat.
APPLIANCE_ID="${APPLIANCE_ID:-${DEMO_APPLIANCE_ID}}"
BLADE_ID="${BLADE_ID:-${DEMO_BLADE_ID}}"

echo "=== Deploying CFM DRA infrastructure to K8s ==="
echo "  Namespace     : $DEMO_NAMESPACE"
echo "  cfm-service   : $DEMO_CFM_SERVICE_IMAGE"
echo "  dra-plugin    : $DEMO_DRA_PLUGIN_IMAGE"
echo "  cxl-host      : $DEMO_CXL_HOST_IMAGE"
echo "  BMC IP        : $DEMO_BMC_IP"
echo "  Deploy CXL    : ${DRA_DEPLOY_CXL_HOST:-true}"
echo ""

# ---------------------------------------------------------------
# Step 1: Verify cluster connectivity
# ---------------------------------------------------------------
echo "--- Verifying cluster connectivity ---"
if ! kubectl cluster-info &>/dev/null; then
    echo "  [FAIL] Cannot connect to K8s cluster"
    echo "  [INFO] Check: kubectl config current-context"
    exit 1
fi
CURRENT_CONTEXT=$(kubectl config current-context 2>/dev/null || echo "unknown")
echo "  [OK] Connected to cluster (context: $CURRENT_CONTEXT)"

# Verify admin permissions
if ! kubectl auth can-i create namespace &>/dev/null; then
    echo "  [WARN] Current context may not have admin permissions"
fi

# ---------------------------------------------------------------
# Step 2: Create namespace
# ---------------------------------------------------------------
echo "--- Creating namespace ---"
kubectl create namespace "$DEMO_NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
echo "  [OK] Namespace $DEMO_NAMESPACE ready"

# ---------------------------------------------------------------
# Step 3: Ensure hostPath PV exists for cfm-service datastore
# ---------------------------------------------------------------
echo "--- Ensuring hostPath PV for cfm-service datastore ---"

# Clean up stale PV/PVC bindings from previous deployments.
# A retained PV with an old claimRef will refuse to bind to a new PVC.
PVC_EXISTS=$(kubectl -n "$DEMO_NAMESPACE" get persistentvolumeclaim cfm-datastore-pvc -o name 2>/dev/null || echo "")
if [ -n "$PVC_EXISTS" ]; then
    # Force-remove finalizers first, then delete — prevents hanging on Terminating PVCs
    kubectl -n "$DEMO_NAMESPACE" patch pvc cfm-datastore-pvc \
        -p '{"metadata":{"finalizers":null}}' --type=merge 2>/dev/null || true
    sleep 1
    kubectl -n "$DEMO_NAMESPACE" delete persistentvolumeclaim cfm-datastore-pvc --ignore-not-found=true --timeout=10s 2>/dev/null || true
    echo "  [OK] Stale PVC cfm-datastore-pvc removed"
fi

PV_EXISTS=$(kubectl get persistentvolume cfm-datastore-pv -o name 2>/dev/null || echo "")
if [ -n "$PV_EXISTS" ]; then
    # Force-remove finalizers first, then delete
    kubectl patch pv cfm-datastore-pv \
        -p '{"metadata":{"finalizers":null}}' --type=merge 2>/dev/null || true
    sleep 1
    kubectl delete persistentvolume cfm-datastore-pv --ignore-not-found=true --timeout=10s 2>/dev/null || true
    echo "  [OK] Stale PV cfm-datastore-pv removed"
fi

# Brief pause to let the API server finish cleanup
sleep 2

kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata:
  name: cfm-datastore-pv
spec:
  capacity:
    storage: 1Gi
  accessModes:
    - ReadWriteOnce
  hostPath:
    path: /var/lib/cfm-datastore
  persistentVolumeReclaimPolicy: Retain
EOF
echo "  [OK] PersistentVolume cfm-datastore-pv created"

# ---------------------------------------------------------------
# Step 4: Create image pull secret for private registry
# ---------------------------------------------------------------
echo "--- Creating image pull secret ---"
if [ -z "$DEMO_REGISTRY_PASSWORD" ]; then
    echo "  [WARN] DEMO_REGISTRY_PASSWORD is empty — creating empty secret (may fail if registry requires auth)"
fi

kubectl -n "$DEMO_NAMESPACE" create secret docker-registry "$DEMO_PULL_SECRET" \
    --docker-server="$DEMO_REGISTRY" \
    --docker-username="$DEMO_REGISTRY_USER" \
    --docker-password="$DEMO_REGISTRY_PASSWORD" \
    --dry-run=client -o yaml | kubectl apply -f - 2>/dev/null \
    || kubectl -n "$DEMO_NAMESPACE" create secret docker-registry "$DEMO_PULL_SECRET" \
    --docker-server="$DEMO_REGISTRY" \
    --docker-username="$DEMO_REGISTRY_USER" \
    --docker-password="$DEMO_REGISTRY_PASSWORD" \
    --dry-run=client -o yaml | kubectl replace -f -
echo "  [OK] Image pull secret '$DEMO_PULL_SECRET' created in $DEMO_NAMESPACE"

# ---------------------------------------------------------------
# Step 5: Deploy cfm-service
# ---------------------------------------------------------------
echo "--- Deploying cfm-service ---"
sed -e "s|IMAGE_PLACEHOLDER|${DEMO_CFM_SERVICE_IMAGE}|g" \
    -e "s|__NAMESPACE__|${DEMO_NAMESPACE}|g" "$MANIFESTS/cfm-service.yaml" \
    | kubectl apply -f -
echo "  [OK] cfm-service manifest applied"

# ---------------------------------------------------------------
# Step 6: Deploy dra-plugin RBAC + DaemonSet
# ---------------------------------------------------------------
echo "--- Deploying dra-plugin ---"
kubectl apply -n "$DEMO_NAMESPACE" \
    -f <(sed "s|__NAMESPACE__|${DEMO_NAMESPACE}|g" "$MANIFESTS/dra-plugin-rbac.yaml")
echo "  [OK] dra-plugin RBAC applied"

# Note: the DeviceClass is created by start_kv_cache_offload_demo.sh from
# manifests/deviceclass.yaml — not here.

sed -e "s|IMAGE_PLACEHOLDER|${DEMO_DRA_PLUGIN_IMAGE}|g" \
    -e "s|__NAMESPACE__|${DEMO_NAMESPACE}|g" "$MANIFESTS/dra-plugin.yaml" \
    | kubectl apply -f -
echo "  [OK] dra-plugin DaemonSet applied"

# ---------------------------------------------------------------
# Step 7: Deploy cxl-host DaemonSet (enabled by default)
# ---------------------------------------------------------------
if [ "${DRA_DEPLOY_CXL_HOST:-true}" = "true" ]; then
    echo "--- Deploying cxl-host DaemonSet ---"
    if [ "${DRA_LABEL_NODES:-true}" = "true" ]; then
        # Label the known worker nodes so the cxl-host DaemonSet schedules on them.
        # start_kv_cache_offload_demo.sh also force-labels DEMO_WORKER_NODES, so this is
        # idempotent. When deploy.sh runs standalone, DEMO_WORKER_NODES from
        # demo-params.sh provides the node list.
        for node in ${DEMO_WORKER_NODES:-}; do
            kubectl label node "$node" "${DEMO_CXL_NODE_LABEL}=true" --overwrite >/dev/null 2>&1 || true
        done
        echo "  [OK] Workers labelled ${DEMO_CXL_NODE_LABEL}=true"
    fi
    sed -e "s|IMAGE_PLACEHOLDER|${DEMO_CXL_HOST_IMAGE}|g" \
        -e "s|__NAMESPACE__|${DEMO_NAMESPACE}|g" "$MANIFESTS/cxl-host.yaml" \
        | kubectl apply -f -
    echo "  [OK] cxl-host DaemonSet applied"
else
    echo "  [--] Skipping cxl-host deployment (set DRA_DEPLOY_CXL_HOST=true to enable)"
fi

# ---------------------------------------------------------------
# Step 8: Wait for cfm-service to be ready
# ---------------------------------------------------------------
echo "--- Waiting for cfm-service ---"
if kubectl -n "$DEMO_NAMESPACE" wait --for=condition=available deployment/cfm-service \
    --timeout="${DEMO_CLAIM_TIMEOUT}s" 2>/dev/null; then
    echo "  [OK] cfm-service is available"
else
    echo "  [WARN] cfm-service readiness timed out, checking pod status..."
    kubectl -n "$DEMO_NAMESPACE" get pods -l app=cfm-service
    kubectl -n "$DEMO_NAMESPACE" logs -l app=cfm-service --tail=50
fi

# ---------------------------------------------------------------
# Step 9: Wait for dra-plugin to be ready
# ---------------------------------------------------------------
echo "--- Waiting for dra-plugin ---"
if kubectl -n "$DEMO_NAMESPACE" wait --for=condition=Ready pods -l app=dra-plugin \
    --timeout="${DEMO_CLAIM_TIMEOUT}s" 2>/dev/null; then
    echo "  [OK] dra-plugin is available"
else
    echo "  [WARN] dra-plugin readiness timed out, checking pod status..."
    kubectl -n "$DEMO_NAMESPACE" get pods -l app=dra-plugin
fi

# ---------------------------------------------------------------
# Step 10: Wait for cxl-host to be ready (if deployed)
# ---------------------------------------------------------------
if [ "${DRA_DEPLOY_CXL_HOST:-true}" = "true" ]; then
    echo "--- Waiting for cxl-host ---"
    if kubectl -n "$DEMO_NAMESPACE" wait --for=condition=Ready pods -l app=cxl-host \
        --timeout="${DEMO_CLAIM_TIMEOUT}s" 2>/dev/null; then
        echo "  [OK] cxl-host is available"
    else
        echo "  [WARN] cxl-host readiness timed out, checking pod status..."
        kubectl -n "$DEMO_NAMESPACE" get pods -l app=cxl-host
    fi
fi

# ---------------------------------------------------------------
# Helper: run curl inside the cfm-service pod (in-cluster access)
# ---------------------------------------------------------------
# Usage: CFM_CURL <method> <path> [body_json]
# Prints the response body; HTTP status is available via $? wrapper.
CFM_EXEC="kubectl -n $DEMO_NAMESPACE exec -c cfm-service deployment/cfm-service -- curl -sk --max-time 300"

# ---------------------------------------------------------------
# Step 11: Register CMA blade BMC with cfm-service
# ---------------------------------------------------------------
echo "--- Registering CMA blade BMC ---"

# Register appliance (BMC)
echo "--- Registering appliance ---"
APPLIANCE_RESP=$(eval "$CFM_EXEC" -w "\n%{http_code}" -X POST "https://localhost:8080/cfm/v1/appliances" \
    -H "Content-Type: application/json" \
    -d "{
        \"username\": \"$DEMO_BMC_USER\",
        \"password\": \"$DEMO_BMC_PASSWORD\",
        \"ipAddress\": \"$DEMO_BMC_IP\",
        \"port\": 443,
        \"protocol\": \"https\",
        \"insecure\": $DEMO_BMC_INSECURE,
        \"customId\": \"$APPLIANCE_ID\"
    }" \
    2>/dev/null || true)

APPL_HTTP=$(echo "$APPLIANCE_RESP" | tail -1)
APPL_BODY=$(echo "$APPLIANCE_RESP" | sed '$d')

if [ "$APPL_HTTP" = "201" ] && [ -n "$APPL_BODY" ]; then
    APPLIANCE_ID=$(echo "$APPL_BODY" | python3 -c "import sys,json; print(json.load(sys.stdin).get('id',''))" 2>/dev/null || echo "")
    if [ -n "$APPLIANCE_ID" ]; then
        echo "  [OK] Appliance registered: $APPLIANCE_ID"
    else
        echo "  [FAIL] Appliance registration returned no ID"
        exit 1
    fi
elif [ "$APPL_HTTP" = "409" ] || [ "$APPL_HTTP" = "200" ]; then
    echo "  [--] Appliance may already exist — looking it up"
    APPL_LIST=$(eval "$CFM_EXEC" -s "https://localhost:8080/cfm/v1/appliances" 2>/dev/null || echo "")
    APPLIANCE_ID=$(echo "$APPL_LIST" | python3 -c "
import sys, json
data = json.load(sys.stdin)
members = data.get('members', [])
for m in members:
    if m.get('customId') == '$APPLIANCE_ID':
        print(m['uri'].split('/')[-1])
        break
else:
    if members:
        print(members[0]['uri'].split('/')[-1])
" 2>/dev/null || echo "")
    if [ -n "$APPLIANCE_ID" ]; then
        echo "  [OK] Found existing appliance: $APPLIANCE_ID"
    else
        echo "  [FAIL] Could not find existing appliance"
        exit 1
    fi
else
    echo "  [FAIL] Appliance registration failed (HTTP $APPL_HTTP)"
    echo "  Response: $APPL_BODY"
    exit 1
fi

# ---------------------------------------------------------------
# Step 12: Register blade under the appliance
# ---------------------------------------------------------------
echo ""
echo "--- Registering blade under appliance ---"
BLADE_RESP=$(eval "$CFM_EXEC" -w "\n%{http_code}" -X POST "https://localhost:8080/cfm/v1/appliances/$APPLIANCE_ID/blades" \
    -H "Content-Type: application/json" \
    -d "{
        \"username\": \"$DEMO_BMC_USER\",
        \"password\": \"$DEMO_BMC_PASSWORD\",
        \"ipAddress\": \"$DEMO_BMC_IP\",
        \"port\": 443,
        \"protocol\": \"https\",
        \"insecure\": $DEMO_BMC_INSECURE,
        \"customId\": \"$BLADE_ID\"
    }" \
    2>/dev/null || true)

BLADE_HTTP=$(echo "$BLADE_RESP" | tail -1)
BLADE_BODY=$(echo "$BLADE_RESP" | sed '$d')

if [ "$BLADE_HTTP" = "201" ] && [ -n "$BLADE_BODY" ]; then
    BLADE_ID=$(echo "$BLADE_BODY" | python3 -c "import sys,json; print(json.load(sys.stdin).get('id',''))" 2>/dev/null || echo "")
    if [ -n "$BLADE_ID" ]; then
        echo "  [OK] Blade registered: $BLADE_ID"
    else
        echo "  [FAIL] Blade registration returned no ID"
        exit 1
    fi
elif [ "$BLADE_HTTP" = "409" ] || [ "$BLADE_HTTP" = "200" ] || [ "$BLADE_HTTP" = "500" ]; then
    echo "  [--] Blade may already exist — looking it up"
    BLADE_LIST=$(eval "$CFM_EXEC" -s "https://localhost:8080/cfm/v1/appliances/$APPLIANCE_ID/blades" 2>/dev/null || echo "")
    BLADE_ID=$(echo "$BLADE_LIST" | python3 -c "
import sys, json
data = json.load(sys.stdin)
members = data.get('members', [])
for m in members:
    if m.get('customId') == '$BLADE_ID':
        print(m['uri'].split('/')[-1])
        break
else:
    if members:
        print(members[0]['uri'].split('/')[-1])
" 2>/dev/null || echo "")
    if [ -n "$BLADE_ID" ]; then
        echo "  [OK] Found existing blade: $BLADE_ID"
    else
        echo "  [FAIL] Could not find existing blade"
        exit 1
    fi
else
    echo "  [FAIL] Blade registration failed (HTTP $BLADE_HTTP)"
    echo "  Response: $BLADE_BODY"
    exit 1
fi

# ---------------------------------------------------------------
# Step 13: Register cxl-host daemons as hosts with cfm-service
# ---------------------------------------------------------------
echo ""
echo "--- Registering cxl-host daemons as hosts ---"

HOST_COUNT=0
if [ "${DRA_DEPLOY_CXL_HOST:-true}" = "true" ]; then
    CXL_PODS=$(kubectl -n "$DEMO_NAMESPACE" get pods -l app=cxl-host -o jsonpath='{.items[*].spec.nodeName}' 2>/dev/null || echo "")
    if [ -n "$CXL_PODS" ]; then
        for node in $CXL_PODS; do
            # cxl-host runs on the node with hostNetwork, port 80
            NODE_IP=$(kubectl get node "$node" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || echo "")
            if [ -n "$NODE_IP" ]; then
                echo "  Registering host ($node) at $NODE_IP:80 ..."
                HOST_RESP=$(eval "$CFM_EXEC" -w "\n%{http_code}" -X POST "https://localhost:8080/cfm/v1/hosts" \
                    -H "Content-Type: application/json" \
                    -d "{
                        \"username\": \"$CXL_HOST_USER\",
                        \"password\": \"$CXL_HOST_PASSWORD\",
                        \"ipAddress\": \"$NODE_IP\",
                        \"port\": 80,
                        \"protocol\": \"http\",
                        \"customId\": \"$node\"
                    }" \
                    2>/dev/null || true)

                HOST_HTTP=$(echo "$HOST_RESP" | tail -1)
                HOST_BODY=$(echo "$HOST_RESP" | sed '$d')

                if [ "$HOST_HTTP" = "201" ] && [ -n "$HOST_BODY" ]; then
                    HOST_ID=$(echo "$HOST_BODY" | python3 -c "import sys,json; print(json.load(sys.stdin).get('id',''))" 2>/dev/null || echo "")
                    echo "  [OK] Host registered: $HOST_ID (node: $node, IP: $NODE_IP)"
                elif [ "$HOST_HTTP" = "409" ] || [ "$HOST_HTTP" = "200" ]; then
                    echo "  [--] Host $node may already exist — using customId: $node"
                else
                    echo "  [WARN] Host registration returned HTTP $HOST_HTTP for node $node"
                fi
                HOST_COUNT=$((HOST_COUNT + 1))
            else
                echo "  [WARN] Could not get IP for node $node"
            fi
        done
        echo "  [OK] Total registered hosts: $HOST_COUNT"
    else
        echo "  [WARN] No cxl-host pods found — hosts not registered"
    fi
else
    echo "  [--] Skipping host registration (cxl-host not deployed)"
fi

# ---------------------------------------------------------------
# Step 14: Verify blade resource blocks
# ---------------------------------------------------------------
echo ""
echo "--- Verifying blade resource blocks ---"

if [ -n "$BLADE_ID" ]; then
    RESOURCES=$(eval "$CFM_EXEC" -s "https://localhost:8080/cfm/v1/appliances/$APPLIANCE_ID/blades/$BLADE_ID/resources" 2>/dev/null || echo "")
    RESOURCE_COUNT=$(echo "$RESOURCES" | python3 -c "import sys,json; print(len(json.load(sys.stdin).get('members',[])))" 2>/dev/null || echo "0")
    echo "  [INFO] Blade $BLADE_ID has $RESOURCE_COUNT resource block(s)"
fi

echo ""
echo "=== CFM DRA infrastructure deployed ==="
echo "  Appliance   : $APPLIANCE_ID (BMC at $DEMO_BMC_IP)"
echo "  Blade       : $BLADE_ID"
echo "  Hosts       : $HOST_COUNT registered"
