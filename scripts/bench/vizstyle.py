#!/usr/bin/env python3
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
"""Shared figure design tokens for the paper's figures.

Imported by plots.py (data figures) and schematics.py (design diagrams) so a
palette or type change lands in both. Values are the dataviz reference palette:
the categorical slots used here validate all-pairs in light mode (worst CVD
dE 9.2, worst normal-vision dE 16.3), and the ordinal ramp is the blue steps
250/350/450/600 validated with --ordinal. Aqua sits at 2.74:1 against the
surface, so the relief rule applies -- figures carry direct labels and the
numbers also appear in the tables.

Print figures: light surface only (a LaTeX figure has one rendering), and every
series carries a distinct marker and dash so identity survives greyscale.
"""

import os

import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt

HERE = os.path.dirname(os.path.abspath(__file__))
FIGS = os.path.join(os.path.dirname(HERE), "figs")

# ------------------------------------------------------------------------ ink
SURFACE = "#fcfcfb"
INK = "#0b0b0b"
INK2 = "#52514e"
INK3 = "#8a8880"
GRID = "#e8e7e3"
FILL = "#f2f1ee"        # recessive box fill for schematics

# ---------------------------------------------------------------- categorical
# colour follows the entity, never its rank
TIER_C = {"T0": "#eb6834", "T1": "#1baf7a", "T2": "#4a3aa7", "T3": "#d4a017", "T4": "#2a78d6"}
TIER_M = {"T0": "o", "T1": "s", "T2": "^", "T3": "v", "T4": "D"}
TIER_D = {"T0": (0, (5, 2)), "T1": (0, (1.5, 1.5)),
          "T2": (0, (4, 1.5, 1, 1.5)), "T3": (0, (6, 1, 2, 1)), "T4": "solid"}
TIER_N = {"T0": "T0  no reuse", "T1": "T1  VRAM prefix cache",
          "T2": "T2  CPU DRAM offload", "T3": "T3  RDMA",
          "T4": "T4  shared CXL (ours)"}
TIERS = ["T0", "T1", "T2", "T3", "T4"]

# ordinal: an ordered dimension gets one hue, light to dark
ORD = ["#86b6ef", "#5598e7", "#2a78d6", "#184f95"]

# schematic roles, drawn from the same validated slots
CXL = TIER_C["T4"]      # anything that is the shared CXL region / data path
CTRL = TIER_C["T0"]     # fabric-manager control path
K8S = TIER_C["T2"]      # Kubernetes control plane

# ------------------------------------- measured fabric characterisation (MLC)
CXL_READ_GBPS = 27.1          # node-1 all-reads, numactl -m 1; node-2 reads 28.5
CXL_LAT_NS = (460.8, 506.9)
DRAM_READ_GBPS = 134.1
DRAM_LAT_NS = 111.4
ROCE_GBPS = 12.25             # 100 GbE RoCEv2, measured
ROCE_LAT_US = 1.13

RC = {
    "figure.facecolor": SURFACE, "axes.facecolor": SURFACE,
    "savefig.facecolor": SURFACE, "savefig.bbox": "tight", "savefig.pad_inches": 0.02,
    "font.family": "DejaVu Sans", "font.size": 8.5,
    "axes.edgecolor": GRID, "axes.linewidth": 0.8, "axes.labelcolor": INK,
    "axes.labelsize": 8.5, "axes.titlesize": 9, "axes.titleweight": "semibold",
    "axes.titlecolor": INK, "axes.titlelocation": "left", "axes.titlepad": 6,
    "axes.grid": True, "grid.color": GRID, "grid.linewidth": 0.7,
    "grid.linestyle": "-", "grid.alpha": 1.0,
    "xtick.color": INK2, "ytick.color": INK2, "xtick.labelsize": 8,
    "ytick.labelsize": 8, "xtick.direction": "out", "ytick.direction": "out",
    "xtick.major.size": 0, "ytick.major.size": 0,
    "xtick.minor.size": 0, "ytick.minor.size": 0,
    "legend.frameon": False, "legend.fontsize": 8, "legend.labelcolor": INK2,
    "legend.handlelength": 2.4, "legend.handletextpad": 0.6,
    "legend.columnspacing": 1.4, "lines.linewidth": 1.6, "lines.markersize": 5,
    "lines.markeredgewidth": 1.4, "pdf.fonttype": 42, "ps.fonttype": 42,
}


def apply():
    plt.rcParams.update(RC)
    os.makedirs(FIGS, exist_ok=True)


def tidy(ax, xgrid=False):
    for s in ("top", "right", "left", "bottom"):
        ax.spines[s].set_visible(False)
    ax.set_axisbelow(True)
    ax.grid(axis="y", color=GRID, linewidth=0.7)
    ax.grid(axis="x", visible=xgrid, color=GRID, linewidth=0.7)


def save(fig, name):
    for ext in ("pdf", "png"):
        fig.savefig(os.path.join(FIGS, "%s.%s" % (name, ext)),
                    dpi=300 if ext == "png" else None)
    plt.close(fig)
    print("  figs/%s.pdf + .png" % name)


def ms(v):
    return "%.0f ms" % v if v < 1000 else "%.1f s" % (v / 1000.0)
