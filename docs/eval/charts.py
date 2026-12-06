#!/usr/bin/env python3
"""charts.py — export comparison charts for the autoscaling benchmark.

Reads docs/eval/data/{fixed,hpa,llm}/ (samples.csv, persecond.jsonl,
summary.json) and writes PNG figures to docs/eval/charts/.

Usage (from repo root, inside the uv venv):
    .venv/bin/python docs/eval/charts.py
"""

from __future__ import annotations

import argparse
import csv
import json
import os

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt

HERE = os.path.dirname(os.path.abspath(__file__))          # docs/eval
MODES = ("fixed", "hpa", "llm")
LABELS = {"fixed": "fixed (no autoscaler)", "hpa": "K8s HPA", "llm": "LLMAutoscaler (GLM-5.3)"}
COLORS = {"fixed": "#64748B", "hpa": "#D97706", "llm": "#0891B2",
          "llm-hold": "#94A3B8", "llm-weighted": "#7C3AED"}
REQ_MILLI = 500

# load-profile parameters — set by parse_args() from the trace.json of the
# data root (with fallbacks for hand-made data)
PEAK = (480, 600)
DECAY_END = 720
TOTAL = 960
SCHEDULE = None  # exact trace.json schedule, when available


def read_mode(mode):
    d = os.path.join(DATA, mode)
    with open(os.path.join(d, "samples.csv")) as f:
        rows = list(csv.DictReader(f))
    t0 = int(rows[0]["time"])
    with open(os.path.join(d, "persecond.jsonl")) as f:
        persec = [json.loads(line) for line in f if line.strip()]
    # Align the sampler clock to the load clock (seconds since the load
    # generator started): the sampler starts during the reset sleep, so
    # shift samples back by the measured offset. Data whose generator
    # recorded no start epoch stays on the sampler clock.
    ts0 = persec[0].get("ts") if persec else None
    offset = int(ts0 - t0) if ts0 else 0
    for r in rows:
        r["t"] = (int(r["time"]) - t0) - offset
        r["spec"] = int(r["spec_replicas"])
        r["ready"] = int(r["ready_replicas"])
        r["cpu"] = float(r["cpu_milli"])
        # llm-mode samples predate the cpu% column — derive from cpu/replicas
        r["pct"] = (float(r["cpu_pct_of_requests"]) if r["cpu_pct_of_requests"]
                    else r["cpu"] / max(1, r["spec"]) / REQ_MILLI * 100)
    with open(os.path.join(d, "summary.json")) as f:
        summary = json.load(f)
    return {"rows": rows, "persec": persec, "summary": summary, "offset": offset}


def style_axes(ax):
    ax.spines["top"].set_visible(False)
    ax.spines["right"].set_visible(False)
    ax.grid(axis="y", color="#E2E8F0", linewidth=0.6)
    ax.set_xlim(0, TOTAL)


def schedule_at(t):
    """Delivered schedule (piecewise-linear through the trace points)."""
    if SCHEDULE is None:
        # round-1 fallback: constant 10, hold at PEAK, decay to 10
        if t < PEAK[0]:
            return 10
        if t < PEAK[1]:
            return 40
        if t < DECAY_END:
            return 40 - 30 * (t - PEAK[1]) / (DECAY_END - PEAK[1])
        return 10
    pts = SCHEDULE
    if t <= pts[0][0]:
        return pts[0][1]
    for (t0, r0), (t1, r1) in zip(pts, pts[1:]):
        if t0 <= t <= t1:
            if t1 == t0:
                return r1
            f = (t - t0) / (t1 - t0)
            return r0 + f * (r1 - r0)
    return pts[-1][1]


def mark_phases(ax, label_phases=False):
    ax.axvspan(PEAK[0], PEAK[1], color="#3730A3", alpha=0.05)
    for x in (PEAK[0], DECAY_END):
        ax.axvline(x, color="#CBD5E1", linewidth=1, linestyle="--")
    if label_phases:
        ax.text((PEAK[0]) / 2, ax.get_ylim()[1] * 0.97, "baseline",
                ha="center", va="top", fontsize=8, color="#64748B")
        peak_rps = schedule_at(sum(PEAK) / 2) if SCHEDULE else None
        ax.text(sum(PEAK) / 2, ax.get_ylim()[1] * 0.97,
                f"peak ~{peak_rps:.0f} rps" if peak_rps else "peak",
                ha="center", va="top", fontsize=8, color="#3730A3")
        ax.text((PEAK[1] + DECAY_END) / 2, ax.get_ylim()[1] * 0.97, "decay",
                ha="center", va="top", fontsize=8, color="#64748B")
        ax.text((DECAY_END + TOTAL) / 2, ax.get_ylim()[1] * 0.97, "baseline",
                ha="center", va="top", fontsize=8, color="#64748B")


