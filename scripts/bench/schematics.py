#!/usr/bin/env python3
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
"""Design schematics F2-F4 for the paper (not data-derived).

F2  DRA architecture -- what publishes, what schedules, what composes, and how
    one physical region reaches two pods on two nodes.
F3  Allocate -> compose -> materialize -> inject -> free sequence.
F4  Connector region layout (v3) + the lookup protocol + the data path.

Facts come from the code, not from paraphrase:
  * DRA driver / cfm-service / cxl-host: PAPER_SUMMARY_DRA.md sections 2-5,
    which are themselves code-grounded with file:line citations. Three labels
    were checked directly against the test cluster because the summary
    is ambiguous or wrong on them:
      - "picks a blade, not bytes" -- the demo ResourceClaim's DeviceRequest
        carries only a deviceClassName and a CEL selector, no capacity, and the
        only reader of a size is AnnotationCapacityMiB in the controller
        (controller.go:537). The scheduler therefore picks the device, never a
        byte count, contradicting the summary's section 3 "allocates a
        contiguous chunk ... based on the requested capacity".
      - "informer, 60 s resync" -- claimResyncPeriod = 60*time.Second
        (controller.go:68).
      - materialization is DCD-first -- IsDcdSupported(req.CxlBdf) is tried
        before the sysfs split (dax_lifecycle.go:59-80).
  * Region layout: csrc/storage/backends/fs_cxl/cxl_layout.hpp -- this is
    **version 3** ("LLMDXL\\0\\3"), which adds the per-slot key array that
    PAPER_SUMMARY_KVCONNECTOR.md (written against v2) predates.
  * Lookup and memory-ordering protocol: cxl_slot_bitmap.cpp
    (try_acquire / check / release).

Both boxes and labels are sized from measured text extents rather than
hand-guessed constants: the canvas is 100x100 data units over a non-square
figure, so a unit of y is worth fewer points than a unit of x, and eyeballed
geometry silently overflows. Labels are additionally clamped into the canvas,
which is what keeps the long API-call captions from running off the edge.
Shares design tokens with plots.py via vizstyle.py.
"""

import matplotlib.pyplot as plt
from matplotlib.patches import FancyArrowPatch, Rectangle

from vizstyle import (CTRL, CXL, FILL, GRID, INK, INK2, INK3, K8S, SURFACE,
                      apply, save)

apply()

MONO = "DejaVu Sans Mono"
PAD_PT = 4.5          # inner padding of a measured box
LINE = 1.42           # line height as a multiple of font size
MARGIN = 1.2          # keep every label this far inside the canvas


# --------------------------------------------------------------- canvas & text
def canvas(w_in, h_in):
    """A single full-bleed axes in 0..100 x 0..100 units, renderer ready."""
    fig = plt.figure(figsize=(w_in, h_in))
    ax = fig.add_axes([0, 0, 1, 1])
    ax.set_xlim(0, 100)
    ax.set_ylim(0, 100)
    ax.axis("off")
    ax.grid(False)
    fig.canvas.draw()      # a renderer must exist before we can measure text
    ax._fig = fig          # so helpers can measure without threading fig around
    return fig, ax


def tsize(ax, s, fs, weight="normal", family=None):
    """Width/height of `s` in data units, measured, not estimated."""
    fig = ax._fig
    t = ax.text(0, 0, s, fontsize=fs, fontweight=weight, family=family)
    bb = t.get_window_extent(renderer=fig.canvas.get_renderer())
    t.remove()
    inv = ax.transData.inverted()
    (x0, y0), (x1, y1) = inv.transform([(bb.x0, bb.y0), (bb.x1, bb.y1)])
    return x1 - x0, y1 - y0


def pt2y(ax, pt):
    return pt * 100.0 / (ax._fig.get_figheight() * 72.0)


def pt2x(ax, pt):
    return pt * 100.0 / (ax._fig.get_figwidth() * 72.0)


