// Pluggable workload forecast providers (Algorithm 2, forecast
// collection).
//
//   - builtin: extrapolates the workload's own recent utilization
//     history (the service's observation store) with a Holt linear-
//     trend model; no external service required. "stub" is kept as a
//     deprecated alias for the same implementation.
//   - rest: fetches predictions from an external HTTP service.
package dataacquisition

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"time"
)

// ForecastPoint is one predicted-demand sample.
type ForecastPoint struct {
	Timestamp       int64
	PredictedCPU    float64 // fraction of requested CPU; negative = unknown
	PredictedMemory float64
	PredictedRPS    float64 // negative = unknown
}

// ForecastResult carries the predicted series plus the metadata the
// snapshot exposes to the reasoning engine.
type ForecastResult struct {
	Points     []ForecastPoint
	Method     string  // e.g. "holt-trend", "persistence"; "rest" clients set their own
	Confidence float64 // self-assessed quality in [0, 1]; negative = unknown
}

// ForecastProvider produces the demand forecast for the horizon.
type ForecastProvider interface {
	Name() string
	Forecast(ctx context.Context, namespace, workload string, horizonSeconds int32) (ForecastResult, error)
}

// --- builtin provider (Holt linear trend over observed history) ---

// Forecaster tuning. Sampling is coarse (metrics resolution and the
// control cadence), so the smoothing constants are aggressive: recent
// samples dominate the level and the trend reacts within a few
// samples — responsiveness over smoothness, because a missed ramp
// costs replicas.
const (
	holtAlpha = 0.7
	holtBeta  = 0.4
	// Measured usage cannot exceed the CPU limit, so a workload at >=
	// 90% of its per-pod limit is treated as saturated and the sample
	// is censored (right-censoring): the plateau reflects the
	// measurement ceiling, not the true demand, and must not pull the
	// trend down to the ceiling just as capacity runs out.
	censorFractionOfLimit = 0.9
	// Samples required before a trend estimate is trusted.
	minTrendPoints = 3
	// Forecast step and default horizon.
	forecastStepSeconds = 30
	defaultHorizon      = 900
)

type builtinForecastProvider struct {
	store     *historyStore
	retention time.Duration
}

func newBuiltinForecastProvider(store *historyStore) *builtinForecastProvider {
	return &builtinForecastProvider{store: store, retention: defaultRetention}
}

func (p *builtinForecastProvider) Name() string { return "builtin" }

// Forecast projects per-pod CPU demand (fraction of its request)
// forward with Holt's linear method over the recorded history. The
// per-pod normalization keeps the signal independent of the replica
// count, so scaling decisions do not dilute the series they rely on.
func (p *builtinForecastProvider) Forecast(ctx context.Context, namespace, workload string, horizonSeconds int32) (ForecastResult, error) {
	if horizonSeconds <= 0 {
		horizonSeconds = defaultHorizon
	}

	deployment, _, err := deploymentState(ctx, namespace, workload)
	if err != nil {
		return ForecastResult{}, err
	}
	reqCPU, _ := requestedResources(deployment)
	limits := podLimitsOf(deployment)
	if reqCPU <= 0 {
		return ForecastResult{}, fmt.Errorf("workload %s/%s declares no CPU requests; utilization-based forecasting is impossible", namespace, workload)
	}
	censorLevel := math.Inf(1)
	if limits.GetCpuCores() > 0 {
		censorLevel = censorFractionOfLimit * limits.GetCpuCores() / reqCPU
	}

	pts := p.store.series(namespace, workload, p.retention)
	perPod := make([]float64, 0, len(pts))
	for _, o := range pts {
		if o.ReadyReplicas >= 1 {
			perPod = append(perPod, (o.CPUCores/float64(o.ReadyReplicas))/reqCPU)
		}
	}
	return forecastFromSeries(perPod, censorLevel, horizonSeconds, time.Now().Unix())
}