def chart_replicas(data):
    fig, ax = plt.subplots(figsize=(10, 4.2))
    for mode in MODES:
        rows = data[mode]["rows"]
        ax.step([r["t"] for r in rows], [r["spec"] for r in rows],
                where="post", label=LABELS[mode], color=COLORS.get(mode, "#94A3B8"), linewidth=2)
        ready = [r for r in rows if r["ready"] != r["spec"]]
        if ready and mode == "hpa":
            ax.step([r["t"] for r in rows], [r["ready"] for r in rows],
                    where="post", color=COLORS.get(mode, "#94A3B8"), linewidth=1,
                    linestyle=":", alpha=0.8)
    mark_phases(ax)
    style_axes(ax)
    ax.set_xlim(0, TOTAL + 30)   # include trailing samples
    ax.set_xlabel("time since load start (s)")
    ax.set_ylabel("replicas (spec.replicas)")
    ax.set_yticks(range(0, 9))
    title = "Replica count over time — one bounded step per cycle vs HPA ratio rule"
    if "hpa" not in MODES:
        title = "Replica count over time — vote-policy ablation (identical trace, LLM modes only)"
    ax.set_title(title)
    ax.legend(frameon=False, loc="lower right")
    fig.text(0.99, 0.01,
             "dotted: HPA ready replicas (where they diverge from spec, pods are not yet Ready)",
             ha="right", fontsize=7, color="#64748B")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "replicas.png"), dpi=150)
    plt.close(fig)


def chart_cpu(data):
    fig, ax = plt.subplots(figsize=(10, 4.2))
    for mode in MODES:
        rows = data[mode]["rows"]
        ax.plot([r["t"] for r in rows], [r["pct"] for r in rows],
                label=LABELS[mode], color=COLORS.get(mode, "#94A3B8"), linewidth=1.8)
    ax.axhline(100, color="#94A3B8", linewidth=1, linestyle=":")
    ax.text(TOTAL - 4, 103, "100% of requests", ha="right", fontsize=8, color="#64748B")
    mark_phases(ax)
    style_axes(ax)
    ax.set_xlabel("time since load start (s)")
    ax.set_ylabel("CPU utilization (% of requests)")
    ax.set_title("Aggregate CPU utilization of the workload — % of declared requests")
    ax.legend(frameon=False, loc="upper left")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "cpu.png"), dpi=150)
    plt.close(fig)


def chart_throughput_latency(data):
    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(10, 5.6), sharex=True)
    ref = (data.get("llm") or next(iter(data.values())))["persec"]
    ax1.fill_between([r["t"] for r in ref], [r["rps"] for r in ref],
                     color="#0891B2", alpha=0.25, linewidth=0)
    ax1.plot([r["t"] for r in ref], [r["rps"] for r in ref],
             color="#0891B2", linewidth=1.2, label="served rps (LLM mode; identical in all modes)")
    ax1.plot([r["t"] for r in ref], [schedule_at(r["t"]) for r in ref],
             color="#3730A3", linewidth=1.2, linestyle="--", label="delivered schedule")
    ax1.set_ylabel("throughput (req/s)")
    ax1.legend(frameon=False, loc="upper right", fontsize=8)
    style_axes(ax1)

    for mode in MODES:
        persec = data[mode]["persec"]
        raw = [r["p95"] * 1000 for r in persec]
        smoothed = [sum(raw[max(0, i - 29):i + 1]) / len(raw[max(0, i - 29):i + 1])
                    for i in range(len(raw))]
        ax2.plot([r["t"] for r in persec], raw,
                 color=COLORS.get(mode, "#94A3B8"), linewidth=0.5, alpha=0.18)
        ax2.plot([r["t"] for r in persec], smoothed,
                 label=LABELS[mode], color=COLORS.get(mode, "#94A3B8"), linewidth=1.8)
    ax2.set_ylabel("P95 latency (ms, 30 s rolling mean)")
    ax2.set_xlabel("time since load start (s)")
    ax2.legend(frameon=False, loc="upper right", fontsize=8)
    style_axes(ax2)
    mark_phases(ax1)
    ax2.set_title("Served throughput and P95 latency")
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "throughput_latency.png"), dpi=150)
    plt.close(fig)


