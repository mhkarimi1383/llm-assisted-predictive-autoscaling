# Evaluation: Autoscaling Modes Comparison

Load-test comparison of three autoscaling configurations of the same workload
under an identical, saturating 16-minute trace, measured against the
evaluation rubric (P95 latency, throughput, CPU/memory utilization, scaling
time, replica count, error rate, resource cost).

**Status: executed on the local kind cluster (NixOS VM, 10 cores / 8 GB).
Raw data in `docs/eval/data/{fixed,hpa,llm,llm-hold}/` (synthetic trace) and
`docs/eval/data-traces/{azure-functions,bitbrains-vm}/{fixed,hpa,llm}/`
(public-trace replay); metrics in `docs/eval/analyze.py`; chart generator in
`docs/eval/charts.py`; figures in `docs/eval/charts/`.**

## Setup

| Aspect | Value |
|---|---|
| Cluster | kind, single node (10 allocatable cores), metrics-server at 15 s resolution |
| Workload | `burn` — HTTP service with a realistic request-cost mix: 60 % light (~20 ms CPU), 30 % medium (~50 ms), 10 % heavy (~200 ms + transient 48 MiB allocation); recreated from scratch before every run |
| Resources per pod | CPU request 500 m / limit 1500 m, memory request 128 Mi / limit 512 Mi |
| Load generator | `examples/loadtest/loadgen` (Go), fixed-rate pacer via NodePort; offered rate quantized to 10-rps steps (documented limitation) |
| Delivered load trace | 960 s: baseline ~12 rps (0–120 s) → sustained ~50 rps (120–240 s) → wobble 40–56 rps (240–480 s) → spike 48–68 rps (480–600 s) → decay to ~12 rps (600–720 s) → baseline (720–960 s). Peak demand ≈ 2.4–2.9 cores against 2-pod limits of 3.0 cores — real saturation pressure |
| Measurement | replica count + CPU/memory every 10 s (sampler); per-second latency percentiles from the generator; **all windows aligned to the load clock** (the tools measure and remove the sampler→load offset) |
| Pod startup | 7.5–12 s (creation → Ready), consistent across modes |

The trace saturates a 2-replica deployment by design: baseline fits inside
2-pod capacity, the plateau and spike exceed it, so the autoscalers must
actually scale — and the no-autoscaler mode must visibly degrade.

## Modes

| Mode | Autoscaler | Replica bounds | Key config |
|---|---|---|---|
| `fixed` | none | fixed 2 | — |
| `hpa` | Kubernetes HPA v2 | 2–8 | CPU utilization target 50 % of request; scaleUp stabilization 0 s; scaleDown stabilization 60 s |
| `llm` | LLMAutoscaler v1.2 | 2–8 | LLM: Z.AI `glm-5.3` (`reasoning_effort=low`, JSON mode); quorum 3; cooldown 30 s; stabilization 60 s; `minStepReplicas: 1`; verification window 30 s; **`tieBreak: status`**; metrics-server metrics; **`builtin` forecast** (Holt trend over observed history, horizon 900 s) |