// forecastFromSeries is the pure forecasting core: Holt's linear
// method over the per-pod series, degrading to persistence until
// minTrendPoints samples exist.
func forecastFromSeries(perPod []float64, censorLevel float64, horizonSeconds int32, now int64) (ForecastResult, error) {
	if len(perPod) == 0 {
		return ForecastResult{}, fmt.Errorf("no recorded history yet")
	}

	level, trend, mae, censored := holtFit(perPod, censorLevel)
	method := "holt-trend"
	confidence := forecastConfidence(level, mae, censored, len(perPod))
	if len(perPod) < minTrendPoints {
		// Not enough samples for a trend: hold the last measurement
		// flat and say so through the method and the low confidence.
		method = "persistence"
		trend = 0
		confidence = 0.2
	}

	points := make([]ForecastPoint, 0, int(horizonSeconds)/forecastStepSeconds)
	for offset := int32(forecastStepSeconds); offset <= horizonSeconds; offset += forecastStepSeconds {
		steps := float64(offset) / float64(forecastStepSeconds)
		value := level + trend*steps
		if method == "persistence" {
			value = level
		}
		points = append(points, ForecastPoint{
			Timestamp:       now + int64(offset),
			PredictedCPU:    round3(math.Max(0, value)),
			PredictedMemory: -1,
			PredictedRPS:    -1,
		})
	}
	return ForecastResult{Points: points, Method: method, Confidence: confidence}, nil
}

// holtFit runs Holt's linear method (double exponential smoothing)
// over the series and returns the final level and trend, plus the
// in-sample diagnostics: mean absolute one-step error against the
// raw measurements and the fraction of censored samples.
func holtFit(series []float64, censorLevel float64) (level, trend, mae, censoredFrac float64) {
	level = series[0]
	if len(series) > 1 {
		trend = series[1] - series[0]
	}
	errSum := 0.0
	censored := 0
	for _, x := range series[1:] {
		pred := level + trend
		obs := x
		if censorLevel > 0 && obs >= censorLevel {
			obs = pred
			censored++
		}
		errSum += math.Abs(pred - x)
		prevLevel := level
		level = holtAlpha*obs + (1-holtAlpha)*(level+trend)
		trend = holtBeta*(level-prevLevel) + (1-holtBeta)*trend
	}
	n := float64(len(series) - 1)
	if n > 0 {
		mae = errSum / n
		censoredFrac = float64(censored) / n
	}
	return level, trend, mae, censoredFrac
}

// confidenceDenominator floors the normalization base of the
// tracking-error ratio: an idle-flat series has level ≈ 0, and
// dividing a small error by it would collapse the confidence of an
// otherwise perfect forecast. 0.1 = 10 % of the per-pod request, the
// smallest utilization scale treated as meaningful.
const confidenceDenominator = 0.1

// forecastConfidence condenses the in-sample diagnostics into the
// [0, 0.9] self-assessment exposed with the forecast: tracking error,
// a penalty for censored (saturated) samples whose true demand is
// unknown, and a ramp-up factor until a dozen samples exist.
func forecastConfidence(level, mae, censoredFrac float64, n int) float64 {
	denom := math.Max(level, confidenceDenominator)
	conf := 1 - mae/denom
	if conf < 0 {
		conf = 0
	}
	if conf > 0.9 {
		conf = 0.9
	}
	conf *= 1 - 0.5*censoredFrac
	conf *= math.Min(1, float64(n)/12)
	return round3(conf)
}

// --- REST provider ---

type restForecastProvider struct {
	url    string
	client *http.Client
}

func newRESTForecastProvider(url string) *restForecastProvider {
	return &restForecastProvider{
		url:    url,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (p *restForecastProvider) Name() string { return "rest" }

// Forecast GETs the predictor URL with query parameters and expects a
// JSON body: {"points": [{"timestamp": ..., "predicted_cpu": ...,
// "predicted_memory": ..., "predicted_rps": ...}]}.
func (p *restForecastProvider) Forecast(ctx context.Context, namespace, workload string, horizonSeconds int32) (ForecastResult, error) {
	endpoint := fmt.Sprintf("%s?namespace=%s&workload=%s&horizon=%d",
		p.url, namespace, workload, horizonSeconds)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ForecastResult{}, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return ForecastResult{}, fmt.Errorf("predictor request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ForecastResult{}, fmt.Errorf("predictor returned %d", resp.StatusCode)
	}
	var parsed struct {
		Points []struct {
			Timestamp       int64   `json:"timestamp"`
			PredictedCPU    float64 `json:"predicted_cpu"`
			PredictedMemory float64 `json:"predicted_memory"`
			PredictedRPS    float64 `json:"predicted_rps"`
		} `json:"points"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return ForecastResult{}, fmt.Errorf("failed to decode predictor response: %w", err)
	}
	points := make([]ForecastPoint, 0, len(parsed.Points))
	for _, pt := range parsed.Points {
		points = append(points, ForecastPoint{
			Timestamp:       pt.Timestamp,
			PredictedCPU:    pt.PredictedCPU,
			PredictedMemory: pt.PredictedMemory,
			PredictedRPS:    pt.PredictedRPS,
		})
	}
	return ForecastResult{Points: points, Method: "rest", Confidence: -1}, nil
}
