#!/usr/bin/env python3
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
"""Cross-replica KV reuse benchmark (claims C1 / C2 / C4, plus E0 correctness).

Drives two vLLM replicas DIRECTLY (no EPP / router) so placement is deterministic,
or a single P/D entry endpoint with separate tokenize/metrics bases (see Usage).
Each session sends two requests sharing a long prefix:

    req1 = SHARED + Q1   ->  replica A
    req2 = SHARED + Q2   ->  replica A  (arm=same)   or   replica B (arm=cross)

Only a *shared* KV tier can serve the cross arm: prefix caching is off in the CXL
tier and DRAM offload is node-local, so replica B has no local copy either way.

Measures client-observed TTFT via SSE streaming -- deliberately NOT the connector's
internal byte/time counters, which are known to be unreliable on this stack.

v2 changes (all four fix real defects found in the first dataset):
  1. `arm` is now part of the shared prefix, so the cross arm no longer re-sends
     prompts the same arm already cached. In v1 this made cross-arm req1 *hit*
     (105-346 ms vs 452-12241 ms for no-cache), which invalidated the same-arm hit
     rates and any cold-start framing. The headline req2 numbers were unaffected.
  2. Body text is now non-repetitive, generated per session from a seeded template
     grammar. v1 repeated one paragraph, leaving logits near-degenerate: all outputs
     collapsed to ~5 distinct continuations and argmax flipped on the tiny bf16
     differences between reused-KV and full-recompute batch shapes, making E0 useless.
  3. Prompt length is calibrated against the server's own tokenizer, and the exact
     token count of every prompt is recorded. v1's 4-chars-per-token estimate was
     ~21% off (nominal 8192 -> actual ~6444), which would have mislabelled the x axis.
  4. Metrics are scraped around EACH request on BOTH replicas, so req1 and req2 hit
     rates are separable post-hoc. v1 scraped once per cell, which is why the same
     arm reported ~99% where ~50% was expected.

v3 changes:
  5. `--tokenize-base` / `--metrics-base-a` / `--metrics-base-b`: the P/D EPP
     (llm-d router) only proxies inference paths -- /tokenize and vLLM /metrics
     are not served there. Point these at a vLLM pod directly (host-networked:
     node IP:8000). Defaults (--a/--b) keep the old single-endpoint behavior.

E0 note: the default probe asks the model to reproduce a RECORD-ID placed at the end
of the shared prefix. That gives a dominant argmax, so a T0-vs-T4 output diff tests
the tier rather than sampling noise. It is a determinism check, not a proof that
cached bytes are intact -- the final partial block is recomputed regardless of tier.

Usage
-----
  kubectl -n cfm-system port-forward deploy/<A> 8001:8000 &
  kubectl -n cfm-system port-forward deploy/<B> 8002:8000 &

  python3 xshare.py --tier T4 --a http://127.0.0.1:8001 --b http://127.0.0.1:8002 \
      --model /models/Qwen2.5-7B-Instruct --sessions 20 \
      --prefix-tokens 2048 8192 16384 32768 --out T4_rep1.jsonl

  P/D disaggregated setup (single entry endpoint, no cross-arm compare):
  python3 xshare.py --tier PD --a http://<node>:30556 --b http://<node>:30556 \
      --tokenize-base http://<prefill-node>:8000 \
      --metrics-base-a http://<prefill-node>:8000 --metrics-base-b http://<decode-node>:8000 \
      --arms same --model /models/Qwen2.5-7B-Instruct --sessions 20 \
      --prefix-tokens 2048 8192 16384 32768 --out PD_rep1.jsonl

Stdlib only -- no requests/transformers needed.
"""

import argparse
import json
import os
import random
import statistics
import sys
import time
import urllib.error
import urllib.request

# ---------------------------------------------------------------- body generation

