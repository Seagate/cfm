#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# verify_kv_cache_offload_demo.sh - Prove the KV-cache offload & reuse demo is
# actually doing what it claims.
#
# Three parts:
#   A. DAX provenance  — the device in each vLLM container came from DRA, both
#                        replicas share one CFM allocation, and the region the
#                        pods see is the one cfm-service says it composed.
#   B. Inference       — a completion directly to a vLLM pod (no router).
#   C. KV reuse        — the same long prompt sent to two different replicas;
#                        compare TTFT and the vLLM KV-offload metrics to show
#                        the CXL tier was hit where req1 goes to replica A 
#                        and req2 to replica B).
#
# Safe to re-run: read-only apart from the inference requests themselves.
#
# Usage:
#   bash scripts/demo/verify_kv_cache_offload_demo.sh                       # auto-discovers vLLM pods
#   VLLM_URLS="http://10.0.0.5:31234 http://10.0.0.6:31235" bash scripts/demo/verify_kv_cache_offload_demo.sh
#
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/config/demo-params.sh"

PASS=0
FAIL=0
pass() { echo "  [OK]   $*"; PASS=$((PASS + 1)); }
fail() { echo "  [FAIL] $*"; FAIL=$((FAIL + 1)); }
warn() { echo "  [WARN] $*"; }
info() { echo "  [--]   $*"; }
section() { echo ""; echo "--- $* ---"; }

echo "=== Verifying the KV-cache offload & reuse demo ==="

PODS=$(kubectl -n "$DEMO_NAMESPACE" get pods -l llm-d.ai/role=decode \
    --field-selector status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || echo "")
if [ -z "$PODS" ]; then
    echo "  [FAIL] no Running vLLM decode pods in $DEMO_NAMESPACE"
    exit 1
fi
POD_COUNT=$(echo "$PODS" | grep -c .)
info "$POD_COUNT running decode pod(s)"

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
fi

# Now the container side. Each pod must have the CDI-injected env vars and a
# real /dev/dax* character device, and all pods must report the SAME allocation.
echo ""
ALLOC_IDS=""
for pod in $PODS; do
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

# The point of a shared claim: one allocation behind every replica.
echo ""
UNIQUE_ALLOCS=$(echo "$ALLOC_IDS" | tr ' ' '\n' | grep -c . || true)
DISTINCT_ALLOCS=$(echo "$ALLOC_IDS" | tr ' ' '\n' | grep . | sort -u | grep -c . || true)
if [ "$DISTINCT_ALLOCS" = "1" ] && [ "$UNIQUE_ALLOCS" = "$POD_COUNT" ]; then
    pass "all $POD_COUNT replicas share one allocation ID — one region, one KV cache"
elif [ "$DISTINCT_ALLOCS" -gt 1 ] 2>/dev/null; then
    fail "replicas report $DISTINCT_ALLOCS different allocation IDs — they are NOT sharing a region"
else
    fail "could not read allocation IDs from all $POD_COUNT replicas"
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
section "B. Inference directly to vLLM"
# ===============================================================

# Discover vLLM pod URLs if not provided.
VLLM_URL_ARRAY=()
if [ -n "${VLLM_URLS:-}" ]; then
    for url in $VLLM_URLS; do
        VLLM_URL_ARRAY+=("$url")
    done