class Box:
    def __init__(self, x, y, w, h):
        self.x, self.y, self.w, self.h = x, y, w, h

    @property
    def cx(self):
        return self.x + self.w / 2.0

    @property
    def cy(self):
        return self.y + self.h / 2.0

    def top(self, fx=0.5):
        return (self.x + fx * self.w, self.y + self.h)

    def bot(self, fx=0.5):
        return (self.x + fx * self.w, self.y)

    def left(self, fy=0.5):
        return (self.x, self.y + fy * self.h)

    def right(self, fy=0.5):
        return (self.x + self.w, self.y + fy * self.h)


def tbox(ax, cx, cy, title, subs=(), color=INK2, fc=FILL, lw=1.0, fs=8.5,
         subfs=7.5, mono_sub=False, w=None, tw="semibold", z=3, notefs=None,
         minh=None):
    """A box sized to its own text. cx/cy is the centre; returns a Box.

    A sub-line given as (text, "note") is rendered italic -- used for the
    parenthetical qualifiers on the F3 lifeline heads."""
    lines = [(title, fs, tw, None, "normal")]
    for s in subs:
        if isinstance(s, tuple):
            lines.append((s[0], notefs or subfs, "normal", None, "italic"))
        else:
            lines.append((s, subfs, "normal", MONO if mono_sub else None,
                          "normal"))
    padx, pady = pt2x(ax, PAD_PT * 1.6), pt2y(ax, PAD_PT)
    wmax = max(tsize(ax, s, f, g, fam)[0] for s, f, g, fam, _ in lines)
    hsum = sum(pt2y(ax, f * LINE) for s, f, g, fam, _ in lines)
    if minh:
        hsum = max(hsum, minh)
    bw = (wmax + 2 * padx) if w is None else w
    bh = hsum + 2 * pady
    x, y = cx - bw / 2.0, cy - bh / 2.0
    ax.add_patch(Rectangle((x, y), bw, bh, facecolor=fc, edgecolor=color,
                           linewidth=lw, zorder=z))
    yy = y + bh - pady
    for s, f, g, fam, sty in lines:
        lh = pt2y(ax, f * LINE)
        ax.text(cx, yy - lh / 2.0, s, fontsize=f, fontweight=g, family=fam,
                style=sty, color=INK if g != "normal" else INK2,
                ha="center", va="center", zorder=z + 1)
        yy -= lh
    return Box(x, y, bw, bh)


def band(ax, x, y, w, h, title, color=INK3):
    ax.add_patch(Rectangle((x, y), w, h, facecolor="none", edgecolor=color,
                           linewidth=0.8, linestyle=(0, (4, 3)), zorder=1))
    ax.text(x + 1.0, y + h - 0.5, title, fontsize=8.0, color=color,
            va="top", ha="left", style="italic", zorder=2)


def arrow(ax, p0, p1, color=INK2, lw=1.0, style="-|>", rad=0.0, dash=None, z=6):
    ax.add_patch(FancyArrowPatch(p0, p1, arrowstyle=style, color=color,
                                 linewidth=lw, mutation_scale=8, shrinkA=1.5,
                                 shrinkB=1.5,
                                 connectionstyle="arc3,rad=%.3f" % rad,
                                 zorder=z, linestyle=dash or "solid"))


def alabel(ax, x, y, text, color=INK2, fs=7.5, ha="center", va="center",
           mono=False, z=8, clamp=True):
    """A label on an opaque plate, nudged so it cannot leave the canvas."""
    if clamp:
        w = max(tsize(ax, ln, fs, family=MONO if mono else None)[0]
                for ln in text.split("\n"))
        lo, hi = MARGIN, 100.0 - MARGIN
        if ha == "center":
            x = min(max(x, lo + w / 2.0), hi - w / 2.0)
        elif ha == "left":
            if x + w > hi:
                x, ha = hi, "right"
        elif ha == "right":
            if x - w < lo:
                x, ha = lo, "left"
    t = ax.text(x, y, text, fontsize=fs, color=color, ha=ha, va=va,
                linespacing=1.4, zorder=z, family=MONO if mono else None)
    t.set_bbox(dict(facecolor=SURFACE, edgecolor="none", pad=0.6))
    return t