def chart_cost(data):
    modes = MODES
    prov = []
    peak_rep = []
    p95 = []
    for mode in modes:
        rows = data[mode]["rows"]
        prov.append(sum(r["spec"] for r in rows) * 0.5 * 10)  # replicas × 0.5 core × 10 s
        peak_rows = [r for r in rows if PEAK[0] <= r["t"] < PEAK[1]]
        peak_rep.append(sum(r["spec"] for r in peak_rows) / max(1, len(peak_rows)))
        p95.append(data[mode]["summary"]["peak_p95"] * 1000)

    fig, axes = plt.subplots(1, 3, figsize=(11, 3.8))
    panels = [
        (prov, "provisioned CPU (core·s)", "%.0f"),
        (peak_rep, "avg replicas at peak", "%.1f"),
        (p95, "peak P95 latency (ms)", "%.1f"),
    ]
    ticklabels = {"fixed": "fixed", "hpa": "HPA", "llm": "LLM",
                  "llm-hold": "LLM (hold)", "llm-weighted": "LLM (wght)"}
    for ax, (vals, title, fmt) in zip(axes, panels):
        bars = ax.bar(range(len(modes)), vals,
                      color=[COLORS.get(m, "#94A3B8") for m in modes], width=0.62)
        ax.set_xticks(range(len(modes)))
        ax.set_xticklabels([ticklabels.get(m, m) for m in modes], fontsize=9)
        ax.set_title(title, fontsize=10)
        ax.spines["top"].set_visible(False)
        ax.spines["right"].set_visible(False)
        ax.grid(axis="y", color="#E2E8F0", linewidth=0.6)
        for bar, v in zip(bars, vals):
            ax.text(bar.get_x() + bar.get_width() / 2, bar.get_height(),
                    fmt % v, ha="center", va="bottom", fontsize=9, color="#0F172A")
    fig.suptitle("Cost / footprint / quality — lower provisioning is better at equal latency", fontsize=11)
    fig.tight_layout()
    fig.savefig(os.path.join(OUT, "cost.png"), dpi=150)
    plt.close(fig)


def main():
    global DATA, OUT, PEAK, DECAY_END, TOTAL, SCHEDULE
    ap = argparse.ArgumentParser()
    ap.add_argument("--data-subdir", default="data", help="docs/eval/<data-subdir>/<mode>/")
    ap.add_argument("--out", default="charts", help="output subdir under docs/eval/")
    ap.add_argument("--peak-start", type=float, default=480)
    ap.add_argument("--peak-end", type=float, default=600)
    ap.add_argument("--decay-end", type=float, default=720)
    ap.add_argument("--total", type=float, default=960)
    ap.add_argument("--modes", default="fixed,hpa,llm",
                    help="comma-separated mode dirs under the data root")
    args = ap.parse_args()
    global MODES, LABELS

    modes = tuple(args.modes.split(","))
    MODES = modes
    LABELS = {
        "fixed": "fixed (no autoscaler)",
        "hpa": "K8s HPA",
        "llm": "LLMAutoscaler (GLM-5.3, tie-break)",
        "llm-hold": "LLMAutoscaler (GLM-5.3, hold fallback)",
        "llm-weighted": "LLMAutoscaler (GLM-5.3, weighted)",
    }
    for m in modes:
        if m not in LABELS:
            LABELS[m] = m
    if "llm" in modes and "llm-hold" in modes:
        LABELS["llm-hold"] = "LLMAutoscaler (hold fallback)"
        LABELS["llm"] = "LLMAutoscaler (tie-break)"

    DATA = os.path.join(HERE, args.data_subdir)
    OUT = os.path.join(HERE, args.out)
    PEAK = (args.peak_start, args.peak_end)
    DECAY_END = args.decay_end
    TOTAL = args.total

    trace_path = None
    for m in modes:  # run-mode.sh writes trace.json per mode dir
        p = os.path.join(DATA, m, "trace.json")
        if os.path.exists(p):
            trace_path = p
            break
    if trace_path is None and os.path.exists(os.path.join(DATA, "trace.json")):
        trace_path = os.path.join(DATA, "trace.json")
    if trace_path:
        with open(trace_path) as f:
            SCHEDULE = json.load(f)["schedule"]
        print(f"loaded {trace_path}: {len(SCHEDULE)} points")

    os.makedirs(OUT, exist_ok=True)
    data = {m: read_mode(m) for m in MODES}
    for m, d in data.items():
        print(f"{m}: {len(d['rows'])} samples, {len(d['persec'])} per-second rows, "
              f"clock offset {d['offset']} s")
    chart_replicas(data)
    chart_cpu(data)
    chart_throughput_latency(data)
    chart_cost(data)
    for f in sorted(os.listdir(OUT)):
        print("wrote", os.path.join(OUT, f))


if __name__ == "__main__":
    main()
