# Problem Formulation

Symbolic formulation of the autoscaling problem this system addresses, the
notation used throughout the evaluation, and a symbolic comparison of how a
static-threshold controller (Kubernetes HPA) and the proposed LLM-based
multi-agent controller instantiate the same problem. Companion documents:
[Background](BACKGROUND.md) and [Related Work](RELATED_WORK.md).

## 1. System model

Consider one autoscaled workload `W` (a Kubernetes Deployment) observed at
discrete control instants `t = 0, 1, 2, …`:

- `N_t ∈ [N_min, N_max] ∩ ℤ` — replica count at time `t`;
- `c = (c_cpu, c_mem)` — declared resource **requests** of one replica
  (the scheduling and utilization basis);
- `λ(t)` — incoming request rate; `u(t) ∈ [0, ∞)` — observed utilization as a
  fraction of requests (CPU and/or memory), reported per pod;
- `F = {f(t+1), …, f(t+H)}` — forecast of demand over horizon `H`, produced by
  an external predictor (statistical model, ML model, or synthetic generator);
- `H_t = {(t_i, a_i, n_i^from, n_i^to)}` — the scaling history (executed
  actions with timestamps), kept in the resource status;
- `K_cap = ⌊C_alloc / c_cpu⌋` — the schedulable-pod bound implied by node
  allocatable capacity; `Q` — the namespace pod quota.

A **scaling action** at time `t` is `a_t = (action, n*)` with
`action ∈ {SCALE_UP, SCALE_DOWN, HOLD}` and `n* ∈ [N_min, N_max]`, where
`SCALE_UP ⇒ n* > N_t`, `SCALE_DOWN ⇒ n* < N_t`, `HOLD ⇒ n* = N_t`.

## 2. Constraints (hard, deterministic)

Any submitted write must satisfy all of:

```
N_min ≤ n* ≤ N_max                      (bounds)
t_now − t_last ≥ τ_c                    (cooldown between writes)
|{a_i : t_now − t_i ≤ 1 h}| ≤ ρ         (rate limit)
n* ≥ max{n_i^to : t_i ∈ [t_now − T_s, t_now]}   (downscale stabilization)
n* ≤ Q                                   (namespace quota)
n*·c_cpu + max(N_t, n*)−1·0 ≤ C_alloc   (capacity fit incl. rollout overlap;
                                         exact form: peak pods × c ≤ allocatable)
g(a_t) = PERMIT                          (deterministic guardrail over all of the above)
```

The guardrail `g` is a **pure function** of the proposal, the constraint set,
and the history — it never consults the LLM. Its verdict set is
`{APPROVED, CLAMPED, HELD, REJECTED}`; only `APPROVED`/`CLAMPED` may reach the
cluster, and `CLAMPED` implies `n*` replaced by the nearest feasible integer
without reversing the proposed direction.

## 3. Objective

The controller chooses actions to

```
minimize   J = Σ_t  [ n_t · c_cpu                        (provisioned resources)
                    + α · max(0, u(t) − u_hi)             (utilization violation)
                    + β · max(0, u_lo − u(t))             (under-utilization)
                    + γ · |N_t − N_{t−1}| ]               (oscillation)
```

subject to the hard constraints above, i.e. the classical
cost-vs-elasticity trade-off: over-provisioning wastes resources (findings:
HPA +70 % replicas over the demand-optimal point), under-provisioning risks
latency and errors (findings: fixed mode at 186 % of requests). The band
`[u_lo, u_hi]` and the weights are policy, configured per workload in the CR.

## 4. Notation table

| Symbol | Meaning | Domain / unit | Where it comes from |
|---|---|---|---|
| `N_t` | replica count at `t` | integer | Deployment `spec.replicas` |
| `N_min, N_max` | replica bounds | integer | CR `spec.minReplicas / maxReplicas` |
| `c_cpu, c_mem` | per-pod resource requests | cores / bytes | pod template |
| `u(t)` | observed utilization (fraction of requests) | [0, ∞) | metrics-server / Prometheus |
| `u_lo, u_hi` | acceptable utilization band | [0, ∞) | policy (CR / HPA target) |
| `λ(t)` | request rate | req/s | load generator / ingress |
| `F(t, H)` | forecast series over horizon `H` | points (ts, value) | forecast provider (`builtin`/`rest`) |
| `H_t` | scaling history | record list | CR `status.recentActions` |
| `τ_c` | cooldown | seconds | CR `safety.cooldownSeconds` |
| `T_s` | downscale stabilization window | seconds | CR `safety.stabilizationWindowSeconds` |
| `ρ` | max actions per hour | integer | CR `safety.maxActionsPerHour` |
| `m_s` | minimum funded step | replicas | CR `safety.minStepReplicas` |
| `Q` | namespace pod quota | integer | ResourceQuota |
| `K_cap` | schedulable-pod bound | integer | node allocatable ÷ `c_cpu` |
| `w_r` | analyst voting weight for role `r` | [0, ∞) | CR `reasoning.analystWeights` |
| `q` | quorum of valid votes | integer | CR `reasoning.quorum` |
| `conf` | recommendation confidence | [0, 1] | `min(support, mean winning confidence)` |
| `S_t` | shared decision snapshot | JSON record | Data Acquisition output |
| `a_t = (action, n*)` | scaling action | — | decision cycle output |
| `g(·)` | deterministic guardrail | → verdict | Safety Policy engine |
| `V_t = {v_r}` | validated analyst votes | record list | Multi-Agent Reasoning output |

## 5. Symbolic comparison of the two controllers

Both controllers solve the same constrained optimization, but instantiate the
decision function differently:

| Property | HPA (static ratio rule) | LLMAutoscaler (proposed) |
|---|---|---|
| Decision function | `n* = ⌈ N_t · u(t) / u* ⌉` with 10 % tolerance | `n* = weighted-median{ votes of winning action }` after `Vote_w(V_t)`; synthesizer explains the fixed result |
| Input signals | `u(t)` only (one resource metric per HPA object) | `u(t)`, forecast `F`, constraint state, history `H_t`, policy text — one shared snapshot `S_t` |
| Handling of missing signals | metric unavailable → no scaling | role-appropriate abstention; quorum decides whether a decision is possible at all |
| Constraint enforcement | bounds only; no cooldown/stabilization in the decision (both exist as options but as raw timers) | full projection through `g(·)` incl. cooldown, rate, stabilization, capacity, quota, clamping |
| Reaction to disagreement / low confidence | not representable | `HOLD` fallback with recorded reason |
| Capacity / schedulability awareness | none (may create Pending pods) | capacity fit checked in `g(·)` |
| Explainability | none | votes, verdict, reasons, policy-check audit lines in the CR status |
| Adaptation per workload | fixed target per HPA object | weights, quorum, thresholds, LLM endpoint — all per CR |
| Failure mode | rule misfires silently | abstention / HOLD / REJECTED with reasons; deterministic by construction |

## 6. Research questions restated symbolically

1. Can `π_aim = Project_g ∘ Vote_w` (evidence-fused, guard-gated) achieve
   `J(π_aim) ≤ J(π_hpa)` on the same trace — in particular its provisioning
   term — at equal service quality?
2. How does the fanout vote `Vote_w` behave under missing evidence
   (abstentions) and disagreement?
3. Does gating the LLM output through `g(·)` guarantee zero hard-constraint
   violations regardless of model output?
4. What does the richer decision function cost (decision latency, tokens,
   operational complexity) relative to the ratio rule?
