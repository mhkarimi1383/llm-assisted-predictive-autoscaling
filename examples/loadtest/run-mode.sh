#!/usr/bin/env bash
# run-mode.sh <mode> — run one experiment with the default saturating trace
# (16 min: wobble 12–68 rps, spike at t=480–600, decay) and collect artifacts
# into docs/eval/data/<mode>/.
#
# Modes: fixed | hpa | llm-mock | llm | llm-hold (ablation: default hold tie-break)
set -euo pipefail
MODE="${1:?mode: fixed|hpa|llm-mock|llm}"
# Defaults match docs/en/EVALUATION.md; override via env, e.g. the original
# baseline trace: SCHEDULE="0:10,120:40,300:40,540:10" DURATION=720
SCHEDULE="${SCHEDULE:-0:12,120:50,240:50,300:44,360:56,420:48,480:68,600:22,720:12,960:12}"
DURATION="${DURATION:-960}"
PEAK_START="${PEAK_START:-480}"
PEAK_END="${PEAK_END:-600}"
OUTDIR="${OUTDIR:-docs/eval/data}"
mkdir -p "$OUTDIR/$MODE"
# Absolute from here on: the loadgen step cds elsewhere, and relative
# paths (or $OLDPWD arithmetic) would silently misplace its outputs.
DATA="$(cd "$OUTDIR/$MODE" && pwd)"
if [ -n "${SCHEDULE_FILE:-}" ]; then
  # Prepared-trace mode (docs/eval/traceprep.py): the file carries the
  # schedule, the duration, and provenance metadata; it is also the
  # per-mode trace.json artifact for the analysis tools.
  DURATION="$(python3 -c "import json;print(int(json.load(open('$SCHEDULE_FILE')).get('duration',960)))")"
  SCHEDULE="$(python3 -c "import json;print(','.join('%g:%g' % tuple(p) for p in json.load(open('$SCHEDULE_FILE'))['schedule']))")"
  cp "$SCHEDULE_FILE" "$DATA/trace.json"
else
  # dump the exact trace for the chart/analysis tools
  python3 - "$DATA/trace.json" "$SCHEDULE" "$DURATION" <<'PY' 2>/dev/null || true
import json, sys
pairs = [[float(x) for x in p.split(":")] for p in sys.argv[2].split(",")]
json.dump({"schedule": pairs, "duration": float(sys.argv[3])}, open(sys.argv[1], "w"))
PY
fi

echo "== [$MODE] resetting state"
kubectl -n default delete hpa burn-hpa >/dev/null 2>&1 || true
kubectl -n default delete llmautoscaler burn-llmas >/dev/null 2>&1 || true
# Recreate the workload so pods, pods-final.json, and the startup-time
# metric describe only this run.
kubectl -n default delete deploy burn --ignore-not-found >/dev/null
kubectl -n default apply -f examples/loadtest/burn.yaml >/dev/null
kubectl -n default rollout status deploy/burn --timeout=120s >/dev/null
sleep 45   # let metrics state settle and CPU go idle

echo "== [$MODE] applying autoscaler"
case "$MODE" in
  fixed)    : ;;
  hpa)      kubectl -n default apply -f examples/loadtest/hpa.yaml ;;
  llm-mock) sed 's/endpoint: "https:\/\/api.z.ai\/api\/paas\/v4"/endpoint: "mock:\/\/"/; s/name: zai-key/name: zai-key/' examples/loadtest/llmas-zai.yaml | kubectl apply -f - ;;
  llm)      kubectl -n default apply -f examples/loadtest/llmas-zai.yaml ;;
  llm-hold) sed '/tieBreak: status/d' examples/loadtest/llmas-zai.yaml | kubectl apply -f - ;;
  *) echo "unknown mode $MODE"; exit 1 ;;
esac
if [ "$MODE" != "fixed" ]; then sleep 20; fi

echo "== [$MODE] starting sampler"
SAMPLE_SECONDS=$((DURATION + 240)) bash examples/loadtest/sample.sh "$MODE" "$DATA/samples.csv" &
SAMPLE_PID=$!

echo "== [$MODE] starting load ($DURATION s)"
CGO_ENABLED=0 go build -buildvcs=false -o /tmp/loadgen examples/loadtest/loadgen/main.go
NODEIP=$(kubectl get node -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
(cd /tmp && ./loadgen -url "http://$NODEIP:30080/burn" \
  -schedule "$SCHEDULE" -duration "$DURATION" -workers 128 -timeout 15s \
  -peak-start "$PEAK_START" -peak-end "$PEAK_END" \
  -out "$DATA/persecond.jsonl" -summary "$DATA/summary.json")

wait $SAMPLE_PID 2>/dev/null || true

echo "== [$MODE] collecting artifacts"
# pod list with creation/ready timestamps → Pod Startup Time (rubric #5)
kubectl -n default get pods -l app=burn -o json > "$DATA/pods-final.json" 2>/dev/null || true
# scale events → exact scaling reaction times
kubectl -n default get events --field-selector involvedObject.kind=Deployment --sort-by=.lastTimestamp -o json > "$DATA/events-final.json" 2>/dev/null || true
kubectl -n default get deploy burn -o json > "$DATA/deploy-final.json" 2>/dev/null || true
if kubectl -n default get llmautoscaler burn-llmas >/dev/null 2>&1; then
  kubectl -n default get llmautoscaler burn-llmas -o json > "$DATA/llmas-final.json"
  kubectl -n llm-autoscaler-system logs deployment/operator --tail=200 > "$DATA/operator.log" 2>/dev/null || true
fi
kubectl -n default get hpa -o yaml > "$DATA/hpa-final.yaml" 2>/dev/null || true

echo "== [$MODE] done → $DATA/"
cat "$DATA/summary.json"