SUBJECTS = [
    "the host bridge", "a type 3 endpoint", "the memory controller", "this fabric",
    "the coherency engine", "a pooled allocation", "the address decoder",
    "an interleaved region", "the link layer", "a downstream port",
    "the flit scheduler", "this appliance", "the retimer", "a switch fabric port",
]
VERBS = [
    "arbitrates", "translates", "serialises", "prefetches", "retires", "coalesces",
    "replicates", "invalidates", "streams", "drains", "reorders", "snoops",
]
OBJECTS = [
    "cache line ownership", "read requests", "write posting", "credit returns",
    "descriptor batches", "page table walks", "outstanding transactions",
    "back-invalidation traffic", "interleave granules", "poison bits",
    "metadata updates", "completion notifications",
]
QUALIFIERS = [
    "under sustained load", "without host software involvement", "across two sockets",
    "at line rate", "when the pool is oversubscribed", "before the timeout expires",
    "using device managed tags", "on a per region basis", "with strict ordering",
    "while draining the write buffer", "for each attached initiator",
]
CLAUSES = [
    "which bounds the observed tail latency",
    "so the allocation stays byte addressable",
    "and the NUMA distance reported to the kernel reflects it",
    "though the effective bandwidth depends on the interleave width",
    "because ordinary load and store instructions must still complete",
    "leaving the driver entirely out of the data path",
    "even when several hosts map the same region concurrently",
    "unless the decoder has been programmed for a narrower window",
]


def build_body(target_chars, seed):
    """Deterministic, non-repetitive filler text of approximately target_chars."""
    rng = random.Random(seed)
    out, total = [], 0
    n = 0
    while total < target_chars:
        n += 1
        s = "%s %s %s %s, %s. " % (
            rng.choice(SUBJECTS), rng.choice(VERBS), rng.choice(OBJECTS),
            rng.choice(QUALIFIERS), rng.choice(CLAUSES),
        )
        if n % 7 == 0:  # break up the rhythm so the model cannot lock onto a cadence
            s = "Measurement %d recorded %d.%02d microseconds at queue depth %d. " % (
                n, rng.randint(1, 900), rng.randint(0, 99), rng.randint(1, 64))
        out.append(s)
        total += len(s)
    return "".join(out)[:target_chars]


def make_shared(run_nonce, arm, session, ptok, chars, rec_id):
    """The prefix shared by req1 and req2. MUST include arm: otherwise the cross arm
    re-sends prompts the same arm already populated (the v1 defect)."""
    body = build_body(chars, seed="%s|%s|%d|%d" % (run_nonce, arm, session, ptok))
    return (
        "Technical log %s | arm=%s | session=%d | target=%d tokens\n\n%s\n"
        "RECORD-ID: %s\n" % (run_nonce, arm, session, ptok, body, rec_id)
    )


def make_rec_id(run_nonce, arm, session, ptok):
    rng = random.Random("id|%s|%s|%d|%d" % (run_nonce, arm, session, ptok))
    return "%04d%04d%04d" % (rng.randint(0, 9999), rng.randint(0, 9999), rng.randint(0, 9999))


Q1 = "\nQ: Summarise the log above in one sentence.\nA:"


def q2_for(probe, rec_id):
    if probe == "copy":
        # Dominant argmax -> a T0-vs-T4 diff measures the tier, not sampling noise.
        return "\nQ: Reproduce the RECORD-ID given above, digits only.\nA: RECORD-ID:"
    return "\nQ: List two implications of the log above.\nA:"


# ------------------------------------------------------------------------- server

def _post(base, path, obj, timeout=900, stream=False, retries=3):
    req = urllib.request.Request(
        base + path, data=json.dumps(obj).encode(),
        headers={"Content-Type": "application/json"})
    for attempt in range(retries):
        try:
            return urllib.request.urlopen(req, timeout=timeout)
        except urllib.error.HTTPError as e:
            if e.code in (502, 503, 504) and attempt < retries - 1:
                wait = 5 * (attempt + 1)
                print("WARN: HTTP %d from %s%s, retrying in %ds (%d/%d)"
                      % (e.code, base, path, wait, attempt + 1, retries),
                      file=sys.stderr)
                time.sleep(wait)
                continue
            raise