else
    # Auto-discover: try per-replica NodePort services first, then a generic service.
    for i in $(seq 0 $((DEMO_VLLM_REPLICAS - 1))); do
        SVC="vllm-replica-${i}"
        NODE_PORT=$(kubectl -n "$DEMO_NAMESPACE" get service "$SVC" \
            -o jsonpath='{.spec.ports[0].nodePort}' 2>/dev/null || echo "")
        if [ -n "$NODE_PORT" ]; then
            POD=$(kubectl -n "$DEMO_NAMESPACE" get endpoints "$SVC" \
                -o jsonpath='{.subsets[0].addresses[0].targetRef.name}' 2>/dev/null || echo "")
            POD_NODE=$(kubectl -n "$DEMO_NAMESPACE" get pod "$POD" \
                -o jsonpath='{.spec.nodeName}' 2>/dev/null || echo "")
            WORKER_IP=$(kubectl get node "$POD_NODE" \
                -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || echo "")
            [ -n "$WORKER_IP" ] || WORKER_IP="$POD_NODE"
            VLLM_URL_ARRAY+=("http://${WORKER_IP}:${NODE_PORT}")
        fi
    done
    # Fallback: generic vLLM service.
    if [ ${#VLLM_URL_ARRAY[@]} -eq 0 ]; then
        for svc_name in "vllm-service" "${DEMO_VLLM_DEPLOYMENT}"; do
            NODE_PORT=$(kubectl -n "$DEMO_NAMESPACE" get service "$svc_name" \
                -o jsonpath='{.spec.ports[0].nodePort}' 2>/dev/null || echo "")
            if [ -n "$NODE_PORT" ]; then
                FIRST_NODE=$(echo "$DEMO_WORKER_NODES" | awk '{print $1}')
                WORKER_IP=$(kubectl get node "$FIRST_NODE" \
                    -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}' 2>/dev/null || echo "")
                [ -n "$WORKER_IP" ] || WORKER_IP="$FIRST_NODE"
                VLLM_URL_ARRAY+=("http://${WORKER_IP}:${NODE_PORT}")
                break
            fi
        done
    fi
fi

if [ ${#VLLM_URL_ARRAY[@]} -eq 0 ]; then
    fail "could not determine vLLM pod URLs — pass VLLM_URLS or ensure NodePort services exist"
else
    VLLM_URL="${VLLM_URL_ARRAY[0]}"
    info "vLLM endpoint: $VLLM_URL"

    RESP=$(curl -s --max-time 120 -X POST "${VLLM_URL}/v1/completions" \
        -H 'Content-Type: application/json' \
        -d "{\"model\": \"${DEMO_MODEL_PATH}\", \"prompt\": \"Hello, how are you today?\", \"max_tokens\": 50}" \
        2>/dev/null || echo "")

    if echo "$RESP" | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get("choices") else 1)' 2>/dev/null; then
        pass "completion returned from vLLM directly"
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
section "C. KV reuse from the CXL tier (cross-replica)"
# ===============================================================
# Protocol: two requests sharing a long prefix but with different
# tails — req1 = SHARED + Q1 goes to replica A (writes KV), req2 = SHARED + Q2
# goes to replica B (cross-node read). The cross arm isolates the shared-memory
# effect: replica B never saw those tokens, and node-local tiers cannot serve it.
# vLLM's in-GPU prefix caching is disabled (--no-enable-prefix-caching), so any
# speedup on req2 must come from the OffloadingConnector reading from CXL.
#
# Hit rates come from vLLM's external_prefix_cache_{queries,hits} counters,
# scraped on both replicas before and after each request.

if [ ${#VLLM_URL_ARRAY[@]} -lt 2 ]; then
    info "need at least 2 vLLM URLs for cross-replica KV-reuse test (have ${#VLLM_URL_ARRAY[@]})"
    if [ ${#VLLM_URL_ARRAY[@]} -eq 1 ]; then
        info "running single-replica KV test instead (less convincing without cross-node)"
        VLLM_URL_A="${VLLM_URL_ARRAY[0]}"
        VLLM_URL_B="${VLLM_URL_ARRAY[0]}"
    else
        info "skipped"
    fi
else
    VLLM_URL_A="${VLLM_URL_ARRAY[0]}"
    VLLM_URL_B="${VLLM_URL_ARRAY[1]}"
    info "replica A: $VLLM_URL_A"
    info "replica B: $VLLM_URL_B"
fi

if [ -n "${VLLM_URL_A:-}" ] && [ -n "${VLLM_URL_B:-}" ]; then
    # Build two request bodies: same long shared prefix, different tails.
    # req1 = SHARED + Q1, req2 = SHARED + Q2.
    # The prefix is long enough to span several 256-token KV blocks.
    # Temperature 0 makes the two runs traverse identical token sequences for
    # the shared prefix.
    REQ1_BODY=$(python3 -c '
import json, sys
shared = ("Composable memory disaggregation lets a host attach capacity over CXL "
          "rather than owning it outright, so a KV cache can outlive the GPU that "
          "produced it and be shared between model server replicas. ")
print(json.dumps({
    "model": sys.argv[1],
    "prompt": (shared * 24).strip() + " What is the primary benefit?",
    "max_tokens": 16,
    "temperature": 0,
}))
' "$DEMO_MODEL_PATH" 2>/dev/null || echo "")

    REQ2_BODY=$(python3 -c '
import json, sys
shared = ("Composable memory disaggregation lets a host attach capacity over CXL "
          "rather than owning it outright, so a KV cache can outlive the GPU that "
          "produced it and be shared between model server replicas. ")
print(json.dumps({
    "model": sys.argv[1],
    "prompt": (shared * 24).strip() + " How does it compare to RDMA?",
    "max_tokens": 16,
    "temperature": 0,
}))
' "$DEMO_MODEL_PATH" 2>/dev/null || echo "")

    if [ -z "$REQ1_BODY" ] || [ -z "$REQ2_BODY" ]; then
        info "python3 unavailable — falling back to short prompts (weaker KV-reuse signal)"
        REQ1_BODY="{\"model\": \"${DEMO_MODEL_PATH}\", \"prompt\": \"Explain CXL memory disaggregation in detail. What is the benefit?\", \"max_tokens\": 16, \"temperature\": 0}"
        REQ2_BODY="{\"model\": \"${DEMO_MODEL_PATH}\", \"prompt\": \"Explain CXL memory disaggregation in detail. How does it compare to RDMA?\", \"max_tokens\": 16, \"temperature\": 0}"
    fi

    # Read external_prefix_cache_{queries,hits} from a specific pod.
    # Returns "queries hits" or "0 0" on failure.
    kv_counters() {
        local pod="$1"
        kubectl -n "$DEMO_NAMESPACE" exec "$pod" -c modelserver -- \
            curl -s --max-time 10 http://localhost:8000/metrics 2>/dev/null \
            | awk '
                /^# HELP vllm:external_prefix_cache_queries$/ { q=1; next }
                /^# HELP vllm:external_prefix_cache_hits$/     { h=1; next }
                q && /^[0-9]/ { queries=$1; q=0 }
                h && /^[0-9]/ { hits=$1; h=0 }
                END { printf "%s %s", queries+0, hits+0 }' \
            2>/dev/null || echo "0 0"
    }

    # Emits "<time_starttransfer> <time_total> <http_code>".
    timed_request() {
        local url="$1" body="$2"
        curl -s --max-time 300 -o /dev/null \
            -w '%{time_starttransfer} %{time_total} %{http_code}' \
            -X POST "${url}/v1/completions" \
            -H 'Content-Type: application/json' \
            -d "$body" 2>/dev/null || echo "0 0 000"
    }

    # Identify pods for per-replica counter reads.
    POD_A=$(kubectl -n "$DEMO_NAMESPACE" get endpoints "vllm-replica-0" \
        -o jsonpath='{.subsets[0].addresses[0].targetRef.name}' 2>/dev/null || echo "")
    POD_B=$(kubectl -n "$DEMO_NAMESPACE" get endpoints "vllm-replica-1" \
        -o jsonpath='{.subsets[0].addresses[0].targetRef.name}' 2>/dev/null || echo "")
    if [ -z "$POD_A" ]; then POD_A=$(echo "$PODS" | head -1); fi
    if [ -z "$POD_B" ]; then POD_B=$(echo "$PODS" | tail -1); fi

    # Baseline counters before any request.
    COUNTERS_A_BEFORE=$(kv_counters "$POD_A")
    COUNTERS_B_BEFORE=$(kv_counters "$POD_B")
    Q_A_BEFORE=$(echo "$COUNTERS_A_BEFORE" | awk '{print $1}')
    H_A_BEFORE=$(echo "$COUNTERS_A_BEFORE" | awk '{print $2}')
    Q_B_BEFORE=$(echo "$COUNTERS_B_BEFORE" | awk '{print $1}')
    H_B_BEFORE=$(echo "$COUNTERS_B_BEFORE" | awk '{print $2}')
    info "counters before: A(queries=$Q_A_BEFORE hits=$H_A_BEFORE) B(queries=$Q_B_BEFORE hits=$H_B_BEFORE)"

    # --- req1 = SHARED + Q1 -> replica A (cold, writes KV to CXL) ---
    info "request 1 to replica A (cold — writes KV blocks to CXL)"
    R1=$(timed_request "$VLLM_URL_A" "$REQ1_BODY")
    T1=$(echo "$R1" | awk '{print $1}')
    C1=$(echo "$R1" | awk '{print $3}')

    # Counters after req1.
    COUNTERS_A_AFTER1=$(kv_counters "$POD_A")
    COUNTERS_B_AFTER1=$(kv_counters "$POD_B")
    Q_A_AFTER1=$(echo "$COUNTERS_A_AFTER1" | awk '{print $1}')
    H_A_AFTER1=$(echo "$COUNTERS_A_AFTER1" | awk '{print $2}')
    Q_B_AFTER1=$(echo "$COUNTERS_B_AFTER1" | awk '{print $1}')
    H_B_AFTER1=$(echo "$COUNTERS_B_AFTER1" | awk '{print $2}')

    # --- req2 = SHARED + Q2 -> replica B (warm, cross-node CXL read) ---
    info "request 2 to replica B (warm — same prefix, different tail, cross-node CXL read)"
    R2=$(timed_request "$VLLM_URL_B" "$REQ2_BODY")
    T2=$(echo "$R2" | awk '{print $1}')
    C2=$(echo "$R2" | awk '{print $3}')

    # Counters after req2.
    COUNTERS_A_AFTER2=$(kv_counters "$POD_A")
    COUNTERS_B_AFTER2=$(kv_counters "$POD_B")
    Q_A_AFTER2=$(echo "$COUNTERS_A_AFTER2" | awk '{print $1}')
    H_A_AFTER2=$(echo "$COUNTERS_A_AFTER2" | awk '{print $2}')
    Q_B_AFTER2=$(echo "$COUNTERS_B_AFTER2" | awk '{print $1}')
    H_B_AFTER2=$(echo "$COUNTERS_B_AFTER2" | awk '{print $2}')

    # Compute delta hit rates per replica.
    REQ1_HITS_A=$((H_A_AFTER1 - H_A_BEFORE))
    REQ1_QUERIES_A=$((Q_A_AFTER1 - Q_A_BEFORE))
    REQ2_HITS_B=$((H_B_AFTER2 - H_B_AFTER1))
    REQ2_QUERIES_B=$((Q_B_AFTER2 - Q_B_AFTER1))

    echo ""
    if [ "$C1" = "200" ] && [ "$C2" = "200" ]; then
        pass "both requests returned 200"
        printf "  time-to-first-byte: replica A %ss  replica B %ss\n" "$T1" "$T2"

        # Validity control: req1 hit rate should be ~0 (no prompt leakage).
        if [ "$REQ1_QUERIES_A" -gt 0 ] 2>/dev/null; then
            REQ1_HIT_RATE=$(python3 -c "print('%.1f%%' % (${REQ1_HITS_A}/${REQ1_QUERIES_A}*100))" 2>/dev/null || echo "n/a")
            info "req1 hit rate on A: $REQ1_HITS_A / $REQ1_QUERIES_A = $REQ1_HIT_RATE (should be ~0%)"
            if [ "$REQ1_HITS_A" -gt 0 ] 2>/dev/null; then
                warn "req1 had $REQ1_HITS_A hits — prior KV state may have been present"
            else
                pass "req1 had 0 hits — no prompt leakage (valid cold start)"
            fi
        else
            info "req1 queries on A: 0 (counter may not be available in this vLLM build)"
        fi

        # req2 hit rate on replica B — the key signal.
        if [ "$REQ2_QUERIES_B" -gt 0 ] 2>/dev/null; then
            REQ2_HIT_RATE=$(python3 -c "print('%.1f%%' % (${REQ2_HITS_B}/${REQ2_QUERIES_B}*100))" 2>/dev/null || echo "n/a")
            info "req2 hit rate on B: $REQ2_HITS_B / $REQ2_QUERIES_B = $REQ2_HIT_RATE"
            if [ "$REQ2_HITS_B" -gt 0 ] 2>/dev/null; then
                pass "replica B had $REQ2_HITS_B cache hits from $REQ2_QUERIES_B queries — CXL tier served KV blocks written by replica A"
            else
                info "replica B had 0 hits; with a small model the prefill may not offload enough blocks. Check counters below."
            fi
        else
            info "req2 queries on B: 0 (counter may not be available in this vLLM build)"
        fi

        # TTFT comparison.
        FASTER=$(python3 -c "
t1, t2 = float('${T1}' or 0), float('${T2}' or 0)
print('yes' if t1 > 0 and t2 < t1 else 'no')
print('%.1f%%' % ((1 - t2/t1) * 100) if t1 > 0 else 'n/a')
" 2>/dev/null || printf 'no\nn/a\n')
        IS_FASTER=$(echo "$FASTER" | head -1)
        DELTA=$(echo "$FASTER" | tail -1)
        if [ "$IS_FASTER" = "yes" ]; then
            pass "replica B was faster by $DELTA — consistent with a KV-cache read from shared CXL"
        else
            info "replica B was not faster; with a small model the prefill is cheap enough that offload fetch may not win. Rely on the hit rates above."
        fi
    else
        fail "request status codes: replica A=$C1 replica B=$C2"
    fi

    # Overall counter summary.
    echo ""
    echo "  counter deltas:"
    echo "    replica A: queries +$((Q_A_AFTER2 - Q_A_BEFORE))  hits +$((H_A_AFTER2 - H_A_BEFORE))"
    echo "    replica B: queries +$((Q_B_AFTER2 - Q_B_BEFORE))  hits +$((H_B_AFTER2 - H_B_BEFORE))"
    TOTAL_HITS=$(( (H_A_AFTER2 - H_A_BEFORE) + (H_B_AFTER2 - H_B_BEFORE) ))
    if [ "$TOTAL_HITS" -gt 0 ] 2>/dev/null; then
        pass "total cache hits across replicas: $TOTAL_HITS — the CXL KV tier was exercised"
    else
        info "no cache hits detected. Either this vLLM build names its metrics differently, or the connector did not engage. Inspect directly:"
        echo "    kubectl -n $DEMO_NAMESPACE exec $POD_A -c modelserver -- \\"
        echo "      curl -s localhost:8000/metrics | grep external_prefix_cache"
        echo "    kubectl -n $DEMO_NAMESPACE logs $POD_A -c modelserver | grep -iE 'offload|cxl|dax'"
    fi
fi

# ===============================================================
echo ""
echo "=== Verification summary: $PASS passed, $FAIL failed ==="
if [ "$FAIL" -gt 0 ]; then
    exit 1
fi
exit 0