# ============================================================ F2  architecture
def fig_architecture():
    fig, ax = canvas(7.0, 6.6)

    ax.text(0.5, 99.4, "Composable CXL memory as a schedulable Kubernetes device",
            fontsize=9.5, fontweight="semibold", color=INK, ha="left", va="top")

    # ---- band 1: Kubernetes control plane ---------------------------------
    band(ax, 1, 82.0, 98, 14.5, "Kubernetes control plane")
    slice_ = tbox(ax, 20.0, 87.5, "ResourceSlice   one per blade",
                  ["NodeSelector: [node-1, node-2]",
                   "capacity: cxl_seagate_shared_mem_mib"],
                  color=K8S, mono_sub=True)
    sched = tbox(ax, 52.0, 87.5, "kube-scheduler",
                 ["matches the claim's DeviceClass",
                  "CEL against the slice:",
                  "picks a blade, not bytes"])
    claim = tbox(ax, 82.5, 87.5, "ResourceClaim",
                 ["annotations: capacity-mib,",
                  "  share-count, qos",
                  "status.devices: allocationId,",
                  "  cdiDevices, mappedHosts"],
                 color=K8S, mono_sub=True)

    arrow(ax, slice_.right(), sched.left(), color=K8S, dash=(0, (3, 2)))
    alabel(ax, (slice_.x + slice_.w + sched.x) / 2.0, 94.4, "CEL\nmatch",
           color=K8S, fs=7.2)
    arrow(ax, sched.right(), claim.left(), color=K8S)
    alabel(ax, (sched.x + sched.w + claim.x) / 2.0, 94.4, "writes the\nallocation",
           color=K8S, fs=7.2)

    # ---- band 2: the two worker nodes -------------------------------------
    node_dx = 49.5
    daxes = []
    for n in (0, 1):
        x0 = 1 + n * node_dx
        band(ax, x0, 42.0, 48, 34.0, "worker node %d" % (n + 1))
        cc = tbox(ax, x0 + 12.5, 64.0, "claim controller",
                  [], color=CTRL, fc=SURFACE, minh=pt2y(ax, 7.6 * LINE + 6.4 * LINE))
        kp = tbox(ax, x0 + 35.5, 64.0, "kubelet plugin",
                  ["NodePrepareResources"], color=CTRL, fc=SURFACE)
        fx0, fx1 = cc.x - 1.6, kp.x + kp.w + 1.6
        fy0, fy1 = cc.y - 1.3, cc.y + cc.h + 3.2
        ax.add_patch(Rectangle((fx0, fy0), fx1 - fx0, fy1 - fy0,
                               facecolor="none", edgecolor=INK3, linewidth=0.9,
                               zorder=2))
        ax.text(fx1 - 1.5, fy1 - 1.4, "dra-plugin   DaemonSet pod",
                fontsize=7.0, color=INK2, ha="right", va="center", zorder=3)

        pod = tbox(ax, x0 + 18.0, 52.0, "vLLM replica",
                   [], color=CXL, fc=SURFACE, w=16.0)
        dax = tbox(ax, x0 + 41.0, 52.0, "/dev/dax0.1",
                   ["CDI-injected", "char device"], color=CXL, fc="#eaf2fd")
        host = tbox(ax, x0 + 30.0, 45.0, "cxl-host agent", [],
                    color=INK3, fc=SURFACE, fs=7.0, tw="normal")
        arrow(ax, pod.right(), dax.left(), color=CXL, lw=1.3)
        daxes.append(dax)
        if n == 0:
            host0, cc0, kp0 = host, cc, kp

    # ---- band 3: the composable memory fabric -----------------------------
    band(ax, 1, 3.0, 98, 22.0, "composable memory appliance")
    cfm = tbox(ax, 15.0, 14.5, "cfm-service",
               [], color=CTRL, fc=SURFACE, w=16.0)
    bl_x, bl_w = 32.0, 65.0
    ax.add_patch(Rectangle((bl_x, 6.0), bl_w, 13.0, facecolor="none",
                           edgecolor=INK3, linewidth=0.9, zorder=2))
    ax.text(bl_x + bl_w / 2.0, 18.0, "memory blade resource blocks",
            fontsize=7.0, color=INK2, ha="center", va="center", zorder=3)
    nb, bw_ = 11, 4.6
    gap = (bl_w - 3.0 - nb * bw_) / (nb - 1)
    for i in range(nb):
        used = 3 <= i <= 6
        ax.add_patch(Rectangle((bl_x + 1.5 + i * (bw_ + gap), 7.8), bw_, 6.6,
                               facecolor="#cde2fb" if used else FILL,
                               edgecolor=CXL if used else INK3,
                               linewidth=1.1 if used else 0.7, zorder=4))
    rx0 = bl_x + 1.5 + 3 * (bw_ + gap) - 0.8
    rx1 = bl_x + 1.5 + 6 * (bw_ + gap) + bw_ + 0.8
    ax.add_patch(Rectangle((rx0, 7.0), rx1 - rx0, 8.2, facecolor="none",
                           edgecolor=CXL, linewidth=1.5, zorder=5))
    alabel(ax, (rx0 + rx1) / 2.0, 4.6,
           "one composed region  ->  one allocationId  ->  the same CDI name on every mapped host",
           color=CXL, fs=7.2)
    alabel(ax, bl_x + bl_w - 5.0, 16.0, "unused", color=INK3, fs=7.0)

    # ---- wiring ------------------------------------------------------------
    arrow(ax, cc0.top(0.95), claim.bot(0.25), color=CTRL, rad=-0.10)
    alabel(ax, 30.0, 79.0,
           "1  informer event, CAS the owner annotation, then patch status.devices",
           color=CTRL, fs=7.2)

    arrow(ax, cc0.bot(0.15), cfm.top(0.35), color=CTRL)
    alabel(ax, 3.0, 37.5,
           "2  POST /cfm/v1/.../memory\n"
           "    {memorySizeMiB, QoS, shareCount=2,\n"
           "     candidateHosts, claimUid}",
           color=CTRL, fs=7.2, ha="left")

    arrow(ax, cfm.right(0.35), (bl_x, 11.0), color=CTRL)
    alabel(ax, (cfm.x + cfm.w + bl_x) / 2.0, 12.4, "3  compose", color=CTRL,
           fs=7.2)

    arrow(ax, cfm.top(0.70), host0.bot(0.25), color=CTRL, rad=0.12)
    arrow(ax, cfm.right(0.86), (host0.x + node_dx + 12.0, 45.0 - host0.h / 2.0),
          color=CTRL, rad=-0.16)
    alabel(ax, 26.0, 29.5,
           "4  MaterializeDAX on every mapped host  ->  split the DAX\n"
           "    region, write /var/run/cdi/<allocationId>.json",
           color=CTRL, fs=7.2, ha="left")

    arrow(ax, kp0.bot(0.55), daxes[0].top(0.75), color=CTRL)
    alabel(ax, 41.0, 56.6, "5  CDI inject", color=CTRL, fs=7.2)

    for dax in daxes:
        arrow(ax, dax.bot(), (dax.cx, 19.2), color=CXL, lw=1.3,
              style="<|-|>", dash=(0, (5, 2)))
    alabel(ax, 62.0, 35.0,
           "6  the same physical bytes on both nodes:\n"
           "    ordinary loads and stores, no page cache,\n"
           "    no transfer protocol on the data path",
           color=CXL, fs=7.2, ha="left")

    save(fig, "f2_dra_architecture")