def count_tokens(base, model, text):
    """Exact token count from the server's own tokenizer."""
    try:
        with _post(base, "/tokenize", {"model": model, "prompt": text}, timeout=120) as r:
            return int(json.loads(r.read().decode())["count"])
    except Exception as e:
        print("WARN: /tokenize failed (%s); falling back to chars/4" % e, file=sys.stderr)
        return len(text) // 4


def calibrate_chars(base, model, target_tokens, probe):
    """Find a char budget whose rendered prompt really is ~target_tokens."""
    chars = target_tokens * 4
    for _ in range(4):
        rid = make_rec_id("cal", "same", 0, target_tokens)
        got = count_tokens(base, model, make_shared("cal", "same", 0, target_tokens, chars, rid))
        if got <= 0:
            break
        if abs(got - target_tokens) <= max(8, target_tokens // 100):
            break
        chars = max(64, int(chars * target_tokens / float(got)))
    return chars


METRIC_KEYS = (
    "vllm:external_prefix_cache_queries_total",
    "vllm:external_prefix_cache_hits_total",
    "vllm:prefix_cache_queries_total",
    "vllm:prefix_cache_hits_total",
)


def scrape(base):
    vals = {}
    try:
        with urllib.request.urlopen(base + "/metrics", timeout=30) as r:
            for line in r.read().decode("utf-8", "replace").splitlines():
                if line.startswith("#"):
                    continue
                for key in METRIC_KEYS:
                    if line.startswith(key + "{"):
                        vals[key] = vals.get(key, 0.0) + float(line.rsplit(" ", 1)[1])
    except Exception as e:
        print("WARN: metrics scrape failed for %s: %s" % (base, e), file=sys.stderr)
    return {"ext_q": vals.get(METRIC_KEYS[0], 0.0), "ext_h": vals.get(METRIC_KEYS[1], 0.0),
            "gpu_q": vals.get(METRIC_KEYS[2], 0.0), "gpu_h": vals.get(METRIC_KEYS[3], 0.0)}


def delta(post, pre):
    return {k: post[k] - pre[k] for k in post}


def generate(base, model, prompt, max_tokens, want_logprobs):
    """Streaming completion. Returns (ttft_s, e2e_s, text, first_logprobs)."""
    payload = {
        "model": model, "prompt": prompt, "max_tokens": max_tokens,
        "temperature": 0.0, "stream": True, "seed": 0,
        # pin these: the model's generation_config.json otherwise injects
        # repetition_penalty/top_k/top_p and breaks run-to-run comparability
        "top_p": 1.0, "top_k": -1, "repetition_penalty": 1.0,
    }
    if want_logprobs:
        payload["logprobs"] = 5
    ttft, out, lp = None, [], None
    t0 = time.perf_counter()
    with _post(base, "/v1/completions", payload) as r:
        for raw in r:
            line = raw.decode("utf-8", "replace").strip()
            if not line.startswith("data:"):
                continue
            body = line[5:].strip()
            if body == "[DONE]":
                break
            try:
                obj = json.loads(body)
            except ValueError:
                continue
            ch = obj.get("choices", [{}])[0]
            txt = ch.get("text", "")
            if txt:
                if ttft is None:
                    ttft = time.perf_counter() - t0
                    if want_logprobs:
                        lp = ch.get("logprobs")
                out.append(txt)
    return ttft, time.perf_counter() - t0, "".join(out), lp


# --------------------------------------------------------------------------- main

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--tier", required=True, help="label only: T0|T1|T2|T4")
    ap.add_argument("--a", required=True, help="base URL of replica A")
    ap.add_argument("--b", required=True, help="base URL of replica B")
    ap.add_argument("--tokenize-base", default=None,
                    help="base URL for /tokenize (default: --a). Set when the entry "
                         "endpoint does not proxy /tokenize (e.g. P/D EPP): point at "
                         "a vLLM pod directly.")
    ap.add_argument("--metrics-base-a", default=None,
                    help="base URL for replica A /metrics (default: --a)")
    ap.add_argument("--metrics-base-b", default=None,
                    help="base URL for replica B /metrics (default: --b)")
    ap.add_argument("--model", required=True)
    ap.add_argument("--sessions", type=int, default=20)
    ap.add_argument("--prefix-tokens", type=int, nargs="+",
                    default=[2048, 8192, 16384, 32768])
    ap.add_argument("--max-tokens", type=int, default=12)
    ap.add_argument("--arms", nargs="+", default=["same", "cross"])
    ap.add_argument("--probe", choices=["copy", "open"], default="copy",
                    help="copy = deterministic argmax, use for E0 diffs (default)")
    ap.add_argument("--logprobs", action="store_true",
                    help="record top-5 logprobs of the first generated token")
    ap.add_argument("--run-nonce", default=None,
                    help="default: pid+clock. MUST differ across reps; reuse only to "
                         "compare tiers on identical prompts (E0)")
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    run_nonce = args.run_nonce or "r%d-%d" % (os.getpid(), int(time.time()))
    fh = open(args.out, "a", buffering=1)

    tok_base = args.tokenize_base or args.a
    m_base_a = args.metrics_base_a or args.a
    m_base_b = args.metrics_base_b or args.b
    base0 = scrape(m_base_a), scrape(m_base_b)
    meta = {"kind": "meta", "tier": args.tier, "run_nonce": run_nonce,
            "model": args.model, "sessions": args.sessions, "probe": args.probe,
            "prefix_tokens": args.prefix_tokens, "max_tokens": args.max_tokens,
            "arms": args.arms, "started_epoch": int(time.time()),
            "tokenize_base": tok_base, "metrics_base_a": m_base_a,
            "metrics_base_b": m_base_b,
            "baseline_a": base0[0], "baseline_b": base0[1]}
    fh.write(json.dumps(meta) + "\n")
    print("run_nonce=%s tier=%s probe=%s" % (run_nonce, args.tier, args.probe))
    for name, bl in (("A", base0[0]), ("B", base0[1])):
        print("  replica %s baseline: ext q=%.0f h=%.0f | gpu q=%.0f h=%.0f"
              % (name, bl["ext_q"], bl["ext_h"], bl["gpu_q"], bl["gpu_h"]))
        if bl["ext_h"] > 0:
            print("  !! replica %s already reports external hits -- CXL wipe may not "
                  "have taken. Stop and re-check before trusting this run." % name)

    for ptok in args.prefix_tokens:
        chars = calibrate_chars(tok_base, args.model, ptok, args.probe)
        for arm in args.arms:
            dest2 = args.a if arm == "same" else args.b
            rows = []
            for s in range(args.sessions):
                rec_id = make_rec_id(run_nonce, arm, s, ptok)
                shared = make_shared(run_nonce, arm, s, ptok, chars, rec_id)
                ntok = count_tokens(tok_base, args.model, shared)

                pre_a, pre_b = scrape(m_base_a), scrape(m_base_b)
                t1 = generate(args.a, args.model, shared + Q1,
                              args.max_tokens, False)
                mid_a, mid_b = scrape(m_base_a), scrape(m_base_b)
                t2 = generate(dest2, args.model, shared + q2_for(args.probe, rec_id),
                              args.max_tokens, args.logprobs)
                post_a, post_b = scrape(m_base_a), scrape(m_base_b)

                row = {
                    "tier": args.tier, "run_nonce": run_nonce, "arm": arm,
                    "prefix_tokens": ptok, "shared_tokens": ntok, "session": s,
                    "rec_id": rec_id,
                    "ttft1_ms": None if t1[0] is None else round(t1[0] * 1e3, 3),
                    "ttft2_ms": None if t2[0] is None else round(t2[0] * 1e3, 3),
                    "e2e1_ms": round(t1[1] * 1e3, 3), "e2e2_ms": round(t2[1] * 1e3, 3),
                    "text1": t1[2], "text2": t2[2],
                    "rec_id_ok": rec_id.lstrip("0") in t2[2].replace(" ", ""),
                    # per-request, per-replica attribution (v1 could not separate these)
                    "req1_a": delta(mid_a, pre_a), "req1_b": delta(mid_b, pre_b),
                    "req2_a": delta(post_a, mid_a), "req2_b": delta(post_b, mid_b),
                }
                if t2[3] is not None:
                    row["logprobs2"] = t2[3]
                rows.append(row)
                fh.write(json.dumps(row) + "\n")

            def agg(field, key):
                return sum(r[field][key] for r in rows)

            dest_field = "req2_a" if arm == "same" else "req2_b"
            q2 = agg(dest_field, "ext_q") + agg(dest_field, "gpu_q")
            h2 = agg(dest_field, "ext_h") + agg(dest_field, "gpu_h")
            summary = {
                "kind": "summary", "tier": args.tier, "run_nonce": run_nonce,
                "arm": arm, "prefix_tokens": ptok, "sessions": args.sessions,
                "shared_tokens_med": statistics.median([r["shared_tokens"] for r in rows]),
                # req2 ONLY, on the replica that served it: this is the C1 number.
                # With prefix caching ON (T3) the GPU cache is queried for every
                # block and the external connector only for GPU misses, so the
                # combined rate below double-counts queries -- use the ext/gpu
                # breakdown for the true per-tier rate.
                "req2_queries": q2, "req2_hits": h2,
                "req2_hit_pct": round(100.0 * h2 / q2, 2) if q2 else 0.0,
                "req2_ext_queries": agg(dest_field, "ext_q"),
                "req2_ext_hits": agg(dest_field, "ext_h"),
                "req2_gpu_queries": agg(dest_field, "gpu_q"),
                "req2_gpu_hits": agg(dest_field, "gpu_h"),
                # req1 on replica A, for diagnosing pool/cache state
                "req1_queries": agg("req1_a", "ext_q") + agg("req1_a", "gpu_q"),
                "req1_hits": agg("req1_a", "ext_h") + agg("req1_a", "gpu_h"),
                "req1_ext_queries": agg("req1_a", "ext_q"),
                "req1_ext_hits": agg("req1_a", "ext_h"),
                "req1_gpu_queries": agg("req1_a", "gpu_q"),
                "req1_gpu_hits": agg("req1_a", "gpu_h"),
                "rec_id_ok_frac": round(sum(1 for r in rows if r["rec_id_ok"])
                                        / float(len(rows)), 3),
            }
            for tag, field in (("ttft1", "ttft1_ms"), ("ttft2", "ttft2_ms")):
                v = sorted(r[field] for r in rows if r[field] is not None)
                if v:
                    summary[tag + "_p50_ms"] = round(statistics.median(v), 2)
                    summary[tag + "_p90_ms"] = round(v[int(0.90 * (len(v) - 1))], 2)
                    summary[tag + "_p99_ms"] = round(v[int(0.99 * (len(v) - 1))], 2)
            fh.write(json.dumps(summary) + "\n")
            print("  %-3s tok=%6d arm=%-5s ttft2_p50=%9.1f ms  req2_hit=%6.2f%%  "
                  "req1_hit=%d/%d  id_ok=%.0f%%"
                  % (args.tier, summary["shared_tokens_med"], arm,
                     summary.get("ttft2_p50_ms", -1), summary["req2_hit_pct"],
                     summary["req1_hits"], summary["req1_queries"],
                     100 * summary["rec_id_ok_frac"]))
    fh.close()


if __name__ == "__main__":
    main()
