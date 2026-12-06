# Related Work

Prior art organized by decision mechanism, with a dimension-by-dimension
comparison against the proposed system, and the research gap this work
addresses.

> **Note on references.** Entries below are real, commonly cited works,
> drafted for the article's related-work section. Journal/conference entries
> link to Google Scholar (stable search); arXiv entries link to the canonical
> preprint. Verify exact page numbers, DOIs, and author lists against the
> publisher pages before submission.

## 1. Rule-based and reactive autoscaling

- **Kubernetes HPA** ([docs](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/)) — the platform baseline: a per-object ratio rule
  (`n* = ⌈N·u/u*⌉`, 10 % tolerance) over Metrics-API signals, with a
  scale-down stabilization window. Fast, trivial to operate, but
  single-signal, memoryless beyond the stabilization timer, blind to
  schedulability, and unexplainable.
- **VPA** ([repo](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler)) /
  **Cluster Autoscaler** ([repo](https://github.com/kubernetes/autoscaler)) — orthogonal axes (resource
  requests; node count). Complementary to HPA rather than competing with it.
- **Autonomic computing (MAPE-K)** — Kephart & Chess, *"The Vision of
  Autonomic Computing"*, IEEE Computer 2003
  ([IEEE Xplore](https://ieeexplore.ieee.org/document/1202525)) —
  the reference loop
  (Monitor–Analyze–Plan–Execute over shared Knowledge) frames every
  self-managing system; classical instantiations implement Analyze/Plan as
  fixed policies or control rules. This work keeps the loop but delegates
  Analyze/Plan to an LLM multi-agent pipeline behind a deterministic gate.
- **Feedback Control of Computing Systems** (Hellerstein, Diao, Parekh,
  Tilbury — Wiley 2004,
  [publisher page](https://www.wiley.com/en-us/Feedback+Control+of+Computing+Systems-p-9780471266372)) — the
  control-theoretic view (set point, actuator, feedback) that motivates our
  utilization band `[u_lo, u_hi]`, cooldown, and stabilization as standard
  damping mechanisms.

## 2. Forecast-based (predictive) autoscaling

- **Roy, Dubey, Gokhale (IEEE CLOUD 2011)** — [*Efficient autoscaling in the
  cloud using predictive models for workload
  forecasting*](https://scholar.google.com/scholar?q=Efficient+autoscaling+in+the+cloud+using+predictive+models+for+workload+forecasting):
  workload
  prediction feeding proactive scaling decisions; the classic argument that
  reactive thresholds always trail the load.
- **Calheiros, Masoumi, Ranjan, Buyya (IEEE TNSM 2015)** — [*Workload
  prediction using ARIMA, Markov, and linear regression models for
  cloud*](https://scholar.google.com/scholar?q=Workload+Prediction+Using+ARIMA+Markov+and+Linear+Regression+Models+for+Cloud):
  statistical forecast quality evaluation; supports our choice of a forecast
  seam decoupled from the scaling controller.
- **Lorido-Botrán, Miguel-Alonso, Lozano** — [*A review of autoscaling
  techniques for elastic applications in cloud
  environments*](https://scholar.google.com/scholar?q=A+review+of+autoscaling+techniques+for+elastic+applications+in+cloud+environments)
  (Journal of Grid Computing 2014; earlier magazine version *Autoscaling Web
  Applications in the Cloud: A Survey*, IEEE Cloud Computing 2012): taxonomy of
  reactive / predictive / hybrid controllers and the cost-vs-SLA trade-off —
  the objective function in our problem formulation follows this taxonomy.

Predictive works supply the **forecast signal** but still decide with fixed
arithmetic on top of it; none fuse the forecast with live constraints,
history, and policy into a reasoned decision, and none explain their choice.

## 3. Learning-based autoscaling

- **DeepRM (Mao, Alizadeh, Menache, Kandula — HotNets 2016,
  [arXiv:1610.08928](https://arxiv.org/abs/1610.08928))** — resource
  management as reinforcement learning; demonstrated learned policies beating
  heuristics, at the cost of a training pipeline, weak interpretability, and
  reward-shaping fragility.
- **Google Autopilot (Lim et al., EuroSys
  2023, [Scholar](https://scholar.google.com/scholar?q=Autopilot+Workload+Autoscaling+and+Resource+Management+at+Google))** — production-scale
  workload autoscaling and resource management at Google: a hierarchy of
  ML-based and rule-based components with class-specific policies. The
  strongest evidence that mature autoscaling needs *heterogeneous evidence
  and layered policies* — exactly the shape our CRD-level policy surface
  exposes to small deployments.

Learning-based controllers adapt but are opaque and expensive to specialize
per workload; our design externalizes adaptation to per-CR weights, quorum,
thresholds, and model choice, with zero training pipeline.

## 4. Kubernetes-specific studies

Empirical studies of HPA behavior document the same artifacts we measured:
metric-resolution-bounded reaction times, scale-down flapping mitigated by
stabilization windows, and replica counts that can outrun schedulability
(our finding: HPA scheduled 7 pods, 3 never Ready). Tooling ([kind](https://kind.sigs.k8s.io/),
[metrics-server](https://github.com/kubernetes-sigs/metrics-server),
[Prometheus](https://prometheus.io/)) is the standard local evaluation stack this work
adopts.

## 5. LLM multi-agent orchestration

- **AutoGen (Wu et al., 2023,
  [arXiv:2308.08155](https://arxiv.org/abs/2308.08155))** — multi-agent LLM application framework
  (conversational agents with tool use); establishes the fanout/cooperation
  patterns our analyst pipeline instantiates.
- **HuggingGPT (Shen et al., NeurIPS 2023,
  [arXiv:2303.17580](https://arxiv.org/abs/2303.17580))** — an LLM orchestrating specialist
  models; the "controller LLM + task-specific executors" shape.
- **Toolformer (Schick et al., 2023,
  [arXiv:2302.04761](https://arxiv.org/abs/2302.04761))** — LLMs invoking tools; supports the
  pattern of models consuming structured evidence and emitting structured
  verdicts.

These works establish orchestration mechanics but target *task execution*,
not closed-loop **control of a production system** — none addresses safety
projection, budget reservation, or audit semantics for infrastructure writes.

## 6. Comparison table

| Work / system | Decision rule | Forecast signal | Multi-signal reasoning | Hard-constraint enforcement | Explainability | Training required | Closed-loop K8s writes |
|---|---|---|---|---|---|---|---|
| [HPA](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/) | ratio rule vs static target | — | — (1 metric) | bounds only | none | no | yes |
| VPA | request estimation | — | — | — | none | no | requests only |
| Cluster Autoscaler | unschedulability heuristic | — | — | node pool rules | none | no | nodes only |
| [Roy et al. 2011](https://scholar.google.com/scholar?q=Efficient+autoscaling+in+the+cloud+using+predictive+models+for+workload+forecasting) | predicted demand + threshold rules | ✅ ML forecast | — | ad hoc | none | yes (forecast model) | simulation |
| [Calheiros et al. 2015](https://scholar.google.com/scholar?q=Workload+Prediction+Using+ARIMA+Markov+and+Linear+Regression+Models+for+Cloud) | forecast quality study | ✅ ARIMA/Markov | — | — | none | yes | — |
| [DeepRM 2016](https://arxiv.org/abs/1610.08928) | RL policy | — | partial (state vector) | via reward shaping | none | **yes (RL)** | simulation |
| [Google Autopilot 2023](https://scholar.google.com/scholar?q=Autopilot+Workload+Autoscaling+and+Resource+Management+at+Google) | layered ML + rules | ✅ (per class) | ✅ (hierarchical) | ✅ (class policies) | internal dashboards | yes | production (Google) |
| [AutoGen](https://arxiv.org/abs/2308.08155) / [HuggingGPT](https://arxiv.org/abs/2303.17580) | LLM orchestration | — | ✅ (agents) | — | conversation log | no (foundation model) | **no** |
| **This work (v1.1)** | **fanout vote + weighted median, guard-gated** | ✅ (pluggable: builtin/rest) | ✅ (forecast + status + policy + history, quorum) | ✅ (deterministic engine: bounds, cooldown, rate, stabilization, health, quota, capacity; reservation + reconciliation) | ✅ (votes, verdict, reasons, policy checks per cycle in CR status) | no (zero-shot; model swappable per CR) | **yes (Scale subresource, dry-run, events)** |

## 7. Research gap

To the best of our knowledge, no published system combines:

1. **LLM multi-agent reasoning over heterogeneous autoscaling evidence** —
   forecast *and* live state *and* constraints *and* scaling history, run in
   parallel with role-based abstention;
2. **A deterministic post-vote safety projection** with production semantics
   (cooldown/rate/stabilization/quota/capacity, clamping, persisted
   reservations, uncertain-write reconciliation);
3. **A per-workload declarative policy surface** (CRD) exposing bounds,
   temporal limits, voting weights, quorum, confidence thresholds, and even
   the LLM endpoint — configurable without touching the controller;
4. **End-to-end decision auditability** — every cycle's votes, verdict,
   reasons, and executed actions reconstructable from the resource status.

Published LLM-agent systems stop at task orchestration; published
autoscalers stop at fixed arithmetic or opaque learned policies. This work
occupies the intersection and evaluates it against the HPA baseline under an
identical load trace (see [Evaluation](EVALUATION.md)).
