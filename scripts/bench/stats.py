#!/usr/bin/env python3
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
"""Full statistical digest of the xshare v2 dataset (bench/T*_rep*.jsonl).

Emits a human-readable report on stdout and a machine-readable stats.json that
the plotting script consumes, so figures and paper text cannot drift apart.
"""

import collections
import glob
import json
import os
import statistics as st

HERE = os.path.dirname(os.path.abspath(__file__))
TIERS = ["T0", "T1", "T2", "T3", "T4"]
TIER_LABEL = {
    "T0": "T0 no reuse",
    "T1": "T1 VRAM prefix cache",
    "T2": "T2 CPU DRAM offload",
    "T3": "T3 RDMA",
    "T4": "T4 shared CXL",
}


def load(pattern):
    rows, summaries, metas = [], [], []
    for f in sorted(glob.glob(os.path.join(HERE, pattern))):
        rep = os.path.basename(f)
        for line in open(f):
            r = json.loads(line)
            r["_file"] = rep
            kind = r.get("kind")
            if kind == "meta":
                metas.append(r)
            elif kind == "summary":
                summaries.append(r)
            else:
                rows.append(r)
    return rows, summaries, metas


def pct(v, p):
    v = sorted(v)
    if not v:
        return float("nan")
    return v[min(len(v) - 1, int(round(p * (len(v) - 1))))]


def describe(v):
    v = sorted(v)
    return {
        "n": len(v),
        "mean": st.mean(v),
        "p50": st.median(v),
        "p90": pct(v, 0.90),
        "p95": pct(v, 0.95),
        "p99": pct(v, 0.99),
        "min": v[0],
        "max": v[-1],
        "stdev": st.stdev(v) if len(v) > 1 else 0.0,
        "tail_ratio": pct(v, 0.99) / st.median(v),
    }