# ================================================================ F3  sequence
def fig_sequence():
    fig, ax = canvas(7.0, 6.9)

    ax.text(0.5, 99.4, "Allocate, compose, materialize, inject, free",
            fontsize=9.5, fontweight="semibold", color=INK, ha="left", va="top")

    lifelines = [
        (7.5, "Kubernetes", ["API"]),
        (21.0, "kube-", ["scheduler"]),
        (36.0, "dra-plugin", ["controller", ("elected owner",)]),
        (51.0, "kubelet", ["plugin"]),
        (65.5, "cfm-service", []),
        (80.0, "cxl-host", [("every mapped host",)]),
        (93.5, "memory", ["blade"]),
    ]
    X = {i: x for i, (x, _, _) in enumerate(lifelines)}
    TOP, BOT = 82.5, 8.0   # leaves room for the PUBLISH rule under the heads

    for x, name, subs in lifelines:
        b = tbox(ax, x, 91.5, name, subs, color=INK2, fc=FILL, fs=8.5,
                 subfs=7.5, notefs=7.0)
        ax.plot([x, x], [BOT - 2.0, b.y], color=INK3, linewidth=0.7,
                linestyle=(0, (2, 2)), zorder=1)

    # phase, from, to, text, kind
    steps = [
        ("SCHEDULE", 1, 0, "bind claim to blade", "call"),
        ("COMPOSE   (the elected owner only)", 0, 2, "informer event: the claim is allocated", "call"),
        (None, 2, 2, "poll status.reservedFor to learn the consumer nodes (<=30 s)", "self"),
        (None, 2, 0, "CAS the owner annotation, add the free-memory finalizer", "call"),
        (None, 2, 4, "POST .../memory {sizeMiB, QoS, shareCount,\ncandidateHosts, claimUid}", "call"),
        (None, 4, 6, "compose region, materialize DAX on each host", "call"),
        (None, 4, 2, "return region info", "ret"),
        (None, 2, 0, "patch status.devices: allocationId, cdiDevices, mappedHosts", "call"),
        ("ATTACH", 3, 0, "NodePrepareResources: poll for cdiDevices, 1.5 s x <=90 s", "call"),
        (None, 3, 3, "return CDI device", "self"),
        ("FREE", 0, 2, "claim deleted; the object is retained by the finalizer", "call"),
        (None, 2, 4, "DELETE .../memory/{memoryId}", "call"),
        (None, 4, 5, "unmaterialize, unassign", "call"),
        (None, 2, 0, "remove the finalizer", "call"),
    ]

    dy = (TOP - BOT) / (len(steps) - 1)
    ys = [TOP - i * dy for i in range(len(steps))]

    # the async window, behind everything
    ax.add_patch(Rectangle((43.0, ys[7] - 1.3), 56.0,
                           (ys[4] + 2.5) - (ys[7] - 1.3),
                           facecolor="#f7f2ec", edgecolor="none", zorder=0))

    for i, (phase, a, b, text, kind) in enumerate(steps):
        y = ys[i]
        if phase:                       # a hairline rule opens each phase
            ax.plot([1.0, 99.0], [y + dy * 0.52, y + dy * 0.52], color=GRID,
                    linewidth=0.8, zorder=1)
            ax.text(1.0, y + dy * 0.52 + 0.35, phase, fontsize=7.5,
                    color=INK2, ha="left", va="bottom", fontweight="semibold")
        nl = text.count("\n")
        if kind == "self":
            x, w = X[a], 3.0
            ax.plot([x, x + w, x + w, x], [y + 0.9, y + 0.9, y - 0.9, y - 0.9],
                    color=INK2, linewidth=0.9, zorder=6)
            arrow(ax, (x + w, y - 0.9), (x + 0.4, y - 0.9), color=INK2, lw=0.9)
            alabel(ax, x + w + 1.4, y + (0.6 if nl else 0),
                   "%d  %s" % (i + 1, text), ha="left", fs=7.2)
        else:
            x0, x1 = X[a], X[b]
            dash = (0, (3, 2)) if kind == "ret" else None
            col = INK3 if kind == "ret" else INK2
            arrow(ax, (x0, y), (x1, y), color=col, lw=0.9, dash=dash)
            alabel(ax, (x0 + x1) / 2.0, y + (2.0 if nl else 1.2),
                   "%d  %s" % (i + 1, text), fs=7.2, color=col)

    alabel(ax, 44.5, ys[7] - 0.1, "compose runs out of band", color=CTRL,
           fs=7.2, ha="left", va="bottom")

    # the finalizer is held across exactly this span
    ax.plot([X[2] - 0.9, X[2] - 0.9], [ys[5], ys[13]], color=CTRL,
            linewidth=1.8, solid_capstyle="butt", zorder=4)
    ax.text(X[2] - 1.9, (ys[5] + ys[10]) / 2.0, "finalizer held", fontsize=7.2,
            color=CTRL, rotation=90, ha="center", va="center", zorder=8)

    save(fig, "f3_compose_sequence")


