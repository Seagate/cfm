#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
# Run one full rep (all four tiers) of the cross-replica KV reuse benchmark.
#
# Only T4 touches CXL, so no wipe is needed BETWEEN TIERS -- but the pool must be
# cleared BETWEEN REPS, because ~130 GB accumulates per T4 rep and slot recycling
# past ~512 GiB would expose the missing post-read key re-verification.
#
#   ./run_rep.sh 1        # then MANUALLY wipe CXL
#   ./run_rep.sh 2        # then MANUALLY wipe CXL
#   ./run_rep.sh 3
#
# Tier order is varied per rep so ordering/thermal drift cannot masquerade as a
# tier effect. The script refuses to run T4 against a dirty region.
set -euo pipefail

REP="${1:?usage: run_rep.sh <rep-number> [tier ...]}"
shift || true

NS=cfm-system
A=optimized-baseline-nvidia-gpu-vllm-prefill    # replica A, pinned node-1
B=optimized-baseline-nvidia-gpu-vllm-decode     # replica B, pinned node-2
MODEL=/models/Qwen2.5-7B-Instruct
OUTDIR="$HOME/xshare"
SESSIONS=20
PREFIX_TOKENS="2048 8192 16384 32768"
PORT_A=8001
PORT_B=8002

# Vary tier order per rep (override by passing tiers as extra args).
if [ "$#" -gt 0 ]; then
  TIERS=("$@")
else
  case "$REP" in
    1) TIERS=(T0 T1 T2 T4) ;;
    2) TIERS=(T4 T2 T1 T0) ;;
    3) TIERS=(T1 T4 T0 T2) ;;
    *) TIERS=(T0 T1 T2 T4) ;;
  esac
fi

LOG="$OUTDIR/rep${REP}_run.log"
mkdir -p "$OUTDIR"
exec > >(tee -a "$LOG") 2>&1
echo "=============================================================="
echo "REP $REP   tiers: ${TIERS[*]}   $(date -Is)"
echo "=============================================================="

PF_PIDS=()
cleanup() { for p in "${PF_PIDS[@]:-}"; do kill "$p" 2>/dev/null || true; done; }
trap cleanup EXIT

# ---------------------------------------------------------------- arg templates
COMMON='"'"$MODEL"'","--disable-access-log-for-endpoints=/health,/metrics,/v1/models","--tensor-parallel-size=1","--gpu-memory-utilization=0.97","--max-model-len=98304"'
RW='{ "kv_connector": "OffloadingConnector", "kv_connector_extra_config": { "spec_name": "SharedStorageOffloadingSpec", "spec_module_path": "llmd_fs_backend.spec", "backend": "CXL", "cxl_mode": "read_write" } }'

tier_args() {
  # NOTE: single quotes keep $(KV_TRANSFER_CONFIG) literal for vLLM to expand.
  local extra
  case "$1" in
    T0) extra='"--no-enable-prefix-caching"' ;;
    T1) extra='"--enable-prefix-caching"' ;;
    T2) extra='"--no-enable-prefix-caching","--kv-offloading-backend=native","--kv_offloading_size=32"' ;;
    T4) extra='"--no-enable-prefix-caching","--kv-transfer-config","$(KV_TRANSFER_CONFIG)"' ;;
    *)  echo "unknown tier: $1" >&2; return 1 ;;
  esac
  printf '[%s,%s]' "$COMMON" "$extra"
}

# ------------------------------------------------------------------- primitives
wait_gone() {
  local i
  for i in $(seq 1 120); do
    [ "$(kubectl -n "$NS" get pods -l llm-d.ai/engine-type=vllm --no-headers 2>/dev/null | wc -l)" -eq 0 ] && return 0
    sleep 3
  done
  echo "!! pods did not terminate" >&2; return 1
}

wait_ready() {
  local port=$1 i
  for i in $(seq 1 200); do
    curl -sf "http://127.0.0.1:${port}/v1/models" >/dev/null 2>&1 && return 0
    sleep 3
  done
  echo "!! replica on :${port} never became ready" >&2; return 1
}

start_pf() {
  cleanup; PF_PIDS=()
  pkill -f "port-forward.*${PORT_A}:8000" 2>/dev/null || true
  pkill -f "port-forward.*${PORT_B}:8000" 2>/dev/null || true
  sleep 2
  kubectl -n "$NS" port-forward "deploy/$A" "${PORT_A}:8000" >/tmp/pf_a.log 2>&1 &
  PF_PIDS+=($!)
  kubectl -n "$NS" port-forward "deploy/$B" "${PORT_B}:8000" >/tmp/pf_b.log 2>&1 &
  PF_PIDS+=($!)
  wait_ready "$PORT_A"; wait_ready "$PORT_B"
}

# T4 only: abort rather than silently collect a contaminated run.
#
# Exactly ONE replica should log "Initialized CXL layout" (whichever starts
# first) and the other should log "Reusing existing" -- that is the correct,
# healthy shared-region case, not contamination. The region is dirty only when
# NEITHER replica initialized it, i.e. both found a pre-existing header.
check_cxl_clean() {
  local d line fresh=0
  for d in "$A" "$B"; do
    line=$(kubectl -n "$NS" logs "deploy/$d" 2>/dev/null | grep -m1 "CXL layout" || true)
    echo "    $d: ${line:-<no CXL layout line>}"
    case "$line" in *"Initialized CXL layout"*) fresh=1 ;; esac
  done
  if [ "$fresh" -eq 0 ]; then
    cat >&2 <<'EOF'

