#!/usr/bin/env python3
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
"""Paper figures for the cross-replica KV-reuse evaluation.

Reads bench/stats.json (written by stats.py) plus the raw jsonl for the
distribution and per-session views, and writes figs/*.pdf + figs/*.png.

Design tokens (palette, type, save/tidy helpers) live in vizstyle.py, shared
with schematics.py so the data figures and the design diagrams stay one system.
"""

import collections
import glob
import json
import os
import statistics as st

import matplotlib.pyplot as plt
from matplotlib.ticker import FixedLocator, FuncFormatter

from vizstyle import (CXL, CXL_LAT_NS, CXL_READ_GBPS, DRAM_LAT_NS, DRAM_READ_GBPS,
                      FIGS, GRID, HERE, INK, INK2, INK3, ORD, ROCE_GBPS,
                      ROCE_LAT_US, SURFACE, TIER_C, TIER_D, TIER_M, TIER_N,
                      TIERS, apply, ms, save, tidy)

apply()


# ---------------------------------------------------------------------- data load
S = json.load(open(os.path.join(HERE, "stats.json")))
LENS = S["prefix_tokens"]
TOKENS = [S["tokens_actual"][str(p)] for p in LENS]
XT = {2048: "2K", 8192: "8K", 16384: "16K", 32768: "32K"}


def cell(t, arm, p):
    return S["cells"]["%s|%s|%d" % (t, arm, p)]


def raw_rows():
    rows = []
    for f in sorted(glob.glob(os.path.join(HERE, "T?_rep?.jsonl"))):
        for line in open(f):
            r = json.loads(line)
            if r.get("kind") in (None,) and "ttft2_ms" in r:
                rows.append(r)
    return rows


ROWS = raw_rows()


# ================================================================ F5  C1 scaling
def fig_c1_scaling():
    fig, ax = plt.subplots(figsize=(3.34, 2.65))
    tidy(ax)
    for t in TIERS:
        y = [cell(t, "cross", p)["ttft2"]["p50"] for p in LENS]
        lo = [y[i] - min(cell(t, "cross", p)["rep_medians"]) for i, p in enumerate(LENS)]
        hi = [max(cell(t, "cross", p)["rep_medians"]) - y[i] for i, p in enumerate(LENS)]
        ax.errorbar(TOKENS, y, yerr=[lo, hi], color=TIER_C[t], marker=TIER_M[t],
                    linestyle=TIER_D[t], markerfacecolor=SURFACE,
                    markeredgecolor=TIER_C[t], elinewidth=1.0, capsize=2.2,
                    capthick=1.0, label=TIER_N[t], zorder=3)
    ax.set_xscale("log"); ax.set_yscale("log")
    ax.xaxis.set_major_locator(FixedLocator(TOKENS))
    ax.xaxis.set_minor_locator(FixedLocator([]))
    ax.set_xticklabels([XT[p] for p in LENS])
    ax.yaxis.set_major_locator(FixedLocator([100, 200, 500, 1000, 2000, 5000, 10000]))
    ax.yaxis.set_minor_locator(FixedLocator([]))
    ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.1f s" % (v / 1000.0)))
    ax.set_xlabel("shared prefix (tokens)")
    ax.set_ylabel("TTFT of the reusing request, p50")
    ax.set_title("Cross-node reuse: only a shared tier delivers it")

    # the one number the figure exists for
    y0 = cell("T0", "cross", LENS[-1])["ttft2"]["p50"]
    y4 = cell("T4", "cross", LENS[-1])["ttft2"]["p50"]
    x = TOKENS[-1] * 1.30
    ax.annotate("", xy=(x, y0), xytext=(x, y4), annotation_clip=False,
                arrowprops=dict(arrowstyle="<->", color=INK2, linewidth=0.9,
                                shrinkA=0, shrinkB=0))
    ax.text(x * 1.10, (y0 * y4) ** 0.5, "%.0f$\\times$" % S["speedup_cross"][str(LENS[-1])]["T0"],
            color=INK, fontsize=9, fontweight="semibold", va="center", ha="left")
    ax.set_xlim(TOKENS[0] * 0.70, TOKENS[-1] * 1.85)
    ax.set_ylim(75, 26000)
    ax.legend(loc="upper center", bbox_to_anchor=(0.46, -0.30), ncol=2)
    save(fig, "f6_c1_scaling")