# =========================================================== F4  region layout
def fig_region_layout():
    fig, ax = canvas(7.0, 5.3)

    ax.text(0.5, 99.4, "In-region directory and data path of the CXL KV tier",
            fontsize=9.5, fontweight="semibold", color=INK, ha="left", va="top")

    # ---- (a) the byte map --------------------------------------------------
    ax.text(0.5, 93.5,
            "(a)  A self-describing slot arena: the first writer formats it, later processes find the magic and attach",
            fontsize=8.5, fontweight="semibold", color=INK, ha="left", va="top")
    ax.text(0.5, 89.0,
            'CXL_MAGIC = 0x4C4C4D44584C0004 ("LLMDXL\\0\\4", layout v4)',
            fontsize=7.2, color=INK2, ha="left", va="top", family=MONO)
    ax.text(99.5, 68.0, "widths not to scale", fontsize=7.2, color=INK3,
            ha="right", va="bottom", style="italic")

    segs = [
        ("Magic\nHeader", "16 B", 7.5, FILL, INK2),
        ("Layout\nHeader", "48 B", 8.0, FILL, INK2),
        ("config.json", "align 8", 11.0, FILL, INK2),
        ("SlotBitmap", "1 bit / slot", 13.5, "#cde2fb", CXL),
        ("SlotKeys", "8 B / slot", 12.5, "#cde2fb", CXL),
        ("SlotCRCs", "4 B / slot", 9.5, "#cde2fb", CXL),
        ("DataSlot 0", "slot_size", 12.0, "#eaf2fd", CXL),
        ("DataSlot 1", "slot_size", 12.0, "#eaf2fd", CXL),
        ("...", "", 4.5, "#eaf2fd", CXL),
        ("DataSlot\nN-1", "slot_size", 11.0, "#eaf2fd", CXL),
    ]
    x, y, h = 1.0, 71.0, 12.0
    edges = [x]
    for name, sub, w, fc, ec in segs:
        ax.add_patch(Rectangle((x, y), w, h, facecolor=fc, edgecolor=ec,
                               linewidth=1.0, zorder=3))
        ax.text(x + w / 2.0, y + h * 0.64, name, fontsize=7.5, color=INK,
                ha="center", va="center", fontweight="semibold",
                linespacing=1.25, zorder=4)
        if sub:
            ax.text(x + w / 2.0, y + h * 0.19, sub, fontsize=7.0, color=INK2,
                    ha="center", va="center", zorder=4)
        x += w
        edges.append(x)
    end = x

    ax.annotate("", xy=(edges[6], y + h + 2.0), xytext=(end, y + h + 2.0),
                arrowprops=dict(arrowstyle="<->", color=INK2, linewidth=0.8))
    ax.text((edges[6] + end) / 2.0, y + h + 2.9, "num_slots x slot_size",
            fontsize=7.2, color=INK2, ha="center", va="bottom", family=MONO)

    ax.plot([edges[0], edges[0], edges[3], edges[3]],
            [y - 1.6, y - 3.2, y - 3.2, y - 1.6], color=INK2, linewidth=0.9)
    ax.text(edges[0], y - 4.2,
            "CXL_HEADER_SIZE = 64 B, then the config JSON the first writer copied in",
            fontsize=7.2, color=INK2, ha="left", va="top")
    ax.plot([edges[3], edges[3], edges[6], edges[6]],
            [y - 7.8, y - 9.4, y - 9.4, y - 7.8], color=CXL, linewidth=0.9)
    ax.text((edges[3] + edges[6]) / 2.0, y - 10.4,
            "the in-region directory; it ends at metadata_end. A GPU-less\n"
            "scheduler process answers a lookup from the header and these\n"
            "three structures alone -- it never maps a data slot.",
            fontsize=7.2, color=CXL, ha="center", va="top", linespacing=1.4)

    # ---- (b) the lookup protocol ------------------------------------------
    ax.text(0.5, 51.5, "(b)  Lookup: hash to a slot, then verify the key",
            fontsize=8.5, fontweight="semibold", color=INK, ha="left", va="top")
    b1 = tbox(ax, 24.0, 41.0, "block file name   <hash_hex>.bin",
              ["key = the first 16 hex chars, as uint64"], color=INK2,
              fs=8.5, subfs=7.2, mono_sub=True)
    b2 = tbox(ax, 24.0, 29.5, "slot = key % num_slots, then linear probe",
              ["no external metadata service, no index to replicate"],
              color=CXL, fc="#eaf2fd", fs=8.5, subfs=7.2)
    b3 = tbox(ax, 24.0, 15.0, "hit  <=>  bit set  AND  key matches  AND  CRC ok",
              ["acquire: CAS the bit (acq_rel), then store key + CRC (release)",
               "check:   load the bit (acquire), compare key, verify CRC32",
               "release: clear the key and CRC first, then clear the bit"],
              color=CXL, fc="#eaf2fd", fs=8.5, subfs=7.2)
    arrow(ax, b1.bot(), b2.top(), color=INK2)
    arrow(ax, b2.bot(), b3.top(), color=INK2)
    ax.text(24.0, b3.y - 1.4,
            "The key array eliminates false hits from colliding hashes; the\n"
            "CRC32 array catches physical corruption of slot data.",
            fontsize=7.2, color=CTRL, ha="center", va="top", linespacing=1.45)

    # ---- (c) the data path -------------------------------------------------
    ax.text(52.0, 51.5, "(c)  Data path: host-staged, not zero-copy",
            fontsize=8.5, fontweight="semibold", color=INK, ha="left", va="top")
    g = tbox(ax, 76.0, 40.0, "GPU VRAM   KV blocks", [], color=INK2, fs=8.5)
    s = tbox(ax, 76.0, 28.5, "CPU staging buffer",
             ["thread-local, from the ThreadPool"], color=INK2, fs=8.5,
             subfs=7.2)
    c = tbox(ax, 76.0, 16.0, "CXL region   DataSlot i",
             ["region + metadata_end + i*slot_size",
              "       + head_offset*bytes_per_block"],
             color=CXL, fc="#eaf2fd", fs=8.5, subfs=7.2, mono_sub=True)

    arrow(ax, g.bot(0.26), s.top(0.26), color=CTRL, lw=1.2)
    arrow(ax, s.bot(0.26), c.top(0.26), color=CTRL, lw=1.2)
    alabel(ax, g.x + 0.26 * g.w - 1.6, (g.y + s.y + s.h) / 2.0,
           "cudaMemcpy\n+ sync", color=CTRL, fs=7.0, ha="right")
    alabel(ax, s.x + 0.26 * s.w - 1.6, (s.y + c.y + c.h) / 2.0, "memcpy",
           color=CTRL, fs=7.0, ha="right")
    arrow(ax, c.top(0.74), s.bot(0.74), color=CXL, lw=1.2)
    arrow(ax, s.top(0.74), g.bot(0.74), color=CXL, lw=1.2)
    alabel(ax, s.x + 0.74 * s.w + 1.6, (s.y + c.y + c.h) / 2.0, "memcpy",
           color=CXL, fs=7.0, ha="left")
    alabel(ax, g.x + 0.74 * g.w + 1.6, (g.y + s.y + s.h) / 2.0,
           "cudaMemcpy\n+ sync", color=CXL, fs=7.0, ha="left")
    alabel(ax, g.x + 0.26 * g.w, g.y + g.h + 1.4, "write (prefill)",
           color=CTRL, fs=7.2)
    alabel(ax, g.x + 0.74 * g.w, g.y + g.h + 1.4, "read (reuse)",
           color=CXL, fs=7.2)
    ax.text(76.0, c.y - 1.4,
            "DAX: hardware CXL.mem coherence, msync skipped, MADV_RANDOM.\n"
            "File-backed fallback: msync(MS_SYNC) on write, MS_INVALIDATE on read.",
            fontsize=7.2, color=INK2, ha="center", va="top", linespacing=1.45)

    save(fig, "f4_region_layout")


