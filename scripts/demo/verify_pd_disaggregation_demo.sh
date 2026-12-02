#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# verify_pd_disaggregation_demo.sh - Prove the P/D disaggregation demo is doing
# what it claims.
#
# Three parts:
#   A. DAX provenance  — the device in the prefill and decode containers came
#                        from DRA, both roles share one CFM allocation, and the
#                        region the pods see is the one cfm-service composed.
#   B. Inference       — a completion through the llm-d router.
#   C. KV reuse        — the same long prompt twice; assert the CXL transfer
#                        counters show prefill wrote KV to CXL and decode read
#                        it back across nodes.
#
# Safe to re-run: read-only apart from the inference requests themselves.
#
# Usage:
#   bash scripts/demo/verify_pd_disaggregation_demo.sh        # discovers the router
#   DEMO_ROUTER_URL=http://10.0.0.5:31234 bash scripts/demo/verify_pd_disaggregation_demo.sh
#
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/config/demo-params.sh"

PASS=0
FAIL=0
pass() { echo "  [OK]   $*"; PASS=$((PASS + 1)); }
fail() { echo "  [FAIL] $*"; FAIL=$((FAIL + 1)); }
info() { echo "  [--]   $*"; }
section() { echo ""; echo "--- $* ---"; }

echo "=== Verifying the vLLM P/D disaggregation demo ==="

PODS=$(kubectl -n "$DEMO_NAMESPACE" get pods -l llm-d.ai/role=decode \
    --field-selector status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || echo "")
if [ -z "$PODS" ]; then
    echo "  [FAIL] no Running vLLM decode pods in $DEMO_NAMESPACE"
    exit 1
fi
PREFILL_PODS=$(kubectl -n "$DEMO_NAMESPACE" get pods -l llm-d.ai/role=prefill \
    --field-selector status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || echo "")
if [ -z "$PREFILL_PODS" ]; then
    echo "  [FAIL] no Running vLLM prefill pods in $DEMO_NAMESPACE"
    exit 1
fi
# Section A checks the DRA provenance in every model server container.
ALL_PODS="$PODS
$PREFILL_PODS"
ALL_PODS=$(echo "$ALL_PODS" | grep -v '^\s*$' || true)
ALL_POD_COUNT=$(echo "$ALL_PODS" | grep -c .)
info "$ALL_POD_COUNT running model server pod(s) (prefill + decode)"

# ===============================================================
section "A. DAX provenance — the device came from DRA"
# ===============================================================

# What cfm-service composed, as recorded by the dra-plugin in the claim status.
CLAIM_JSON=$(kubectl -n "$DEMO_NAMESPACE" get resourceclaim "$DEMO_CLAIM_NAME" -o json 2>/dev/null || echo "")
if [ -z "$CLAIM_JSON" ]; then
    fail "ResourceClaim $DEMO_CLAIM_NAME not found"