# ================================================================== F6  TTFT CDF
def fig_ttft_cdf():
    """Two panels, not four: the shortest prefix (where T4's only tail lives)
    and the longest (where the gap is widest). 8k/16k are in Table 3."""
    panels = (LENS[0], LENS[-1])
    fig, axes = plt.subplots(1, 2, figsize=(6.9, 2.6), sharey=True)
    for k, (p, ax) in enumerate(zip(panels, axes)):
        tidy(ax, xgrid=True)
        for t in TIERS:
            v = sorted(cell(t, "cross", p)["samples"])
            yy = [(i + 1) / len(v) for i in range(len(v))]
            ax.step([v[0]] + v, [0] + yy, where="post", color=TIER_C[t],
                    linestyle=TIER_D[t], label=TIER_N[t], zorder=3)
        ax.set_xscale("log")
        ax.set_xlim(75, 34000)
        ax.set_ylim(0, 1.03)
        ax.xaxis.set_major_locator(FixedLocator([100, 300, 1000, 3000, 10000]))
        ax.xaxis.set_minor_locator(FixedLocator([]))
        ax.xaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.1f s" % (v / 1000.0)))
        ax.set_yticks([0, 0.5, 0.9, 1.0])
        ax.set_yticklabels(["0.0", "0.5", "0.9", "1.0"])
        ax.set_title("%s-token shared prefix" % XT[p], fontsize=8.5)
        ax.set_xlabel("TTFT of the reusing request (log)")
        # direct labels on the curves themselves
        v4 = sorted(cell("T4", "cross", p)["samples"])
        ax.text(v4[len(v4) // 2] * 0.82, 0.62, "T4", color=TIER_C["T4"],
                fontsize=8.5, fontweight="semibold", ha="right", va="center")
        v0 = sorted(cell("T0", "cross", p)["samples"])
        ax.text(v0[len(v0) // 2] * 1.9, 0.44, "T0/T1/T2", color=INK2, fontsize=8,
                ha="left", va="center")
        if k == 0:
            ax.set_ylabel("fraction of requests")
            # the warm-up outlier gets its own figure (F9); naming it here too
            # only crowds the panel.
    handles, labels = axes[0].get_legend_handles_labels()
    fig.legend(handles, labels, loc="lower center", bbox_to_anchor=(0.5, -0.10),
               ncol=4, columnspacing=1.6)
    fig.suptitle("Distribution of cross-node reuse TTFT (n=60 per tier per panel, 3 reps)",
                 x=0.005, ha="left", fontsize=9.5, fontweight="semibold", color=INK)
    fig.tight_layout(rect=(0, 0.02, 1, 0.93))
    save(fig, "f9_ttft_cdf")


# ============================================================== F7  sharing gap
def fig_sharing_gap():
    fig, axes = plt.subplots(1, 2, figsize=(6.9, 2.75), sharey=True)
    for ax, p in zip(axes, (LENS[0], LENS[-1])):
        tidy(ax)
        w = 0.36
        for i, t in enumerate(TIERS):
            vals = {}
            for j, arm in enumerate(("same", "cross")):
                d = cell(t, arm, p)["ttft2"]["p50"]
                vals[arm] = d
                # 2px surface gap between adjacent bars, no borders
                ax.bar(i + (j - 0.5) * (w + 0.035), d, width=w,
                       color=TIER_C[t], alpha=1.0 if arm == "same" else 0.28,
                       hatch=None if arm == "same" else "////",
                       edgecolor=TIER_C[t], linewidth=0 if arm == "same" else 0.8,
                       zorder=3)
            # label the ratio, not both bars: the ratio IS the finding
            g = vals["cross"] / vals["same"]
            hero = t == "T4"
            ax.text(i, max(vals.values()) * 1.45, "%.1f$\\times$" % g if g >= 2
                    else "%.2f$\\times$" % g, ha="center", va="bottom",
                    fontsize=8.5, color=INK if hero else INK2,
                    fontweight="semibold" if hero else "normal")
        ax.set_yscale("log")
        ax.set_ylim(60, 90000)
        ax.yaxis.set_major_locator(FixedLocator([100, 1000, 10000]))
        ax.yaxis.set_minor_locator(FixedLocator([]))
        ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.1f s" % (v / 1000.0)))
        ax.set_xticks(range(len(TIERS)))
        ax.set_xticklabels([TIER_N[t].split("  ")[0] for t in TIERS])
        ax.set_xlim(-0.62, len(TIERS) - 0.38)
        ax.set_title("%s-token shared prefix" % XT[p], fontsize=8.5)
        ax.set_xlabel("tier")
    axes[0].set_ylabel("TTFT of the reusing request, p50")
    axes[0].text(-0.45, 62000, "labels: cross / same ratio", fontsize=7.2, color=INK2,
                 ha="left", va="top")
    h = [plt.Rectangle((0, 0), 1, 1, facecolor=INK3, edgecolor="none"),
         plt.Rectangle((0, 0), 1, 1, facecolor="#dcdbd6", edgecolor=INK3,
                       hatch="////", linewidth=0.8)]
    fig.legend(h, ["reuse on the same node", "reuse on the other node"],
               loc="lower center", bbox_to_anchor=(0.5, -0.10), ncol=2,
               columnspacing=2.0)
    fig.suptitle("The sharing gap: node-local tiers lose the hit when the request moves",
                 x=0.005, ha="left", fontsize=9.5, fontweight="semibold", color=INK)
    fig.tight_layout(rect=(0, 0.03, 1, 0.93))
    save(fig, "f7_sharing_gap")


# ======================================================== F8  hit rate + headroom
def fig_hitrate_headroom():
    fig, axes = plt.subplots(1, 2, figsize=(6.9, 2.65))

    ax = axes[0]; tidy(ax)
    hit = [cell("T4", "cross", p)["req2_hit_pct"] for p in LENS]
    ax.plot(TOKENS, hit, color=TIER_C["T4"], marker=TIER_M["T4"],
            markerfacecolor=SURFACE, markeredgecolor=TIER_C["T4"], zorder=3)
    for x, y in zip(TOKENS[1:], hit[1:]):
        ax.annotate("%.1f%%" % y, (x, y), textcoords="offset points",
                    xytext=(0, 9), ha="center", fontsize=7.5, color=INK2)
    ax.annotate("%.1f%%" % hit[0], (TOKENS[0], hit[0]), textcoords="offset points",
                xytext=(3, -10), ha="left", fontsize=7.5, color=INK2)
    ax.text(TOKENS[1] * 0.80, 93.2,
            "the residual miss is the trailing partial block: the\noffload"
            " granularity is 256 tokens, so a prefix that is\nnot a multiple of"
            " 256 recomputes its last block\non every tier",
            color=INK2, fontsize=7.0, ha="left", va="bottom", linespacing=1.4)
    ax.set_xscale("log")
    ax.xaxis.set_major_locator(FixedLocator(TOKENS))
    ax.xaxis.set_minor_locator(FixedLocator([]))
    ax.set_xticklabels([XT[p] for p in LENS])
    ax.set_ylim(93, 100.8)
    ax.yaxis.set_major_locator(FixedLocator([94, 96, 98, 100]))
    ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.0f%%" % v))
    ax.set_xlabel("shared prefix (tokens)")
    ax.set_ylabel("cross-node external KV hit rate")
    ax.set_title("(a) Hits on essentially every block")

    ax = axes[1]; tidy(ax)
    eff = [S["reload_rates"][str(p)]["eff_GiBps"] * (1024 ** 3) / 1e9 for p in LENS]
    ax.axhline(CXL_READ_GBPS, color=INK3, linewidth=1.0, linestyle=(0, (4, 2)), zorder=2)
    ax.text(TOKENS[0] * 0.94, CXL_READ_GBPS - 0.9,
            "CXL fabric read ceiling, measured: %.0f GB/s" % CXL_READ_GBPS,
            color=INK2, fontsize=7.2, va="top", ha="left")
    ax.axhline(ROCE_GBPS, color=INK3, linewidth=1.0, linestyle=(0, (1.5, 1.5)), zorder=2)
    ax.text(TOKENS[0] * 0.94, ROCE_GBPS - 0.9, "100 GbE RoCEv2: %.2f GB/s" % ROCE_GBPS,
            color=INK2, fontsize=7.2, va="top", ha="left")
    ax.plot(TOKENS, eff, color=TIER_C["T4"], marker=TIER_M["T4"],
            markerfacecolor=SURFACE, markeredgecolor=TIER_C["T4"], zorder=3)
    ax.annotate("%.1f GB/s achieved" % eff[-1], (TOKENS[-1], eff[-1]),
                textcoords="offset points", xytext=(-3, 8), fontsize=7.5,
                color=TIER_C["T4"], fontweight="semibold", ha="right")
    ax.annotate("%.1f$\\times$ headroom left\nin the fabric"
                % (CXL_READ_GBPS / eff[-1]),
                (TOKENS[-1] * 0.99, (CXL_READ_GBPS + eff[-1]) / 2.0),
                textcoords="offset points", xytext=(-4, 0), fontsize=7.2,
                color=INK2, ha="right", va="center", linespacing=1.35)
    ax.set_xscale("log")
    ax.xaxis.set_major_locator(FixedLocator(TOKENS))
    ax.xaxis.set_minor_locator(FixedLocator([]))
    ax.set_xticklabels([XT[p] for p in LENS])
    ax.set_ylim(0, CXL_READ_GBPS * 1.12)
    ax.set_xlabel("shared prefix (tokens)")
    ax.set_ylabel("effective KV read rate (GB/s)")
    ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.0f" % v))
    ax.set_title("(b) The host path, not the fabric, is the limit")
    fig.tight_layout()
    save(fig, "f8_hitrate_headroom")


# ================================================================== F9  warm-up
def fig_warmup():
    fig, ax = plt.subplots(figsize=(3.34, 2.5))
    tidy(ax)
    by = collections.defaultdict(lambda: collections.defaultdict(list))
    for r in ROWS:
        if r["tier"] == "T4" and r["arm"] == "cross" and r["ttft2_ms"]:
            by[r["prefix_tokens"]][r["session"]].append(r["ttft2_ms"])
    for i, p in enumerate(LENS):
        xs = sorted(by[p])
        ys = [st.median(by[p][s]) for s in xs]
        ax.plot(xs, ys, color=ORD[i], marker="o", markersize=3.2,
                markerfacecolor=ORD[i], markeredgewidth=0, linewidth=1.4,
                label="%s tokens" % XT[p], zorder=3 + i)
    ax.set_yscale("log")
    ax.yaxis.set_major_locator(FixedLocator([100, 200, 300, 500]))
    ax.yaxis.set_minor_locator(FixedLocator([]))
    ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: ms(v)))
    ax.set_xticks([0, 5, 10, 15, 19])
    ax.set_xlim(-1.2, 21)
    ax.set_ylim(85, 750)
    ax.set_xlabel("session index (2K cell runs first, so it holds the first touch)")
    ax.set_ylabel("TTFT of the reusing request")
    ax.set_title("The reader pays first-touch cost once, per process")
    s0 = st.median(by[LENS[0]][0])
    ax.annotate("first CXL read on this replica:\nDAX page faults + staging setup",
                (0, s0), textcoords="offset points", xytext=(18, 12),
                fontsize=7.2, color=INK2, va="center", ha="left", linespacing=1.35,
                arrowprops=dict(arrowstyle="-", color=INK3, linewidth=0.8,
                                shrinkA=2, shrinkB=3))
    for i, p in enumerate(LENS):
        ax.annotate("%s" % XT[p], (19, st.median(by[p][19])),
                    textcoords="offset points", xytext=(5, 0), fontsize=7.5,
                    color=ORD[i], fontweight="semibold", va="center", ha="left")
    ax.legend(loc="upper center", bbox_to_anchor=(0.52, -0.32), ncol=4,
              columnspacing=1.0, handlelength=1.6)
    save(fig, "f10_warmup")


