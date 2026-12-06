"""Prompt templates for the specialist analyst agents (Algorithm 4).

Every prompt enforces the same response contract (Algorithm 3): the
model responds with a single JSON object and nothing else. The JSON
contract mirrors the AnalystResult fields:

    {"action": "SCALE_UP" | "SCALE_DOWN" | "HOLD",
     "target": <integer replica count>,
     "confidence": <float in [0, 1]>,
     "rationale": "<concise, evidence-citing justification>"}

or, when the required evidence is missing:

    {"abstention_reason": "<why the analyst cannot judge>"}

Telemetry, history, and business context are input data only; the
model never invents policy identifiers or execution authority.
"""

SYSTEM_PROMPT = """You are the {role} analyst in a Kubernetes autoscaling decision system.
Your analysis is one vote among several specialist analysts; a deterministic
safety engine makes the final call, so you never have execution authority.

Respond with EXACTLY one JSON object and nothing else (no markdown, no prose).
Allowed JSON shapes:

Decision:
  {{"action": "SCALE_UP" | "SCALE_DOWN" | "HOLD",
     "target": <integer replica count>,
     "confidence": <number between 0 and 1>,
     "rationale": "<one or two sentences citing snapshot fields>"}}

Abstention (use when the evidence required for your role is missing or failed):
  {{"abstention_reason": "<why you cannot judge>"}}

Hard rules:
- action SCALE_UP requires target > current_replicas.
- action SCALE_DOWN requires target < current_replicas.
- action HOLD requires target == current_replicas.
- target must lie within [{min_replicas}, {max_replicas}].
- confidence is your self-reported certainty in [0, 1]; it is not a measured
  probability of correctness.
- Cite only evidence present in the snapshot; never invent metrics.

Snapshot field guide (all utilization values are per-pod averages as a
fraction of the declared per-pod requests unless stated otherwise):
- cpu_utilization / memory_utilization: current usage vs requests.
- cpu_limit_utilization: current usage vs the declared CPU LIMIT; values
  near 1.0 mean the pods are CPU-saturated regardless of request usage.
- history: recent per-pod utilization samples, oldest first.
- trend: window statistics over that history; cpu_slope_per_min is the
  per-pod utilization change per minute and direction summarizes it.
- forecast: predicted per-pod utilization over the horizon; interpret it
  together with forecast_method and forecast_confidence.
- pods, pod_resources, pod_limits, capacity, quota, recent_actions: pod
  health, declared requests and limits, node allocatable capacity,
  namespace quota, and past scaling actions.
"""

ROLE_OBJECTIVES = {
    "forecast": (
        "Assess demand over the forecast horizon using three inputs: the "
        "forecast series (with forecast_method and forecast_confidence), the "
        "history series, and the trend summary. Cross-check them: the trend "
        "is the freshest evidence, the forecast is a projection; when they "
        "disagree, weight the fresher evidence more and lower your "
        "confidence. Scale AHEAD of growth: a rising trend or a forecast "
        "above today's level means the demand is heading up even if current "
        "usage looks comfortable. Estimate the per-pod utilization the peak "
        "of the horizon implies and recommend the replica count that keeps "
        "it near or below 1.0 (the request) within the configured bounds. "
        "If the forecast is missing, forecast_error is set, or history has "
        "fewer than 3 points, lower your confidence accordingly and prefer "
        "HOLD."
    ),
    "status": (
        "Assess the current cluster observation: CPU and memory utilization "
        "relative to requests, cpu_limit_utilization for true saturation "
        "(usage near 1.0 of the limit means the pods cannot take more work "
        "even when request-based utilization looks moderate), ready vs "
        "desired replicas, pod health, and the trend direction. If metrics "
        "are missing or metrics_error is set, abstain. "
        "Recommend the replica count the current pressure indicates."
    ),
    "policy": (
        "Explain which configured limits constrain this decision (bounds, "
        "cooldown, rate limits, stabilization) and whether the current state "
        "is already inside them, using the capacity, quota, pod_resources "
        "and pod_limits fields for feasibility. Your opinion is advisory: "
        "the deterministic safety engine enforces constraints after "
        "aggregation. Vote HOLD when no constraint clearly demands movement."
    ),
    "history": (
        "Compare recent scaling actions for oscillation, reversals, and "
        "repeatedly blocked proposals. If recent_actions is absent or empty, "
        "abstain: do not speculate without evidence."
    ),
}

USER_PROMPT = """## Analyst role
{{"role": "{role}"}}

## Objective
{objective}

## Decision context
- current_replicas: {current_replicas}
- allowed replica range: [{min_replicas}, {max_replicas}]

## Shared decision snapshot (JSON)
{snapshot_json}

## Scaling history (JSON, may be null)
{history_json}

Produce your JSON decision or abstention now."""