!! ABORT: neither replica initialized the CXL layout -- both are reusing an
!! existing header, so the region still holds a previous rep's blocks and this
!! T4 run would be contaminated. Scale both deployments to 0, wipe the CXL
!! region, and re-run.
EOF
    return 1
  fi
}

# --------------------------------------------------------------- one-time setup
echo "--- setup ---"
for d in "$A" "$B"; do
  kubectl -n "$NS" patch deploy "$d" \
    -p '{"spec":{"strategy":{"type":"Recreate","rollingUpdate":null}}}' >/dev/null
  kubectl -n "$NS" set env "deploy/$d" KV_TRANSFER_CONFIG="$RW" >/dev/null
  # MANDATORY for T4. vLLM seeds NONE_HASH from os.urandom() when
  # PYTHONHASHSEED is unset, so two engines hash identical tokens
  # differently and every cross-replica lookup misses in silence. Must be
  # the SAME value on both replicas. Setting it on all tiers keeps the
  # tiers comparable and costs nothing.
  kubectl -n "$NS" set env "deploy/$d" PYTHONHASHSEED=0 >/dev/null
done
# The router must not inject traffic of its own into the counters.
kubectl -n "$NS" scale deploy vllm-dra-demo-epp --replicas=0 >/dev/null 2>&1 || true

# Reproducibility manifest (plan section 8).
{
  echo "rep=$REP tiers=${TIERS[*]} date=$(date -Is)"
  echo "sessions=$SESSIONS prefix_tokens=$PREFIX_TOKENS model=$MODEL"
  for d in "$A" "$B"; do
    echo "env $d: $(kubectl -n "$NS" get deploy "$d" -o jsonpath='{range .spec.template.spec.containers[0].env[?(@.name=="PYTHONHASHSEED")]}PYTHONHASHSEED={.value}{end}')"
  done
  kubectl version --short 2>/dev/null || kubectl version 2>/dev/null | head -4
  kubectl -n "$NS" get deploy "$A" "$B" \
    -o jsonpath='{range .items[*]}{.metadata.name}{" image="}{.spec.template.spec.containers[0].image}{"\n"}{end}'
  for n in ${DEMO_WORKER_NODES:-cxl-node-1 cxl-node-2}; do
    echo "node $n: $(kubectl get node "$n" -o jsonpath='{.status.nodeInfo.kernelVersion}{" "}{.status.nodeInfo.kubeletVersion}' 2>/dev/null)"
  done
} > "$OUTDIR/rep${REP}_manifest.txt"
echo "manifest -> $OUTDIR/rep${REP}_manifest.txt"

# ------------------------------------------------------------------- tier loop
for TIER in "${TIERS[@]}"; do
  echo
  echo "################ REP $REP  TIER $TIER  $(date -Is) ################"

  ARGS=$(tier_args "$TIER")
  for d in "$A" "$B"; do
    kubectl -n "$NS" patch deploy "$d" --type=json \
      -p "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/args\",\"value\":$ARGS}]" >/dev/null
  done

  echo "--- restarting both replicas (one L4 per node, so Recreate) ---"
  kubectl -n "$NS" scale deploy "$A" "$B" --replicas=0 >/dev/null
  wait_gone
  kubectl -n "$NS" scale deploy "$A" "$B" --replicas=1 >/dev/null
  kubectl -n "$NS" rollout status "deploy/$A" --timeout=900s
  kubectl -n "$NS" rollout status "deploy/$B" --timeout=900s

  if [ "$TIER" = "T4" ]; then
    echo "--- CXL region state ---"
    check_cxl_clean
  fi

  start_pf
  echo "--- running xshare ($TIER, rep $REP) ---"
  python3 "$OUTDIR/xshare.py" \
    --tier "$TIER" \
    --a "http://127.0.0.1:${PORT_A}" \
    --b "http://127.0.0.1:${PORT_B}" \
    --model "$MODEL" \
    --sessions "$SESSIONS" \
    --prefix-tokens $PREFIX_TOKENS \
    --out "$OUTDIR/${TIER}_rep${REP}.jsonl"
done

cleanup
cat <<EOF

==============================================================
REP $REP COMPLETE  ($(date -Is))
  data     : $OUTDIR/{$(IFS=,; echo "${TIERS[*]}")}_rep${REP}.jsonl
  log      : $LOG
  manifest : $OUTDIR/rep${REP}_manifest.txt

>>> MANUAL STEP before the next rep <<<
  1. kubectl -n $NS scale deploy $A $B --replicas=0
  2. wipe the CXL region (no pod may have it mapped -- that is why step 1 is first)
  3. ./run_rep.sh $((REP+1))
     (step 1 is harmless to repeat; run_rep.sh scales down again anyway)

Progress so far:
EOF
python3 "$OUTDIR/analyze.py" --dir "$OUTDIR" 2>/dev/null || echo "  (run analyze.py once more than one tier has completed)"