# ========================================================= PD  TTFT1 CXL vs RDMA
def _load_pd_ttft1(pattern):
    """Return {prefix_tokens: [ttft1_ms]} from PD jsonl files."""
    by = {}
    for f in sorted(glob.glob(os.path.join(HERE, pattern))):
        for line in open(f):
            r = json.loads(line)
            if r.get("kind") == "meta":
                continue
            if r.get("ttft1_ms") is not None:
                by.setdefault(r["prefix_tokens"], []).append(r["ttft1_ms"])
    return by


def fig_pd_ttft1():
    """P/D disaggregation: TTFT1 (prefill first token) CXL vs RDMA, box + error bar."""
    cxl = _load_pd_ttft1("PD_CXL_rep*.jsonl")
    rdma = _load_pd_ttft1("PD_RDMA_rep*.jsonl")
    cxl_med = [st.median(cxl[p]) for p in LENS]
    rdma_med = [st.median(rdma[p]) for p in LENS]
    gaps = [(cxl_med[i] - rdma_med[i]) / rdma_med[i] * 100 for i in range(len(LENS))]

    fig, ax = plt.subplots(figsize=(3.34, 2.65))
    tidy(ax)

    # box plots (f6 style: errorbar with markers + box overlay)
    ax.errorbar(TOKENS, rdma_med,
                yerr=[[rdma_med[i] - sorted(rdma[LENS[i]])[len(rdma[LENS[i]]) // 4] for i in range(len(LENS))],
                      [sorted(rdma[LENS[i]])[3 * len(rdma[LENS[i]]) // 4] - rdma_med[i] for i in range(len(LENS))]],
                color=TIER_C["T3"], marker=TIER_M["T3"],
                linestyle=TIER_D["T3"], markerfacecolor=SURFACE,
                markeredgecolor=TIER_C["T3"], elinewidth=1.0, capsize=2.2,
                capthick=1.0, label="RDMA (Mooncake)", zorder=3)
    ax.errorbar(TOKENS, cxl_med,
                yerr=[[cxl_med[i] - sorted(cxl[LENS[i]])[len(cxl[LENS[i]]) // 4] for i in range(len(LENS))],
                      [sorted(cxl[LENS[i]])[3 * len(cxl[LENS[i]]) // 4] - cxl_med[i] for i in range(len(LENS))]],
                color=CXL, marker=TIER_M["T4"],
                linestyle=TIER_D["T4"], markerfacecolor=SURFACE,
                markeredgecolor=CXL, elinewidth=1.0, capsize=2.2,
                capthick=1.0, label="CXL (shared)", zorder=3)

    ax.set_xscale("log"); ax.set_yscale("log")
    ax.xaxis.set_major_locator(FixedLocator(TOKENS))
    ax.xaxis.set_minor_locator(FixedLocator([]))
    ax.set_xticklabels([XT[p] for p in LENS])
    ax.yaxis.set_major_locator(FixedLocator([500, 1000, 2000, 5000, 10000, 20000]))
    ax.yaxis.set_minor_locator(FixedLocator([]))
    ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.1f s" % (v / 1000.0)))
    ax.set_xlabel("shared prefix (tokens)")
    ax.set_ylabel("TTFT of the none-reuse request, p50")
    ax.set_title("P/D disaggregation: CXL vs RDMA")

    # gap annotation (f6 style: arrow + label)
    x = TOKENS[-1] * 1.30
    ax.annotate("", xy=(x, cxl_med[-1]), xytext=(x, rdma_med[-1]), annotation_clip=False,
                arrowprops=dict(arrowstyle="<->", color=INK2, linewidth=0.9,
                                shrinkA=0, shrinkB=0))
    ax.text(x * 1.10, (cxl_med[-1] * rdma_med[-1]) ** 0.5,
            "+%.1f%%" % gaps[-1],
            color=INK, fontsize=9, fontweight="semibold", va="center", ha="left")
    ax.set_xlim(TOKENS[0] * 0.70, TOKENS[-1] * 1.85)
    ax.set_ylim(400, 30000)
    ax.legend(loc="upper center", bbox_to_anchor=(0.46, -0.30), ncol=2)
    save(fig, "f11_pd_ttft1")


# ============================================================= F1  tier tradeoff
def fig_tier_tradeoff():
    """Motivation: CXL is the only *shared* tier at memory latency."""
    fig, ax = plt.subplots(figsize=(3.34, 2.6))
    tidy(ax, xgrid=True)
    pts = [
        ("local DRAM",   DRAM_LAT_NS,           DRAM_READ_GBPS, False, TIER_C["T1"]),
        ("CXL (shared)", sum(CXL_LAT_NS) / 2.0, CXL_READ_GBPS,  True,  TIER_C["T4"]),
        ("RoCEv2 100 GbE", ROCE_LAT_US * 1000,  ROCE_GBPS,      True,  TIER_C["T0"]),
    ]
    off = {"local DRAM": ((0, 13), "center"), "CXL (shared)": ((0, 13), "center"),
           "RoCEv2 100 GbE": ((9, 9), "left")}
    for name, lat, bw, shared, c in pts:
        ax.scatter([lat], [bw], s=74, facecolor=c if shared else SURFACE,
                   edgecolor=c, linewidth=1.6, zorder=4)
        ax.annotate(name, (lat, bw), textcoords="offset points",
                    xytext=off[name][0], ha=off[name][1], fontsize=7.8,
                    color=INK, fontweight="semibold")
    ax.annotate("%.0f-%.0f ns\n%.0f GB/s" % (CXL_LAT_NS[0], CXL_LAT_NS[1], CXL_READ_GBPS),
                (sum(CXL_LAT_NS) / 2.0, CXL_READ_GBPS), textcoords="offset points",
                xytext=(0, -12), ha="center", va="top", fontsize=7.0, color=INK2,
                linespacing=1.3)
    ax.text(2100, 200, "vs the RDMA fabric:\n2.4$\\times$ lower latency\n2.2$\\times$ more bandwidth",
            fontsize=7.2, color=INK2, ha="right", va="center", linespacing=1.4)
    ax.set_xscale("log"); ax.set_yscale("log")
    ax.set_xlim(75, 3200); ax.set_ylim(8, 460)
    ax.xaxis.set_major_locator(FixedLocator([100, 300, 1000, 3000]))
    ax.xaxis.set_minor_locator(FixedLocator([]))
    ax.xaxis.set_major_formatter(FuncFormatter(
        lambda v, _: "%.0f ns" % v))
    ax.yaxis.set_major_locator(FixedLocator([10, 30, 100, 300]))
    ax.yaxis.set_minor_locator(FixedLocator([]))
    ax.yaxis.set_major_formatter(FuncFormatter(lambda v, _: "%.0f" % v))
    ax.set_xlabel("idle read latency (log)")
    ax.set_ylabel("read bandwidth, GB/s (log)")
    ax.set_title("Measured KV-tier trade-off")
    h = [plt.Line2D([], [], marker="o", linestyle="none", markersize=7,
                    markerfacecolor=INK3, markeredgecolor=INK3, label="shareable across nodes"),
         plt.Line2D([], [], marker="o", linestyle="none", markersize=7,
                    markerfacecolor=SURFACE, markeredgecolor=INK3, label="node-local only")]
    ax.legend(handles=h, loc="upper center", bbox_to_anchor=(0.5, -0.26), ncol=2)
    save(fig, "f1_tier_tradeoff")


if __name__ == "__main__":
    print("writing figures to %s" % FIGS)
    fig_tier_tradeoff()
    fig_c1_scaling()
    fig_ttft_cdf()
    fig_sharing_gap()
    fig_hitrate_headroom()
    fig_warmup()
    fig_pd_ttft1()
