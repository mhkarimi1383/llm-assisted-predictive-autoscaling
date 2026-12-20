#!/usr/bin/env python3
"""traceprep.py — convert a public workload trace into a loadgen schedule.

Takes a raw open trace (Azure Functions invocations CSV, Bitbrains VM
utilization CSV) and emits a 960-second piecewise-linear RPS schedule for
examples/loadtest/loadgen, peak-normalized to the testbed regime
(default peak ≈ 62 rps ≈ 2.8 cores of demand with the burn app mix —
real saturation pressure for a 2-replica deployment, headroom to 8).

The raw traces are NOT committed; only the derived schedule JSONs are
(docs/eval/data-traces/<name>/trace.json), so the repo stays small and
the preparation stays reproducible via this script.

Usage:
    traceprep.py azure <invocations_dNN.csv> <out-dir> [--target-peak 62]
    traceprep.py bitbrains <vm.csv> <out-dir> [--target-peak 62]

Outputs <out-dir>/trace.json: {"schedule": [[t, rps], ...], "duration":
960, "meta": {source, window, compression, scale, peak_seconds}}.
"""

import argparse
import csv
import json
import sys

DURATION = 960


def busiest_window(series, window, resolution):
    """Start index of the densest contiguous `window` region of a series."""
    if len(series) <= window:
        return 0
    best, best_sum = 0, sum(series[:window])
    cur = best_sum
    for i in range(1, len(series) - window + 1):
        cur += series[i + window - 1] - series[i - 1]
        if cur > best_sum:
            best, best_sum = i, cur
    return best * resolution


def resample(series, src_resolution, out_points=DURATION):
    """Linear resample of a series (src_resolution seconds per point) to
    out_points over the series' full span."""
    n = len(series)
    if n == 1:
        return [series[0]] * out_points
    span = (n - 1) * src_resolution
    out = []
    for i in range(out_points):
        t = span * i / (out_points - 1)
        j = min(int(t / src_resolution), n - 2)
        f = (t - j * src_resolution) / src_resolution
        out.append(series[j] * (1 - f) + series[j + 1] * f)
    return out


def scale(series, target_peak):
    peak = max(series) or 1.0
    return [v * target_peak / peak for v in series], peak


def prep_azure(path, target_peak):
    """Aggregate per-minute invocation counts over a deterministic sample
    of functions on one day, take the busiest 4 h, compress 15x."""
    sample_every = 8          # every 8th row ≈ 2k functions per day file
    rows = 0
    totals = None
    with open(path, newline="") as f:
        for i, row in enumerate(csv.reader(f)):
            if i == 0:
                continue  # header
            if i % sample_every:
                continue
            counts = [float(x) for x in row[4:]]  # cols "1".."1440" after ids+trigger
            if totals is None:
                totals = counts
            else:
                for j, v in enumerate(counts):
                    totals[j] += v
            rows += 1
    if not totals:
        sys.exit("azure: no data rows parsed")
    resolution = 60            # per-minute
    window = 240               # busiest 4 h (240 minutes)
    start_s = busiest_window(totals, window, resolution)
    lo, hi = start_s // resolution, start_s // resolution + window
    chosen = totals[lo:hi]
    compressed = resample(chosen, resolution)
    sched, peak = scale(compressed, target_peak)
    meta = {
        "source": "Azure Functions trace 2019 (Microsoft Azure public dataset), "
                  "aggregate per-minute invocation counts over a 1-in-8 function "
                  "sample, busiest 4 h window, 15x time compression",
        "sampled_functions": rows,
        "window_minutes": window,
        "raw_peak_units": peak,
    }
    return sched, meta


def prep_bitbrains(path, target_peak):
    """One busy VM's CPU utilization series (5-min samples), busiest 4 h,
    compress 15x; utilization % maps linearly onto offered rps."""
    vals = []
    col = "CPU usage [%]"
    with open(path, newline="") as f:
        # Bitbrains CSVs are semicolon-separated with unit-suffixed,
        # tab-padded column names; normalize the header manually.
        header = [h.strip() for h in f.readline().split(";")]
        idx = header.index(col)
        for line in f:
            parts = line.split(";")
            try:
                v = float(parts[idx])
            except (IndexError, ValueError):
                v = None
            vals.append(v)
    # forward-fill measurement gaps (Bitbrains has occasional misses)
    last = 0.0
    filled = []
    for v in vals:
        if v is not None:
            last = v
        filled.append(last)
    vals = filled
    resolution = 300           # 5-minute samples
    window = 48                # 4 h centered on the VM's utilization peak
    at = max(range(len(vals)), key=lambda i: vals[i])
    lo = max(0, min(at - window // 2, len(vals) - window))
    chosen = vals[lo:lo + window]
    compressed = resample(chosen, resolution)
    sched, peak = scale(compressed, target_peak)
    meta = {
        "source": "GWA-T-12 Bitbrains fastStorage trace (TU Delft Grid "
                  "Workloads Archive), one VM's CPU utilization series, "
                  "busiest 4 h window, 15x time compression",
        "raw_peak_util_pct": peak,
    }
    return sched, meta


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("kind", choices=("azure", "bitbrains"))
    ap.add_argument("raw")
    ap.add_argument("out_dir")
    ap.add_argument("--target-peak", type=float, default=62,
                    help="schedule peak in rps (≈2.8 cores of burn-app demand)")
    args = ap.parse_args()

    prep = {"azure": prep_azure, "bitbrains": prep_bitbrains}[args.kind]
    sched, meta = prep(args.raw, args.target_peak)

    pairs = [[i, round(v, 2)] for i, v in enumerate(sched)]
    peak_seconds = max(range(len(sched)), key=lambda i: sched[i])
    doc = {
        "schedule": pairs,
        "duration": DURATION,
        "meta": {
            **meta,
            "target_peak_rps": args.target_peak,
            "mean_rps": round(sum(sched) / len(sched), 2),
            "min_rps": round(min(sched), 2),
            "peak_second": peak_seconds,
        },
    }
    import os
    os.makedirs(args.out_dir, exist_ok=True)
    out = os.path.join(args.out_dir, "trace.json")
    with open(out, "w") as f:
        json.dump(doc, f)
    print(json.dumps(doc["meta"], indent=2))
    print("wrote", out)


if __name__ == "__main__":
    main()