else
    CLAIM_MEMORY_ID=$(echo "$CLAIM_JSON" | python3 -c '
import json,sys
c=json.load(sys.stdin)
for d in c.get("status",{}).get("devices",[]) or []:
    data=d.get("data") or {}
    if data.get("memoryId"): print(data["memoryId"]); break
' 2>/dev/null || echo "")
    CLAIM_ALLOC_ID=$(echo "$CLAIM_JSON" | python3 -c '
import json,sys
c=json.load(sys.stdin)
for d in c.get("status",{}).get("devices",[]) or []:
    data=d.get("data") or {}
    if data.get("allocationId"): print(data["allocationId"]); break
' 2>/dev/null || echo "")
    CLAIM_SIZE_MIB=$(echo "$CLAIM_JSON" | python3 -c '
import json,sys
c=json.load(sys.stdin)
for d in c.get("status",{}).get("devices",[]) or []:
    data=d.get("data") or {}
    if data.get("sizeMiB"): print(data["sizeMiB"]); break
' 2>/dev/null || echo "")

    if [ -n "$CLAIM_MEMORY_ID" ]; then
        pass "claim reports CFM region $CLAIM_MEMORY_ID (allocation $CLAIM_ALLOC_ID, ${CLAIM_SIZE_MIB} MiB)"
    else
        fail "claim status carries no CFM memory region — the dra-plugin never composed anything"
    fi

    # Verify the free-memory finalizer is present. The dra-plugin adds this
    # before composing the region so that claim deletion always triggers a
    # FreeMemory. Its absence means the region would leak on delete.
    FINALIZER_NAME="dra.cfm.seagate.com/free-memory"
    CLAIM_FINALIZERS=$(echo "$CLAIM_JSON" | python3 -c '
import json,sys
f=json.load(sys.stdin).get("metadata",{}).get("finalizers",[])
print(" ".join(f))
' 2>/dev/null || echo "")
    if echo "$CLAIM_FINALIZERS" | grep -qF "$FINALIZER_NAME"; then
        pass "claim carries finalizer $FINALIZER_NAME — region will be freed on deletion"
    else
        fail "claim missing finalizer $FINALIZER_NAME — region would leak on deletion"
        info "  current finalizers: ${CLAIM_FINALIZERS:-<none>}"
    fi

    # Which hosts the region was mapped to. share-count > 1 should list one entry
    # per consuming node, each with its own materialized DAX device path.
    echo "  mapped hosts:"
    echo "$CLAIM_JSON" | python3 -c '
import json,sys
c=json.load(sys.stdin)
for d in c.get("status",{}).get("devices",[]) or []:
    for mh in (d.get("data") or {}).get("mappedHosts",[]) or []:
        print("    host=%-28s bladePort=%-12s dax=%s" % (
            mh.get("hostId","?"), mh.get("bladePortId","?"), mh.get("daxDevice","<none>")))
' 2>/dev/null || echo "    (unparsable)"

    MAPPED_COUNT=$(echo "$CLAIM_JSON" | python3 -c '
import json,sys
c=json.load(sys.stdin)
n=0
for d in c.get("status",{}).get("devices",[]) or []:
    n+=len((d.get("data") or {}).get("mappedHosts",[]) or [])
print(n)
' 2>/dev/null || echo 0)
    if [ "$MAPPED_COUNT" -ge "$DEMO_CLAIM_SHARE_COUNT" ] 2>/dev/null; then
        pass "region mapped to $MAPPED_COUNT host(s), share-count=$DEMO_CLAIM_SHARE_COUNT"
    else
        fail "region mapped to only $MAPPED_COUNT host(s) but share-count=$DEMO_CLAIM_SHARE_COUNT"
    fi

    # The CDI device name the kubelet was told to inject. This is the handoff
    # point between the dra-plugin and the container runtime.
    CDI_NAMES=$(echo "$CLAIM_JSON" | python3 -c '
import json,sys
c=json.load(sys.stdin)
out=[]
for d in c.get("status",{}).get("devices",[]) or []:
    out+= (d.get("data") or {}).get("cdiDevices",[]) or []
print(" ".join(out))
' 2>/dev/null || echo "")
    if [ -n "$CDI_NAMES" ]; then
        pass "CDI device(s) requested from the runtime: $CDI_NAMES"
    else
        fail "no CDI devices in the claim status — containers started without a DAX device"
    fi
fi

# Now the container side. Each pod must have the CDI-injected env vars and a
# real /dev/dax* character device, and all pods must report the SAME allocation.
echo ""
ALLOC_IDS=""
for pod in $ALL_PODS; do
    NODE=$(kubectl -n "$DEMO_NAMESPACE" get pod "$pod" -o jsonpath='{.spec.nodeName}' 2>/dev/null || echo "?")
    echo "  pod $pod (node $NODE):"

    DEV=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
        sh -c 'printf "%s" "${CXL_DAX_DEVICE:-}"' 2>/dev/null || echo "")
    SIZE=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
        sh -c 'printf "%s" "${CXL_DAX_SIZE:-}"' 2>/dev/null || echo "")
    OFFSET=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
        sh -c 'printf "%s" "${CXL_DAX_OFFSET:-}"' 2>/dev/null || echo "")
    ALLOC=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
        sh -c 'printf "%s" "${CFM_ALLOCATION_ID:-}"' 2>/dev/null || echo "")

    if [ -n "$DEV" ]; then
        pass "    CXL_DAX_DEVICE=$DEV  CXL_DAX_SIZE=$SIZE  CXL_DAX_OFFSET=${OFFSET:-?}"
    else
        fail "    CXL_DAX_DEVICE is unset — the CDI spec was not injected into this container"
    fi

    if [ -n "$ALLOC" ]; then
        pass "    CFM_ALLOCATION_ID=$ALLOC"
        ALLOC_IDS="$ALLOC_IDS $ALLOC"
    else
        fail "    CFM_ALLOCATION_ID is unset"
    fi

    # The device node itself. 'c' in the first column of ls -l means a character
    # device, i.e. a real device_dax node rather than a stray regular file.
    if [ -n "$DEV" ]; then
        LS=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
            ls -l "$DEV" 2>/dev/null || echo "")
        if echo "$LS" | grep -q '^c'; then
            pass "    $(echo "$LS" | tr -s ' ')"
        else
            fail "    $DEV is not a character device: ${LS:-<missing>}"
        fi
    fi

    # No hostPath DAX volume should exist — that is the mechanism being replaced.
    HOSTPATH_DAX=$(kubectl -n "$DEMO_NAMESPACE" get pod "$pod" \
        -o jsonpath='{range .spec.volumes[*]}{.hostPath.path}{"\n"}{end}' 2>/dev/null \
        | grep -c 'dax' || true)
    if [ "${HOSTPATH_DAX:-0}" = "0" ]; then
        pass "    no hostPath dax volume — device is DRA-provided, not hard-passed"
    else
        fail "    pod still has a hostPath dax volume; this is not the DRA path"
    fi
done

# The point of a shared claim: one allocation behind prefill and decode.
echo ""
UNIQUE_ALLOCS=$(echo "$ALLOC_IDS" | tr ' ' '\n' | grep -c . || true)
DISTINCT_ALLOCS=$(echo "$ALLOC_IDS" | tr ' ' '\n' | grep . | sort -u | grep -c . || true)
if [ "$DISTINCT_ALLOCS" = "1" ] && [ "$UNIQUE_ALLOCS" = "$ALL_POD_COUNT" ]; then
    pass "all $ALL_POD_COUNT pods share one allocation ID — one region, one KV cache"
elif [ "$DISTINCT_ALLOCS" -gt 1 ] 2>/dev/null; then
    fail "pods report $DISTINCT_ALLOCS different allocation IDs — prefill and decode are NOT sharing a region"
else
    fail "could not read allocation IDs from all $ALL_POD_COUNT pods"
fi

# Cross-check against cfm-service itself, so the claim status is corroborated by
# the component that actually owns the blade.
if [ -n "${CLAIM_MEMORY_ID:-}" ]; then
    CFM_POD=$(kubectl -n "$DEMO_NAMESPACE" get pods -l app=cfm-service \
        -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || echo "")
    if [ -n "$CFM_POD" ]; then
        REGIONS=$(kubectl -n "$DEMO_NAMESPACE" exec "$CFM_POD" -- \
            curl -sk "https://localhost:8080/cfm/v1/appliances/${DEMO_APPLIANCE_ID}/blades/${DEMO_BLADE_ID}/memory" \
            2>/dev/null || echo "")
        if echo "$REGIONS" | grep -q "$CLAIM_MEMORY_ID"; then
            pass "cfm-service still lists region $CLAIM_MEMORY_ID on the blade"
        else
            info "could not confirm region $CLAIM_MEMORY_ID via cfm-service (appliance/blade IDs may differ)"
        fi
    fi
fi

# ===============================================================
section "B. Inference through the llm-d router"
# ===============================================================
ROUTER_URL="${DEMO_ROUTER_URL:-}"
if [ -z "$ROUTER_URL" ]; then
    NODE_PORT=$(kubectl -n "$DEMO_NAMESPACE" get service "$DEMO_EPP_SERVICE" \
        -o jsonpath='{.spec.ports[?(@.name=="http")].nodePort}' 2>/dev/null || echo "")
    FIRST_NODE=$(echo "$DEMO_WORKER_NODES" | awk '{print $1}')
    WORKER_IP=$(kubectl get node "$FIRST_NODE" \
        -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || echo "")
    if [ -n "$NODE_PORT" ] && [ -n "$WORKER_IP" ]; then
        ROUTER_URL="http://${WORKER_IP}:${NODE_PORT}"
    fi
fi

if [ -z "$ROUTER_URL" ]; then
    fail "could not determine the router URL — pass DEMO_ROUTER_URL"
else
    info "router: $ROUTER_URL"

    RESP=$(curl -s --max-time 120 -X POST "${ROUTER_URL}/v1/completions" \
        -H 'Content-Type: application/json' \
        -d "{\"model\": \"${DEMO_MODEL_PATH}\", \"prompt\": \"Hello, how are you today?\", \"max_tokens\": 50}" \
        2>/dev/null || echo "")

    if echo "$RESP" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get("choices") else 1)' 2>/dev/null; then
        pass "completion returned"
        echo "$RESP" | python3 -c '
