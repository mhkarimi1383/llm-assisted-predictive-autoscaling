# Background

The technical foundations the article builds on: Kubernetes scaling
primitives, the autonomic control-loop framing, LLM serving conventions, and
multi-agent orchestration patterns. Companion documents:
[Problem Formulation](PROBLEM_FORMULATION.md), [Related Work](RELATED_WORK.md).

## 1. Kubernetes scaling primitives

**Horizontal Pod Autoscaler (HPA).** The built-in elastic controller. Every
sync period (default 15 s) it reads one or more metrics from the Metrics API
(served by metrics-server), computes the utilization ratio
`u(t) = usage / request`, and applies the ratio rule
`n* = ⌈ N_t · u(t) / u* ⌉` with a 10 % tolerance band (changes under 10 % are
ignored to dampen flapping). Scale-down has a stabilization window
(default 5 min) that resists shrinking below recent utilization; scale-up can
react immediately. HPA only *chooses* a replica number — it knows nothing
about schedulability, quotas, cooldown budgets, or why it acted.

**Vertical Pod Autoscaler (VPA).** Adjusts per-pod resource *requests* (not
replica counts), optionally evicting pods to apply new requests.
**Cluster Autoscaler (CA).** Adds/removes *nodes* when pods are unschedulable
or nodes are underutilized. The three compose but address different axes; HPA
is the direct baseline for this work.

**Scale subresource.** Deployments expose `apps/v1.Scale` — the write API our
executor uses — which carries `spec.replicas` plus the object `resourceVersion`,
enabling optimistic-concurrency writes (a conflict means the state moved since
the decision).

**metrics-server.** The in-cluster collector behind the Metrics API; scrapes
kubelet summaries and serves per-pod CPU/memory. Its ~1 min resolution bounds
how fast any utilization-driven controller (HPA or ours) can observe a change.

## 2. The autonomic control loop (MAPE-K)

Kephart and Chess's autonomic-computing reference model decomposes any
self-managing system into **M**onitor → **A**nalyze → **P**lan → **E**xecute
over shared **K**nowledge. The mapping is exact for this system:

| MAPE-K phase | Component | Algorithm reference |
|---|---|---|
| Monitor | Data Acquisition (`GetWorkloadSnapshot`) | Algorithm 2 |
| Analyze | the four analyst agents + validation | Algorithms 3–4 |
| Plan | weighted vote + synthesis + deterministic safety projection | Algorithms 5–6 |
| Execute | Scaling Executor (one checked write) | Algorithm 7 |
| Knowledge | the `LLMAutoscaler` CR: spec, pending operation, history, verdicts | Algorithms 1, 9 |

Framing the contribution this way also clarifies what is new: the Analyze/Plan
phases are delegated to an LLM multi-agent pipeline, while the Knowledge and
Execute phases remain deterministic and auditable.

## 3. LLM serving conventions

The system consumes LLMs exclusively through the **OpenAI-compatible
chat-completions** convention — `POST /chat/completions` with a message list,
optional `response_format: {type: json_object}` for structured output, and
provider-specific extras passed through (e.g. Z.AI GLM models accept
`reasoning_effort ∈ {low, high, max}` to bound reasoning-token spend). This
convention is implemented uniformly by Ollama, vLLM, OpenAI, Groq, and Z.AI,
which is what allows the CR's `llm.endpoint` to address any of them — or the
built-in deterministic `mock://` provider for tests. Two properties matter
for the decision pipeline: **JSON mode** makes the analysts' output
machine-parseable, and **low reasoning effort** keeps per-call latency and
token cost inside a 60 s control period.

## 4. Multi-agent orchestration patterns

Three patterns from the LLM-agent literature are used deliberately:

- **Fanout** — independent specialists receive the *same* context with
  role-specific objectives, run in parallel, and are joined under a deadline;
  errors and abstentions are first-class outcomes, not exceptions.
- **Quorum + weighted vote** — a decision exists only if enough roles
  responded (quorum) and one action holds strictly more than half the
  configured voting weight; the winning target is the weighted median.
- **Synthesis with tamper rejection** — a dedicated agent explains the
  *already fixed* decision; if its explanation silently changes the action or
  target, the explanation is discarded and a deterministic vote summary is
  recorded instead.

These patterns are standard in LLM orchestration frameworks (AutoGen,
HuggingGPT-style tool routing); the novelty here is applying them to a
closed-loop control problem with a deterministic engine downstream.

## 5. Why the LLM output must be gated

Language models provide *recommendations and explanations*; they have no
transactional view of the cluster, can hallucinate fields, disagree with each
other, or be unavailable. Three consequences are designed into the loop:

1. **Projection** — every proposal passes the deterministic guardrail `g(·)`
   (bounds, cooldown, rate, stabilization, health, quota, capacity); the model
   cannot mint authority.
2. **Reservation** — the decision is persisted as a pending operation before
   any write, so crashes and transport uncertainty are reconciled rather than
   retried blindly.
3. **Audit** — votes, verdicts, and reasons are stored per cycle; a decision
   can be reconstructed offline.

This mirrors the classical argument for separating *decision-making* from
*enforcement* in autonomic systems, with the LLM occupying exactly the
decision role.

## 6. Forecasting approaches

The forecast seam anticipates the standard taxonomy: statistical models
(ARIMA, Holt-Winters), regression and ML models (random forests, gradient
boosting), and sequence models (LSTM, PatchTST). The built-in provider
implements the simplest member of the statistical family: a Holt
linear-trend extrapolator over the workload's own observed per-pod CPU
history (with censoring of saturated samples), plus a `rest` seam for an
external predictor; both satisfy the same contract
(`{"points": [{timestamp, predicted_cpu, …}]}`), and a failed forecast
degrades gracefully to an abstaining forecast analyst rather than a stalled
cycle.
