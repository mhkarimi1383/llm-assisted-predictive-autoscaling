#!/usr/bin/env python3
"""analyze.py — compute the evaluation rubric metrics for one experiment
mode directory (samples.csv, summary.json, persecond.jsonl, pods/events
finals) and print a Markdown-ready JSON block.

All peak-window figures are reported on the LOAD clock (seconds since
the load generator started). The sampler starts before the load, so
sample rows are shifted by the measured clock offset: the difference
between the load generator's start epoch (persecond.jsonl "ts" of t=0,
written by loadgen >= v2) and the first sampler timestamp. Data from
older generators without "ts" is analyzed unshifted.

Usage:
    analyze.py <mode-dir> <label> [--peak-start S] [--peak-end S]
"""

import argparse
import csv
import json
import os
import sys

PEAK_WINDOW = (480, 600)  # overridden via --peak-start/--peak-end


def load(mode_dir):
    d = {}
    with open(os.path.join(mode_dir, "samples.csv")) as f:
        d["samples"] = list(csv.DictReader(f))
    with open(os.path.join(mode_dir, "summary.json")) as f:
        d["summary"] = json.load(f)
    with open(os.path.join(mode_dir, "persecond.jsonl")) as f:
        d["persec"] = [json.loads(l) for l in f if l.strip()]
    for name in ("pods-final.json", "events-final.json"):
        p = os.path.join(mode_dir, name)
        if os.path.exists(p):
            with open(p) as f:
                d[name.split(".")[0]] = json.load(f)
    return d


def main(mode_dir, label):
    d = load(mode_dir)
    s = d["summary"]
    samples = d["samples"]
    persec = d["persec"]
    if not samples:
        print(json.dumps({"label": label, "error": "no samples"}, indent=2))
        return
    t0 = int(samples[0]["time"])
    peak_start, peak_end = PEAK_WINDOW

    # Sampler → load clock offset: seconds of samples taken before the
    # load started (reset sleep + build time). 0 when the generator did
    # not record its start epoch.
    ts0 = persec[0].get("ts") if persec else None
    offset = int(ts0 - t0) if ts0 else 0
    rel = lambda r: (int(r["time"]) - t0) - offset  # load-relative seconds

    # replica timeline stats
    specs = [int(r["spec_replicas"]) for r in samples]
    peak_rows = [r for r in samples if peak_start <= rel(r) < peak_end]
    peak_specs = [int(r["spec_replicas"]) for r in peak_rows] or specs
    peak_cpu = [float(r["cpu_milli"]) for r in peak_rows]
    peak_pct = [float(r["cpu_pct_of_requests"]) for r in peak_rows if r["cpu_pct_of_requests"]]
    peak_mem = [float(r["mem_mib"]) for r in peak_rows if r["mem_mib"]]

    # scaling reaction: first sample where spec > baseline(2) after peak start
    react = None
    for r in samples:
        rl = rel(r)
        if rl >= peak_start and int(r["spec_replicas"]) > 2:
            react = rl - peak_start
            break

    # provisioned CPU-seconds: replicas × request(500m=0.5 core) × 10 s
    prov = sum(int(r["spec_replicas"]) for r in samples) * 0.5 * 10

    # pod startup times (creation → PodReady) from pods-final.json,
    # counted only for pods created at or after this run's reset: the
    # list otherwise includes leftovers from earlier experiments.
    run_start = s.get("start_epoch")
    startups = []
    pods = d.get("pods-final", {})
    for p in pods.get("items", []):
        created = p["metadata"]["creationTimestamp"]
        from datetime import datetime, timezone
        fmt = "%Y-%m-%dT%H:%M:%SZ"
        # k8s timestamps are UTC; interpret them as UTC, not host-local.
        created_ts = datetime.strptime(created, fmt).replace(tzinfo=timezone.utc).timestamp()
        if run_start and created_ts < run_start - 300:
            continue  # pod predates this run's reset
        for c in p.get("status", {}).get("conditions", []):
            if c["type"] == "Ready" and c["status"] == "True":
                ready_ts = datetime.strptime(
                    c["lastTransitionTime"], fmt).replace(tzinfo=timezone.utc).timestamp()
                startups.append(ready_ts - created_ts)

    window = peak_end - peak_start
    if window <= 40:
        # Narrow window on a bursty replayed trace: pooled percentiles
        # from the run-time summary average the burst away. Report the
        # worst-second percentiles within the window instead.
        in_win = [x for x in persec if peak_start <= x["t"] < peak_end]
        peak_p95 = max((x.get("p95", 0) for x in in_win), default=0)
        peak_p99 = max((x.get("p99", 0) for x in in_win), default=0)
        peak_avg = sum(x.get("avg", 0) for x in in_win) / max(1, len(in_win))
    else:
        peak_p95 = s.get("peak_p95", 0)
        peak_p99 = s.get("peak_p99", 0)
        peak_avg = s.get("peak_avg", 0)
    out = {
        "label": label,
        "clock_offset_s": offset,
        "peak_window_s": [peak_start, peak_end],
        "peak_p95_ms": round(peak_p95 * 1000, 1),
        "peak_p99_ms": round(peak_p99 * 1000, 1),
        "peak_avg_ms": round(peak_avg * 1000, 1),
        "peak_served_rps": round(sum(x["rps"] for x in persec
                                     if peak_start <= x["t"] < peak_end) / window, 1),
        "error_rate_pct": round(s["errors"] / max(1, s["total_requests"]) * 100, 3),
        "peak_errors": s.get("peak_errors"),
        "peak_cpu_milli_avg": round(sum(peak_cpu) / max(1, len(peak_cpu)), 0),
        "peak_cpu_pct_of_requests": round(sum(peak_pct) / max(1, len(peak_pct)), 1) if peak_pct else None,
        "peak_mem_mib_avg": round(sum(peak_mem) / max(1, len(peak_mem)), 1) if peak_mem else None,
        "replicas_min": min(specs), "replicas_max": max(specs),
        "replicas_at_peak_avg": round(sum(peak_specs) / max(1, len(peak_specs)), 1),
        "scaling_reaction_s": react,
        "pod_startup_s": round(sum(startups) / len(startups), 1) if startups else None,
        "provisioned_cpu_core_seconds": round(prov, 0),
        "total_requests": s["total_requests"],
    }
    print(json.dumps(out, indent=2))


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("mode_dir")
    ap.add_argument("label")
    ap.add_argument("--peak-start", type=float, default=480)
    ap.add_argument("--peak-end", type=float, default=600)
    args = ap.parse_args()
    PEAK_WINDOW = (args.peak_start, args.peak_end)
    main(args.mode_dir, args.label)