import json,sys
d=json.load(sys.stdin)
print("  text:", json.dumps(d["choices"][0].get("text","")[:200]))
u=d.get("usage") or {}
print("  usage:", u)
' 2>/dev/null || true
    else
        fail "no completion — response: $(echo "$RESP" | head -c 300)"
    fi
fi

# ===============================================================
section "C. KV reuse from the CXL tier (cross-node P/D)"
# ===============================================================
# With --no-enable-prefix-caching and native offload disabled, the only way a
# prompt's KV is served from CXL is the OffloadingConnector moving blocks across
# the shared CXL region. In the P/D split the prefill pod writes KV to CXL
# (transfer_type=GPU_to_CXL_SHARED_MEMORY) and the decode pod reads it back
# (transfer_type=CXL_SHARED_MEMORY_to_GPU). We assert on those CXL-specific
# transfer types so a native CPU offload counter (GPU_to_CPU / CPU_to_GPU)
# cannot produce a false positive.
#
# Metrics port: the prefill pod's vLLM listens on 8000; in the decode pod the
# disagg sidecar owns 8000 and vLLM moves to 8001.

if [ -z "$ROUTER_URL" ]; then
    info "skipped — no router URL"
else
    # Build the request body once, with python3 doing the JSON quoting. The
    # prompt is long enough to span several 256-token KV blocks, so there is
    # something worth offloading and fetching back, and temperature 0 makes the
    # two runs traverse identical token sequences.
    REQ_BODY=$(python3 -c '
import json, sys
seed = ("Composable memory disaggregation lets a host attach capacity over CXL "
        "rather than owning it outright, so a KV cache can outlive the GPU that "
        "produced it and be shared between model server replicas. ")
print(json.dumps({
    "model": sys.argv[1],
    "prompt": (seed * 24).strip(),
    "max_tokens": 16,
    "temperature": 0,
}))
' "$DEMO_MODEL_PATH" 2>/dev/null || echo "")

    if [ -z "$REQ_BODY" ]; then
        info "python3 unavailable — falling back to a short prompt (weaker KV-reuse signal)"
        REQ_BODY="{\"model\": \"${DEMO_MODEL_PATH}\", \"prompt\": \"Explain CXL memory disaggregation in detail.\", \"max_tokens\": 16, \"temperature\": 0}"
    fi

    # Sum a CXL-specific vLLM byte counter across the given pods on the given
    # metrics port, filtered by transfer_type. Matches only the CXL_SHARED_MEMORY
    # transfer types, so a native CPU offload counter cannot inflate the total.
    cxl_bytes() {
        local port="$1" ttype="$2"; shift 2
        local total=0 pod out sum
        for pod in "$@"; do
            out=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
                curl -s --max-time 10 "http://localhost:${port}/metrics" 2>/dev/null || echo "")
            sum=$(echo "$out" | awk -v tt="$ttype" '
                /kv_offload_total_bytes_total/ && index($0, "transfer_type=\"" tt "\"") {
                    v=$NF; if (v+0==v) s+=v
                }
                END { printf "%.0f", s+0 }' 2>/dev/null || echo 0)
            total=$((total + ${sum:-0}))
        done
        echo "$total"
    }

    # Sum the decode pods' external_kv_transfer prompt-token counter (tokens
    # served from an external KV transfer rather than local_compute).
    ext_tokens() {
        local port="$1"; shift
        local total=0 pod out sum
        for pod in "$@"; do
            out=$(kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
                curl -s --max-time 10 "http://localhost:${port}/metrics" 2>/dev/null || echo "")
            sum=$(echo "$out" | awk '
                /prompt_tokens_by_source_total/ && index($0, "source=\"external_kv_transfer\"") {
                    v=$NF; if (v+0==v) s+=v
                }
                END { printf "%.0f", s+0 }' 2>/dev/null || echo 0)
            total=$((total + ${sum:-0}))
        done
        echo "$total"
    }

    # Emits "<time_starttransfer> <time_total> <http_code>".
    timed_request() {
        curl -s --max-time 300 -o /dev/null \
            -w '%{time_starttransfer} %{time_total} %{http_code}' \
            -X POST "${ROUTER_URL}/v1/completions" \
            -H 'Content-Type: application/json' \
            -d "$REQ_BODY" 2>/dev/null || echo "0 0 000"
    }

    # Capture the CXL counters before the requests.
    P_WRITE_BEFORE=$(cxl_bytes 8000 "GPU_to_CXL_SHARED_MEMORY" $PREFILL_PODS)
    D_READ_BEFORE=$(cxl_bytes 8001 "CXL_SHARED_MEMORY_to_GPU" $PODS)
    EXT_BEFORE=$(ext_tokens 8001 $PODS)
    info "before: prefill GPU->CXL=$P_WRITE_BEFORE  decode CXL->GPU=$D_READ_BEFORE  decode external_kv_transfer=$EXT_BEFORE"

    info "request 1 (cold — prefill writes KV to CXL, decode reads it back)"
    R1=$(timed_request)
    T1=$(echo "$R1" | awk '{print $1}')
    C1=$(echo "$R1" | awk '{print $3}')

    info "request 2 (warm — same prompt; KV should already be in CXL)"
    R2=$(timed_request)
    T2=$(echo "$R2" | awk '{print $1}')
    C2=$(echo "$R2" | awk '{print $3}')

    # Capture the CXL counters after the requests.
    P_WRITE_AFTER=$(cxl_bytes 8000 "GPU_to_CXL_SHARED_MEMORY" $PREFILL_PODS)
    D_READ_AFTER=$(cxl_bytes 8001 "CXL_SHARED_MEMORY_to_GPU" $PODS)
    EXT_AFTER=$(ext_tokens 8001 $PODS)

    echo ""
    if [ "$C1" = "200" ] && [ "$C2" = "200" ]; then
        pass "both requests returned 200"
        printf "  time-to-first-byte: cold %ss  warm %ss\n" "$T1" "$T2"
    else
        fail "request status codes: cold=$C1 warm=$C2"
    fi

    # The cross-node P/D proof: prefill wrote to CXL AND decode read from CXL.
    echo "  CXL transfer counters (before -> after):"
    echo "    prefill GPU_to_CXL_SHARED_MEMORY : $P_WRITE_BEFORE -> $P_WRITE_AFTER"
    echo "    decode  CXL_SHARED_MEMORY_to_GPU : $D_READ_BEFORE -> $D_READ_AFTER"
    echo "    decode  external_kv_transfer     : $EXT_BEFORE -> $EXT_AFTER"

    P_ADVANCED=$(( ${P_WRITE_AFTER:-0} - ${P_WRITE_BEFORE:-0} ))
    D_ADVANCED=$(( ${D_READ_AFTER:-0} - ${D_READ_BEFORE:-0} ))
    EXT_ADVANCED=$(( ${EXT_AFTER:-0} - ${EXT_BEFORE:-0} ))

    if [ "$P_ADVANCED" -gt 0 ] 2>/dev/null; then
        pass "prefill wrote $P_ADVANCED bytes to CXL (GPU_to_CXL_SHARED_MEMORY advanced) — the prompt pass ran on the prefill node"
    else
        fail "prefill did not write to CXL (GPU_to_CXL_SHARED_MEMORY did not advance) — the prompt pass did not run on the prefill node"
    fi

    if [ "$D_ADVANCED" -gt 0 ] 2>/dev/null; then
        pass "decode read $D_ADVANCED bytes from CXL (CXL_SHARED_MEMORY_to_GPU advanced) — decode reused prefill's KV across nodes"
    else
        fail "decode did not read from CXL (CXL_SHARED_MEMORY_to_GPU did not advance) — decode did local prefill instead of reusing prefill's KV"
    fi

    if [ "$EXT_ADVANCED" -gt 0 ] 2>/dev/null; then
        pass "decode served $EXT_ADVANCED prompt tokens from external_kv_transfer (not local_compute)"
    else
        info "external_kv_transfer did not advance; the CXL read may be attributed to a different source label. Rely on the transfer-type counters above."
    fi
fi

# ===============================================================
echo ""
echo "=== Verification summary: $PASS passed, $FAIL failed ==="
if [ "$FAIL" -gt 0 ]; then
    exit 1
fi
exit 0