# ========================================================== F3.5  claim listing
def fig_claim():
    """Render the ResourceClaim YAML as a styled code listing.

    Matches the F2/F4 design: same surface, fonts, and K8S accent color for
    the Kubernetes resource keys.  The annotations are highlighted with the
    CTRL color to distinguish them from the standard DRA fields.
    """
    fig, ax = canvas(5.5, 2.8)

    ax.text(0.5, 99.4, "ResourceClaim for a 512 GiB shared region",
            fontsize=9.5, fontweight="semibold", color=INK, ha="left", va="top")

    # The YAML lines with per-line color.
    # Text already contains correct YAML indentation (spaces).
    lines = [
        ("apiVersion: resource.k8s.io/v1", INK2),
        ("kind: ResourceClaim", INK2),
        ("metadata:", INK2),
        ("  name: cxl-kv-cache", INK),
        ("  annotations:", CTRL),
        ('    dra.cfm.seagate.com/capacity-mib: "524288"', CTRL),
        ('    dra.cfm.seagate.com/share-count:  "2"', CTRL),
        ('    dra.cfm.seagate.com/qos:          "4"', CTRL),
        ("spec:", INK2),
        ("  devices:", INK2),
        ("    requests:", INK2),
        ("      - name: cxl-memory", INK),
        ("        exactly:", INK2),
        ("          deviceClassName: cfm-shared-memory", K8S),
    ]

    # Build a styled code box
    fs = 8.0
    lh = pt2y(ax, fs * LINE)

    # Measure the widest line for box width
    max_w = max(tsize(ax, txt, fs, family=MONO)[0] for txt, _ in lines)
    box_w = max_w + 2 * pt2x(ax, PAD_PT * 1.6)
    box_h = len(lines) * lh + 2 * pt2y(ax, PAD_PT)

    # Center the box
    cx, cy = 50.0, 48.0
    bx = cx - box_w / 2.0
    by = cy - box_h / 2.0

    # Draw the box
    ax.add_patch(Rectangle((bx, by), box_w, box_h,
                           facecolor=FILL, edgecolor=K8S, linewidth=1.2, zorder=2))

    # Draw each line — text already carries its own indentation
    txt_x = bx + pt2x(ax, PAD_PT * 1.6)
    yy = by + box_h - pt2y(ax, PAD_PT) - lh / 2.0
    for txt, col in lines:
        ax.text(txt_x, yy, txt,
                fontsize=fs, family=MONO, color=col,
                ha="left", va="center", zorder=3)
        yy -= lh

    # Caption note below the box — constrained to box width
    ax.text(cx, by - 2.0,
            "Size, share count and QoS are annotations — the scheduler picks a blade, not bytes.",
            fontsize=7.8, color=INK2, ha="center", va="top", style="italic",
            wrap=True)

    save(fig, "f3_claim")


if __name__ == "__main__":
    print("writing schematics")
    fig_architecture()
    fig_claim()
    fig_sequence()
    fig_region_layout()