def main():
    rows, summaries, metas = load("T?_rep?.jsonl")
    out = {"tiers": TIERS, "tier_label": TIER_LABEL}

    # ------------------------------------------------------------------ cells
    cells = collections.defaultdict(list)     # (tier, arm, ptok) -> rows
    for r in rows:
        cells[(r["tier"], r["arm"], r["prefix_tokens"])].append(r)

    lens = sorted({k[2] for k in cells})
    out["prefix_tokens"] = lens
    # measured (tokenizer-exact) prompt length per nominal bucket
    out["tokens_actual"] = {
        str(p): st.median([r["shared_tokens"] for k, rs in cells.items()
                           if k[2] == p for r in rs]) for p in lens
    }

    cell_stats = {}
    for (tier, arm, p), rs in sorted(cells.items()):
        # warmup: session 0 of each (tier, arm, ptok, rep) cell pays first-touch
        # DAX faults + staging-buffer setup; keep both views.
        warm = [r for r in rs if r["session"] > 0]
        d = {
            "tier": tier, "arm": arm, "ptok": p,
            "tokens": st.median([r["shared_tokens"] for r in rs]),
            "reps": len({r["run_nonce"] for r in rs}),
            "ttft2": describe([r["ttft2_ms"] for r in rs if r["ttft2_ms"]]),
            "ttft2_warm": describe([r["ttft2_ms"] for r in warm if r["ttft2_ms"]]),
            "ttft1": describe([r["ttft1_ms"] for r in rs if r["ttft1_ms"]]),
            "e2e2": describe([r["e2e2_ms"] for r in rs if r["e2e2_ms"]]),
            "samples": [r["ttft2_ms"] for r in rs if r["ttft2_ms"]],
        }
        # per-rep medians -> across-rep spread (the error bars)
        by_rep = collections.defaultdict(list)
        for r in rs:
            if r["ttft2_ms"]:
                by_rep[r["run_nonce"]].append(r["ttft2_ms"])
        d["rep_medians"] = sorted(st.median(v) for v in by_rep.values())
        # hit rate on the replica that actually served req2
        f = "req2_a" if arm == "same" else "req2_b"
        q = sum(r[f]["ext_q"] + r[f]["gpu_q"] for r in rs)
        h = sum(r[f]["ext_h"] + r[f]["gpu_h"] for r in rs)
        d["req2_queries"], d["req2_hits"] = q, h
        d["req2_hit_pct"] = 100.0 * h / q if q else 0.0
        qe = sum(r[f]["ext_q"] for r in rs)
        he = sum(r[f]["ext_h"] for r in rs)
        d["req2_ext_pct"] = 100.0 * he / qe if qe else 0.0
        # req1 must NOT hit: it is the first time these tokens are ever sent
        q1 = sum(r["req1_a"]["ext_q"] + r["req1_a"]["gpu_q"] for r in rs)
        h1 = sum(r["req1_a"]["ext_h"] + r["req1_a"]["gpu_h"] for r in rs)
        d["req1_hit_pct"] = 100.0 * h1 / q1 if q1 else 0.0
        # blocks: offload granularity is 256 tokens; the trailing partial block is
        # always recomputed, which is the whole of the residual miss rate. The
        # ceiling must be aggregated the same way the hit rate is -- summed
        # numerator over summed denominator -- and the denominator is the served
        # request's FULL prompt (shared prefix + question), which is what the
        # queries counter reports. A per-request median of the ratio does not
        # reproduce the aggregate and made the 8k point look like a violation.
        aligned = sum((r["shared_tokens"] // 256) * 256 for r in rs)
        d["aligned_frac"] = 100.0 * aligned / q if q else float("nan")
        d["aligned_tokens"] = aligned
        cell_stats["%s|%s|%d" % (tier, arm, p)] = d
    out["cells"] = cell_stats

    def C(tier, arm, p):
        return cell_stats["%s|%s|%d" % (tier, arm, p)]

    # ------------------------------------------------------------------ report
    print("=" * 100)
    print("DATASET")
    print("=" * 100)
    print("  runs        : %d meta records, %d request rows, %d cell summaries"
          % (len(metas), len(rows), len(summaries)))
    print("  model       : %s" % metas[0]["model"])
    print("  reps        : %s" % ", ".join(sorted({m["run_nonce"] for m in metas})))
    print("  sessions    : %d per (tier, arm, prefix) cell per rep -> n=%d pooled"
          % (metas[0]["sessions"], 3 * metas[0]["sessions"]))
    print("  prefix (nominal -> tokenizer-exact median):")
    for p in lens:
        print("      %6d -> %6.0f" % (p, out["tokens_actual"][str(p)]))

    print()
    print("=" * 100)
    print("TABLE 1  req2 TTFT (ms), pooled n=60 per cell.  cross = req2 served by")
    print("         the OTHER node, so only a shared tier can serve it.")
    print("=" * 100)
    hdr = ("%-4s %-5s %6s | %8s %8s %8s %8s %8s %8s | %7s %8s"
           % ("tier", "arm", "tokens", "mean", "p50", "p90", "p99", "max",
              "stdev", "p99/p50", "hit%"))
    print(hdr); print("-" * len(hdr))
    for tier in TIERS:
        for arm in ("same", "cross"):
            for p in lens:
                d = C(tier, arm, p); s = d["ttft2"]
                print("%-4s %-5s %6d | %8.1f %8.1f %8.1f %8.1f %8.1f %8.1f | %7.2f %7.1f%%"
                      % (tier, arm, d["tokens"], s["mean"], s["p50"], s["p90"],
                         s["p99"], s["max"], s["stdev"], s["tail_ratio"],
                         d["req2_hit_pct"]))
        print()

    print("=" * 100)
    print("TABLE 2  C1 -- cross-node reuse. Speedup of shared CXL over each tier")
    print("=" * 100)
    hdr = ("%8s | %10s %10s %10s %10s | %8s %8s %8s"
           % ("tokens", "T0 p50", "T1 p50", "T2 p50", "T4 p50",
              "vs T0", "vs T1", "vs T2"))
    print(hdr); print("-" * len(hdr))
    speedups = {}
    for p in lens:
        m = {t: C(t, "cross", p)["ttft2"]["p50"] for t in TIERS}
        sp = {t: m[t] / m["T4"] for t in ("T0", "T1", "T2")}
        speedups[str(p)] = sp
        print("%8d | %10.1f %10.1f %10.1f %10.1f | %7.1fx %7.1fx %7.1fx"
              % (C("T0", "cross", p)["tokens"], m["T0"], m["T1"], m["T2"], m["T4"],
                 sp["T0"], sp["T1"], sp["T2"]))
    out["speedup_cross"] = speedups

    print()
    print("=" * 100)
    print("TABLE 3  the sharing gap: cross/same ratio. 1.0 = the tier shares")
    print("         perfectly; >>1 = the tier is node-local and collapses to recompute.")
    print("=" * 100)
    hdr = "%8s | " % "tokens" + "".join("%12s" % t for t in TIERS)
    print(hdr); print("-" * len(hdr))
    gap = {}
    for p in lens:
        line = "%8d | " % C("T0", "cross", p)["tokens"]
        gap[str(p)] = {}
        for t in TIERS:
            g = C(t, "cross", p)["ttft2"]["p50"] / C(t, "same", p)["ttft2"]["p50"]
            gap[str(p)][t] = g
            line += "%11.2fx" % g
        print(line)
    out["sharing_gap"] = gap

    print()
    print("=" * 100)
    print("TABLE 4  reproducibility -- per-rep median TTFT2 (ms), cross arm")
    print("=" * 100)
    hdr = "%-4s %8s | %10s %10s %10s | %8s" % ("tier", "tokens", "rep A", "rep B", "rep C", "spread")
    print(hdr); print("-" * len(hdr))
    for tier in TIERS:
        for p in lens:
            d = C(tier, "cross", p); m = d["rep_medians"]
            print("%-4s %8d | %10.1f %10.1f %10.1f | %7.1f%%"
                  % (tier, d["tokens"], m[0], m[1], m[2],
                     100.0 * (m[-1] - m[0]) / st.median(m)))
        print()

    print("=" * 100)
    print("TABLE 5  hit rate vs block alignment. Offload block = 256 tokens; the")
    print("         trailing partial block is recomputed on every tier, so the")
    print("         aligned fraction is the ceiling on any hit rate.")
    print("=" * 100)
    hdr = ("%-4s %8s | %9s %9s %9s | %10s %10s"
           % ("tier", "tokens", "hit%", "ceiling%", "shortfall", "queries", "hits"))
    print(hdr); print("-" * len(hdr))
    for tier in TIERS:
        for p in lens:
            d = C(tier, "cross", p)
            print("%-4s %8d | %8.2f%% %8.2f%% %8.2f%% | %10.0f %10.0f"
                  % (tier, d["tokens"], d["req2_hit_pct"], d["aligned_frac"],
                     d["aligned_frac"] - d["req2_hit_pct"],
                     d["req2_queries"], d["req2_hits"]))
        print()

    print("=" * 100)
    print("TABLE 6  warm-up cost. Session 0 of each cell pays first-touch DAX page")
    print("         faults + staging setup. 'warm' drops session 0 (n=57).")
    print("=" * 100)
    hdr = ("%-4s %8s | %9s %9s | %9s %9s | %9s"
           % ("tier", "tokens", "p50 all", "p50 warm", "p99 all", "p99 warm", "s0 med"))
    print(hdr); print("-" * len(hdr))
    for tier in TIERS:
        for p in lens:
            d = C(tier, "cross", p)
            s0 = [r["ttft2_ms"] for r in cells[(tier, "cross", p)]
                  if r["session"] == 0 and r["ttft2_ms"]]
            print("%-4s %8d | %9.1f %9.1f | %9.1f %9.1f | %9.1f"
                  % (tier, d["tokens"], d["ttft2"]["p50"], d["ttft2_warm"]["p50"],
                     d["ttft2"]["p99"], d["ttft2_warm"]["p99"], st.median(s0)))
        print()

    print("=" * 100)
    print("TABLE 7  cold prefill (req1, never cached anywhere) -- the recompute cost")
    print("         that reuse avoids, and the node asymmetry caveat.")
    print("=" * 100)
    hdr = ("%8s | %10s %10s | %10s %10s | %10s"
           % ("tokens", "T0 same", "T0 cross", "T4 same", "T4 cross", "pooled p50"))
    print(hdr); print("-" * len(hdr))
    for p in lens:
        pooled = [r["ttft1_ms"] for t in TIERS for a in ("same", "cross")
                  for r in cells[(t, a, p)] if r["ttft1_ms"]]
        print("%8d | %10.1f %10.1f | %10.1f %10.1f | %10.1f"
              % (C("T0", "cross", p)["tokens"],
                 C("T0", "same", p)["ttft1"]["p50"], C("T0", "cross", p)["ttft1"]["p50"],
                 C("T4", "same", p)["ttft1"]["p50"], C("T4", "cross", p)["ttft1"]["p50"],
                 st.median(pooled)))
    out["ttft1_pooled_p50"] = {
        str(p): st.median([r["ttft1_ms"] for t in TIERS for a in ("same", "cross")
                           for r in cells[(t, a, p)] if r["ttft1_ms"]]) for p in lens}

    # effective KV reload rate implied by T4's TTFT
    print()
    print("=" * 100)
    print("DERIVED  effective reload rate for T4 cross (tokens / TTFT2), vs the")
    print("         recompute rate of the same prefill on the GPU.")
    print("=" * 100)
    print("%8s | %14s %14s | %12s" % ("tokens", "T4 tok/s", "recompute tok/s", "ratio"))
    kv_per_tok = 2 * 28 * 4 * 128 * 2 / 1024.0  # Qwen2.5-7B: 28 layers, 4 KV heads, d=128, bf16 -> KiB/token
    rates = {}
    for p in lens:
        d = C("T4", "cross", p)
        t4 = d["tokens"] / (d["ttft2"]["p50"] / 1e3)
        rc = d["tokens"] / (C("T0", "cross", p)["ttft2"]["p50"] / 1e3)
        rates[str(p)] = {"t4_tok_s": t4, "recompute_tok_s": rc,
                         "kv_MiB": d["tokens"] * kv_per_tok / 1024.0,
                         "eff_GiBps": d["tokens"] * kv_per_tok / 1024.0 / 1024.0
                                      / (d["ttft2"]["p50"] / 1e3)}
        print("%8d | %14.0f %14.0f | %11.1fx" % (d["tokens"], t4, rc, t4 / rc))
    print("\n  KV footprint per token (Qwen2.5-7B, GQA 4 KV heads x 128, bf16, 28 layers)"
          " = %.1f KiB" % kv_per_tok)
    for p in lens:
        r = rates[str(p)]
        print("      %6d tok -> %7.1f MiB KV, effective read %.2f GiB/s"
              % (out["tokens_actual"][str(p)], r["kv_MiB"], r["eff_GiBps"]))
    out["reload_rates"] = rates

    # ----------------------------------------------------------- side datasets
    print()
    print("=" * 100)
    print("E0  output equality, T0 vs T4 on IDENTICAL prompts (run_nonce=e0fixed)")
    print("=" * 100)
    e0 = {}
    for tag in ("T0", "T4"):
        rs, _, _ = load("e0_%s.jsonl" % tag)
        e0[tag] = {r["session"]: r for r in rs}
    both = sorted(set(e0["T0"]) & set(e0["T4"]))
    same_txt = 0
    for s in both:
        a, b = e0["T0"][s], e0["T4"][s]
        eq = a["text2"].strip() == b["text2"].strip()
        same_txt += eq
        print("  s%-2d  T0 ttft2=%8.1f ms  T4 ttft2=%8.1f ms  %5.1fx   text_equal=%s"
              % (s, a["ttft2_ms"], b["ttft2_ms"], a["ttft2_ms"] / b["ttft2_ms"], eq))
    print("  --> identical continuations: %d/%d" % (same_txt, len(both)))
    print("  NOTE: this is a determinism probe, not a KV-integrity proof. The trailing")
    print("        partial block is recomputed on both tiers and bf16 batch-shape")
    print("        differences can flip argmax on near-ties.")
    out["e0"] = {
        "n": len(both), "text_equal": same_txt,
        "t0_p50": st.median([e0["T0"][s]["ttft2_ms"] for s in both]),
        "t4_p50": st.median([e0["T4"][s]["ttft2_ms"] for s in both]),
        "t0_ttft1_p50": st.median([e0["T0"][s]["ttft1_ms"] for s in both]),
        "t4_ttft1_p50": st.median([e0["T4"][s]["ttft1_ms"] for s in both]),
    }
    print("  T0 p50 %.1f ms vs T4 p50 %.1f ms -> %.1fx on identical prompts"
          % (out["e0"]["t0_p50"], out["e0"]["t4_p50"],
             out["e0"]["t0_p50"] / out["e0"]["t4_p50"]))

    print()
    print("=" * 100)
    print("ALIAS  no-false-hit control (alias_T4.jsonl): does the bitmap report hits")
    print("       for keys it never stored?")
    print("=" * 100)
    ar, asum, _ = load("alias_T4.jsonl")
    for arm in ("same", "cross"):
        rs = [r for r in ar if r["arm"] == arm]
        if not rs:
            continue
        f = "req2_a" if arm == "same" else "req2_b"
        q = sum(r[f]["ext_q"] for r in rs); h = sum(r[f]["ext_h"] for r in rs)
        q1 = sum(r["req1_a"]["ext_q"] for r in rs)
        h1 = sum(r["req1_a"]["ext_h"] for r in rs)
        print("  arm=%-5s n=%d  req1 ext %5.0f/%5.0f = %5.1f%%   req2 ext %5.0f/%5.0f = %5.1f%%"
              % (arm, len(rs), h1, q1, 100.0 * h1 / q1 if q1 else 0,
                 h, q, 100.0 * h / q if q else 0))
    print("  req1 is the first time those tokens are ever sent -> must be ~0%.")

    print()
    print("=" * 100)
    print("SANITY")
    print("=" * 100)
    bad = 0
    for k, d in cell_stats.items():
        if d["req1_hit_pct"] > 5.0:
            print("  !! %s req1 hit=%.1f%% -- prompt leakage" % (k, d["req1_hit_pct"]))
            bad += 1
    print("  req1 leakage cells: %d / %d (threshold 5%%)" % (bad, len(cell_stats)))
    n_null = sum(1 for r in rows if r["ttft2_ms"] is None or r["ttft1_ms"] is None)
    print("  rows with a missing TTFT: %d / %d" % (n_null, len(rows)))
    print("  rec_id_ok true fraction: %.1f%% (useless as a probe -- 0%% on T0 too)"
          % (100.0 * sum(1 for r in rows if r["rec_id_ok"]) / len(rows)))

    with open(os.path.join(HERE, "stats.json"), "w") as fh:
        json.dump(out, fh, indent=1)
    print("\nwrote %s" % os.path.join(HERE, "stats.json"))


if __name__ == "__main__":
    main()