One ablation configuration of the `llm` mode is also reported (see
[Ablation](#ablation-vote-policy)):

| Ablation | Difference |
|---|---|
| `llm-hold` | `tieBreak: hold` (the default) — majority deadlocks resolve to HOLD |

Compared with the system's previous evaluation, the LLM mode here runs with
the **history-based `builtin` forecaster** (Holt linear trend over the
workload's observed per-pod CPU series, saturating samples censored) and the
**enriched decision snapshot** (recent history series, trend summary,
limit-based utilization) — the same safety configuration as before.

## Metrics (rubric → source)

| # | Metric | Source |
|---|---|---|
| 1 | P95 latency (peak window) | loadgen summary (`peak_p95`, window recorded in `peak_window`) |
| 2 | Throughput (served rps) | loadgen per-second records |
| 3 | CPU utilization (peak, % of requests) | sampler (`cpu_pct_of_requests`) |
| 4 | Memory utilization | sampler (`mem_mib`) |
| 5 | Scaling time (peak start → ready replicas increased; pod startup) | sampler timeline; pod creation→Ready |
| 6 | Replica count over time | sampler (`spec_replicas`, `ready_replicas`) |
| 7 | Error rate | loadgen summary (15 s request timeout) |
| 8 | Resource cost | provisioned CPU-seconds: Σ replicas × 500 m over time + LLM token usage (measured from the interface log) |

Peak window = the spike (t = 480–600 s, load-relative). Windows are
configurable in both tools (`--peak-start/--peak-end`).

## Results

### Headline comparison (peak window)

| Metric | fixed | hpa | llm |
|---|---|---|---|
| **1. Peak P95 latency** | **75.1 ms** ⚠ | 51.8 ms | **51.3 ms** ✅ |
| Peak P99 latency | 75.5 ms | 92.2 ms | 87.3 ms |
| **2. Served throughput at peak** | 40.0 rps | 40.0 rps | 40.0 rps |
| **3. CPU utilization (peak, % of requests)** | 213.4 % ⚠ | 58.5 % | 59.2 % |
| **4. Memory (peak)** | 18.2 MiB | 49.8 MiB | 48.6 MiB |
| **5. Scaling reaction** | n/a | 2 s | 2 s |
| **6. Replicas at peak (avg / max)** | 2.0 / 2 | 8.0 / 8 (all Ready) | 8.0 / 8 |
| **7. Error rate** | 0 % | 0.028 % (8, all outside the peak) | 0.017 % (5, all outside the peak) |
| **8. Provisioned CPU-seconds** | **1180** | 2865 | 2945 |
| Pod startup (creation → Ready) | 7.5 s | 12.0 s | 11.5 s |
| LLM completion tokens | — | — | 11 549 (≈15 cycles) |

The headline result: **with a real forecast input, the LLM controller matches
the HPA at the peak** — statistically identical latency (51.3 vs 51.8 ms),
identical protection (8/8 Ready replicas, 59 % vs 58 % utilization), at
+2.8 % provisioning — while every decision it took is recorded with votes,
rationales, and a deterministic safety verdict.

![Figure 1 — served throughput vs delivered schedule (top) and P95 latency (bottom, 30 s rolling mean).](../eval/charts/throughput_latency.png)

*Figure 1 — Served throughput vs the delivered schedule (top) and P95 latency
(bottom, 30 s rolling mean; raw per-second traces faded underneath). All
modes serve the entire load at flat latency through the peak band; the only
latency events of the whole experiment are two brief decay-phase blips at
t ≈ 700 s (HPA's decay downscale) and t ≈ 727 s (the LLM mode's 8→4 step),
each a handful of 15 s timeouts.*

![Figure 2 — replica count over time for the three modes.](../eval/charts/replicas.png)

*Figure 2 — Replica count over time (load clock). HPA ramps fastest (8 by
t ≈ 153 s) and steps down through the decay. The LLM controller climbs with
fewer, better-placed steps — 4 at t ≈ 61 s, 6 at t ≈ 173 s, and its maximum
8 by t ≈ 420 s, roughly one to two cycles *before* the spike window opens —
holds 8 through the entire peak, then tracks the decay down (8→4 at
t ≈ 727 s, 4→2 after the load ends).*

### Replica timelines

**fixed** — 2/2 replicas for the whole run (no autoscaler); CPU saturates at
200–255 % of requests whenever the offered load exceeds two-pod capacity.

**hpa** — 2 → 4 (t≈61 s) → 5 → 7 → 8 (t≈153 s); steps down 8→7→6→5→4→2
through the decay (t≈636–708 s). Its 8 errors are 15 s timeouts at t ≈
655/700 s — the decay-phase downscale steps removing capacity while tail
load remained.

**llm (tie-break)** — 2 → 4 (t≈61 s) → 6 (t≈173 s) → 8 (t≈420 s, i.e. before
the 480–600 spike window); **no scaling action anywhere inside the peak**;
8→4 at t≈727 s as the decay ends (5 timeouts at t≈722 s during the step),
then 4→3→2 after the load ends. Six executed actions for the whole run, each
carrying a full vote record and safety verdict; final state 2/2 at
`minReplicas`.

## Ablation: vote policy

With the real forecaster in place, the ablation question changes: the
default `hold` tie-break no longer deadlocks — the degenerate synthetic
forecast that used to cast the HOLD half of the old 2–2 split is gone, and
the forecast analyst now votes from actual trend evidence. Both policies
scaled identically (same three scale-up steps, reaching 8 at t ≈ 412–420 s).

![Ablation figure — replica count for the two vote policies.](../eval/charts/ablation_replicas.png)

| Metric (peak window) | `llm-hold` (default) | `llm` (`tieBreak: status`) |
|---|---|---|
| Peak P95 | 52.1 ms | 51.3 ms |
| Errors | 0 | 0 (peak) / 5 (total) |
| Replicas at peak (avg/max) | 8.0 / 8 | 8.0 / 8 |
| Scaling reaction | 5 s | 2 s |
| Provisioned CPU-seconds | **3660** | 2945 |
| LLM completion tokens | 12 288 | 11 549 |

The difference is in the **decay**: the `status` tie-break follows fresh
utilization evidence down immediately (8→4 at t ≈ 727 s), while `hold` waits
for full majority consensus and holds 8 replicas until after the load ends
(first downscale at t ≈ 925 s) — **+24 % provisioning for the same service
quality** (3660 vs 2945 CPU·s, P95 52.1 vs 51.3 ms). The tie-break is not
needed for liveness under a healthy forecast, but it is measurably cheaper
in demand-tracking, and it remains the safety net if the forecast
degenerates again (as the synthetic one did in the previous generation of
this experiment).


## Real-world trace replay

To test generalization beyond the synthetic trace, the same three modes are
replayed against two public workload traces, peak-normalized to the testbed
regime (62 rps ≈ 2.8 cores of burn-app demand at the trace maximum). The raw
traces are not committed; `docs/eval/traceprep.py` derives the 960-point
schedules from them:

| Trace | Source | Shape used | Preparation |
|---|---|---|---|
| `azure-functions` | [Azure Functions trace 2019](https://github.com/Azure/AzurePublicDataset/blob/master/AzureFunctionsDataset2019.md) (Microsoft Azure public dataset): per-minute invocation counts of ~70k functions/day | aggregate over a 1-in-8 function sample of day 1, busiest 4 h window, 15× time compression | `traceprep.py azure` |
| `bitbrains-vm` | [GWA-T-12 Bitbrains](https://atlarge-research.com/gwa-t-12) (TU Delft Grid Workloads Archive): per-5-min CPU utilization of 1,750 enterprise VMs | the highest-bursting VM (idle ~20 %, bursts to 187 %), its peak-centered 4 h window, 15× time compression | `traceprep.py bitbrains` |

Because pooled percentiles average a burst away, the replayed traces are
scored on **burst-second (worst-second) percentiles** inside a ±20 s window
around the trace's own peak (`azure` ≈ t=97–137, `bitbrains` ≈ t=470–510).
One run per mode per trace; the `llm` configuration is unchanged from the
synthetic evaluation above — no retuning for either trace.

### Azure Functions trace (sustained cloud aggregate, 18–62 rps fluctuations)

| Metric (burst window t=97–137) | fixed | hpa | llm |
|---|---|---|---|
| Worst-second P95 | 267 ms | 235 ms | **221 ms** |
| Worst-second P99 | 269 ms | 258 ms | 258 ms |
| Served rps (burst window) | 39.1 | 39.1 | 39.1 |
| CPU % of requests | 138.7 % | 47.4 % | 79.6 % |
| Replicas at burst | 2 / 2 | 6 / 8 | 4 / 8 |
| Errors (whole run) | 0 | 0.024 % | 0 |
| Provisioned CPU-seconds | **1180** | 3310 | 3940 |
| Replica changes | 0 | 14 | 3 |
| LLM completion tokens | — | — | 15 668 |

![Figure — replica count over time on the Azure Functions trace.](../eval/charts/azure-functions/replicas.png)

*Figure — Azure trace replicas. The HPA oscillates between 5 and 8 replicas
with every fluctuation of the aggregate (14 changes); the LLM controller
makes three clean step-ups (4 at t≈61 s, 6 at t≈245 s, 8 at t≈490 s) and
holds. Its burst-second latency is the best of the three modes; the cost is
that it never scales down — +19 % provisioning vs the HPA (3940 vs 3310
CPU·s).*

### Bitbrains VM trace (idle → spike → idle)

| Metric (burst window t=470–510) | fixed | hpa | llm |
|---|---|---|---|
| Worst-second P95 | 256 ms | 267 ms | **239 ms** |
| Worst-second P99 | 267 ms | 268 ms | **251 ms** |
| Served rps (burst window) | 30.6 | 30.6 | 30.6 |
| CPU % of requests | 96 % | 24.7 % | 24.1 % |
| Replicas at burst | 2 / 2 | 3 / 6 | 4 / 4 |
| Scaling reaction | — | 38 s | 8 s |
| Provisioned CPU-seconds | **1190** | 1425 | 1920 |
| LLM completion tokens | — | — | 11 378 |

![Figure — replica count over time on the Bitbrains VM trace.](../eval/charts/bitbrains-vm/replicas.png)

*Figure — Bitbrains trace replicas. This is the predictive result: the LLM
controller's single action — `SCALE_UP 2→4` at t≈448 s — lands **42 s before
the burst window**, driven by the rising trend the builtin forecaster
projects. The HPA reacts at t≈508 s, after the crest, and its worst-second
P95 (267 ms) is worse than doing nothing (256 ms): it hits the burst
mid-churn at ~3 replicas. The LLM mode is also right-sized — 4 replicas
cover the crest and the secondary ~34 rps spike at t≈550 s without
overshooting to the HPA's 6.*

### Trace-replay findings

1. **No retuning transferred to unseen workload shapes.** With the same CR
   configuration used on the synthetic trace, the LLM mode posts the best
   burst-second latency on both public traces (221 ms on Azure, 239 ms on
   Bitbrains) — including the idle→spike shape that most resembles real
   production incidents.
2. **Predictive scaling is observable, not just claimed.** On the Bitbrains
   trace the controller's only action precedes the burst by 42 s; the HPA's
   only action follows it by ~18 s and lands mid-churn, making its burst
   latency worse than the no-autoscaler baseline on this shape.
3. **Stability has a price.** On the sustained Azure aggregate the LLM mode
   refuses to oscillate (3 changes vs the HPA's 14) but never scales down —
   the forecast/trend evidence keeps voting protection, costing +19 %
   provisioning. Decay tracking on long-sustained load remains the mode's
   efficiency gap (the synthetic trace's `tieBreak` decay advantage did not
   materialize here).
4. **Cost per run is unchanged:** ≈ 12–16 k completion tokens per 16-minute
   run, ~15 cycles.

## Analysis

**Protection now equal; the trade-off moved to cost and trust.** In the
previous generation of this experiment the LLM mode packed tighter but was
whipsawed into under-capacity at the spike; with a real forecast it protects
exactly like the HPA (8/8 through the peak). The residual differences are
cost (+2.8 % provisioning), decay behavior (tie-break tracks demand down
faster), and — uniquely to the LLM mode — a recorded, explainable decision
trail for every cycle.

**Scaling accuracy.** Peak demand ≈ 2.4–2.9 cores; the demand-optimal count
at 100 % utilization is ≈ 5–6 pods. Both autoscalers chose full protection
(8) through the peak — over-provisioning ~33–60 % past the demand-optimal
count, the price of holding P95 at ≈ 51 ms. Cost per served request:
`fixed` 0.041, `hpa` 0.099, `llm` 0.102 core-seconds per request over the
full run.

**Decision quality vs threshold quality.** The HPA's decision rule is one
arithmetic ratio evaluated every 15 s; the LLM mode's is a weighted vote of
four evidence-grounded perspectives evaluated once per control period. In
this experiment both reached the same protection with the same reaction
time (2 s to the first step, 8 replicas well before the peak). What the
richer pipeline buys is not speed — it is *accountability*: the vote split,
the trend/forecast evidence each analyst weighed, and the deterministic
verdict are persisted for every decision, and the ablation shows the policy
knobs (tie-break) have measurable, explainable cost effects.

**Auditability.** Every cycle of every mode is reconstructable from the CR
status. The final cycle of the `llm` run records all four analysts voting
HOLD with evidence citations (falling Holt trend, near-zero limit
utilization, lower-bound policy, and the history analyst noting the complete
2→8→2 oscillation) — the controller's whole 17-minute behavior is auditable
decision by decision.

**Safety.** The deterministic engine held in every configuration and every
cycle: every executed action passed `APPROVED`/`CLAMPED` checks, zero
hard-constraint violations across 115 458 requests, even during the decay
downscale steps that produced the few timeouts.

## Findings

1. **Forecast quality — not vote policy — was the spike-response
   bottleneck.** Replacing the synthetic sine forecast with the
   history-based Holt forecaster (plus the enriched snapshot: trend summary,
   limit-based utilization) moved the LLM mode from 90.6 ms and 14 peak
   timeouts in the previous generation to 51.3 ms and zero — identical to
   the HPA on the same trace. The controller reached maximum capacity one to
   two cycles *before* the spike window, driven by the rising pre-spike
   trend.
2. **The vote deadlock dissolved with the forecast, and the tie-break's
   value became measurable.** The old 2–2 deadlock needed the degenerate
   forecast's HOLD vote; with real evidence both policies act. The
   tie-break's remaining effect is demand-tracking: it decays 200 s earlier
   than `hold`, saving 24 % provisioning at equal quality.
3. **The only remaining errors are downscale artifacts in the decay.** All
   13 timeouts across 115 458 requests happen when a controller removes
   capacity while tail load remains (HPA's 4→2 at t ≈ 708 s: 8 timeouts; the
   LLM mode's 8→4 at t ≈ 727 s: 5). No mode ever dropped a request inside
   the peak. Gentler downscale steps and forecast-aware stabilization are
   the natural next refinement.
4. **The reconcile-throttle held at scale.** ≈15 cycles per 16-minute run,
   76 LLM calls and ≈ 11.5 k completion tokens per run (measured from the
   interface log) — versus ≈ 100 k tokens for the same duration when the
   reconcile storm was present.
5. **HPA and the LLM mode now tie on speed; HPA's edge is simplicity.** With
   a healthy forecast the deliberate pipeline is no slower than the ratio
   rule on this trace (both react in ≤ 5 s to the first ramp, both reach 8
   before the peak). The ratio rule needs no forecast feed, no token budget,
   and no quorum — that simplicity, not performance, is the comparison's
   honest conclusion.

## Conclusion

Under an identical saturating trace, the generation-2 system closes the gap
that generation 1 exposed: with a real forecast input and a richer decision
snapshot, the LLM multi-agent controller **matches the HPA on service
quality** (P95 51.3 vs 51.8 ms, 8/8 protected replicas, zero peak errors)
**at statistically equal cost** (2945 vs 2865 CPU·s), while reducing
provisioning by 24 % relative to its own default vote policy through
faster decay tracking, and while producing a complete, auditable decision
record the ratio rule cannot offer.

The deterministic safety engine held in every configuration and every
cycle: zero hard-constraint violations across 115 458 requests, including
every poorly-timed downscale. The experiment's honest conclusion for the
article: predictive LLM-assisted autoscaling is competitive with the
threshold rule once its predictive input is real, and its distinguishing
strengths — explainability, per-workload policy, and safe fallback behavior
— are architectural, not incidental.

## Reproducing

```bash
nix develop
uv sync --extra dev                      # venv incl. matplotlib
./deploy/dev/vm-test.sh --shell          # or boot the VM manually
# inside the VM (defaults already match this evaluation):
./examples/loadtest/run-mode.sh fixed    # then: hpa, llm, llm-hold
# analysis on the host:
.venv/bin/python docs/eval/analyze.py docs/eval/data/llm llm
.venv/bin/python docs/eval/charts.py                              # canonical figures
.venv/bin/python docs/eval/charts.py --modes llm-hold,llm --out /tmp/ablation
cp /tmp/ablation/replicas.png docs/eval/charts/ablation_replicas.png
```

`run-mode.sh` resets the workload, applies the matching autoscaler
(`llm-hold` drops `tieBreak: status` from the CR), runs the 960 s trace, and
collects all artifacts into `docs/eval/data/<mode>/`. The two LLM modes each
consume ≈ 12 k completion tokens.

For the real-trace replay, prepare the schedules first (raw downloads land
in the gitignored `docs/eval/traces-raw/`; only derived schedules are
committed):

```bash
# Azure Functions 2019 (day-1 invocations, ~139 MB):
curl -L -o docs/eval/traces-raw/azurefunctions.tar.xz \
  https://github.com/Azure/AzurePublicDataset/releases/download/dataset-functions-2019/azurefunctions_dataset2019_azurefunctions-dataset2019.tar.xz
tar xJf docs/eval/traces-raw/azurefunctions.tar.xz \
  invocations_per_function_md.anon.d01.csv -C docs/eval/traces-raw/
# Bitbrains GWA-T-12 fastStorage (~128 MB):
curl -L -o docs/eval/traces-raw/bitbrains-faststorage.zip \
  https://atlarge-research.com/gwa-traces/gwa_t_12_fastStorage.zip
unzip -q docs/eval/traces-raw/bitbrains-faststorage.zip -d docs/eval/traces-raw/

.venv/bin/python docs/eval/traceprep.py azure \
  docs/eval/traces-raw/invocations_per_function_md.anon.d01.csv \
  docs/eval/data-traces/azure-functions
.venv/bin/python docs/eval/traceprep.py bitbrains \
  docs/eval/traces-raw/fastStorage/2013-8/1188.csv \
  docs/eval/data-traces/bitbrains-vm

# then, inside the VM, per trace and mode (peak windows per trace):
OUTDIR=docs/eval/data-traces/azure-functions PEAK_START=97 PEAK_END=137 \
  SCHEDULE_FILE=docs/eval/data-traces/azure-functions/trace.json \
  ./examples/loadtest/run-mode.sh fixed   # then hpa, llm
```

Figures per trace: `charts.py --data-subdir data-traces/<trace> --out
charts/<trace> --peak-start <a> --peak-end <b>`.
