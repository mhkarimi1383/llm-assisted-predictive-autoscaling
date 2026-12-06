package dataacquisition

import (
	"math"
	"testing"
	"time"
)

func obsAt(t int64, cpu float64, ready int32) observation {
	return observation{T: t, CPUCores: cpu, MemoryBytes: cpu, ReadyReplicas: ready}
}

func TestHistoryStoreRecordAndSeries(t *testing.T) {
	s := newHistoryStore()
	base := time.Now().Add(-5 * time.Minute).Unix()
	s.record("ns", "web", obsAt(base, 1.0, 2))
	s.record("ns", "web", obsAt(base+10, 1.1, 2))
	got := s.series("ns", "web", defaultRetention)
	if len(got) != 2 {
		t.Fatalf("series length = %d, want 2", len(got))
	}
	if got[0].T != base || got[1].T != base+10 {
		t.Fatalf("series out of order: %d, %d", got[0].T, got[1].T)
	}
}

func TestHistoryStoreDedupesAndRejectsStale(t *testing.T) {
	s := newHistoryStore()
	base := time.Now().Add(-5 * time.Minute).Unix()
	s.record("ns", "web", obsAt(base, 1.0, 2))
	// Same measurement repeated (stable scrape window): dropped.
	s.record("ns", "web", obsAt(base+5, 1.0, 2))
	// Out-of-order: dropped.
	s.record("ns", "web", obsAt(base-10, 0.5, 2))
	// Real change: kept.
	s.record("ns", "web", obsAt(base+10, 1.5, 2))
	got := s.series("ns", "web", defaultRetention)
	if len(got) != 2 {
		t.Fatalf("series length = %d, want 2 (duplicate and stale dropped)", len(got))
	}
	if got[1].CPUCores != 1.5 {
		t.Fatalf("last sample cpu = %v, want 1.5", got[1].CPUCores)
	}
}

func TestHistoryStoreKeysAreIsolatedAndExpired(t *testing.T) {
	s := newHistoryStore()
	base := time.Now().Add(-5 * time.Minute).Unix()
	s.record("ns", "web", obsAt(base, 1.0, 2))
	s.record("ns", "other", obsAt(base, 2.0, 4))
	if got := s.series("ns", "web", defaultRetention); len(got) != 1 || got[0].CPUCores != 1.0 {
		t.Fatalf("web series contaminated: %+v", got)
	}
	// A window that ends before the last sample excludes everything.
	if got := s.series("ns", "web", time.Second); len(got) != 0 {
		t.Fatalf("expired series returned %d points, want 0", len(got))
	}
}

func TestHistoryStoreTrimsRetention(t *testing.T) {
	s := newHistoryStore()
	s.retention = time.Minute
	s.maxPoints = 240
	// 300 samples at 12 s spacing: one hour, ending ~12 s ago.
	base := time.Now().Add(-time.Hour).Unix()
	for i := 0; i < 300; i++ {
		s.record("ns", "web", obsAt(base+int64(i)*12, float64(i), 1))
	}
	got := s.series("ns", "web", time.Minute)
	if len(got) == 0 {
		t.Fatal("series empty after trimming")
	}
	if got[len(got)-1].T != base+299*12 {
		t.Fatalf("newest sample lost: %d", got[len(got)-1].T)
	}
	if len(got) >= 300 {
		t.Fatalf("retention trimming did not happen: %d points kept", len(got))
	}
}

func TestDownsampleKeepsEndpointsAndBounds(t *testing.T) {
	pts := make([]observation, 100)
	base := int64(1000)
	for i := range pts {
		pts[i] = obsAt(base+int64(i), float64(i), 1)
	}
	got := downsample(pts, 10)
	if len(got) != 10 {
		t.Fatalf("len = %d, want 10", len(got))
	}
	if got[0].T != base || got[9].T != base+99 {
		t.Fatalf("endpoints not preserved: %d..%d", got[0].T, got[9].T)
	}
	if downsample(pts[:5], 10)[0].T != base {
		t.Fatal("short series must pass through unchanged")
	}
}

// A flat series must produce a flat forecast with a near-zero trend.
func TestHoltFitFlatSeries(t *testing.T) {
	series := []float64{0.5, 0.5, 0.51, 0.5, 0.49, 0.5, 0.5}
	level, trend, mae, censored := holtFit(series, math.Inf(1))
	if math.Abs(trend) > 0.02 {
		t.Fatalf("flat series produced trend %v", trend)
	}
	if math.Abs(level-0.5) > 0.05 {
		t.Fatalf("level %v drifted from 0.5", level)
	}
	if censored != 0 {
		t.Fatalf("censored = %v on an unsaturated series", censored)
	}
	if mae > 0.05 {
		t.Fatalf("mae %v too high for a flat series", mae)
	}
}

// A ramping series must extrapolate beyond the last observation: the
// miss that started the whipsaw incident.
func TestHoltFitRampExtrapolatesGrowth(t *testing.T) {
	// Per-pod demand climbing ~0.15/sample (a spike ramp sampled at
	// metrics resolution).
	series := []float64{0.4, 0.55, 0.7, 0.85, 1.0, 1.15, 1.3}
	level, trend, _, _ := holtFit(series, math.Inf(1))
	projected := level + trend*4 // four steps (~2 min at 30 s) ahead
	if projected <= series[len(series)-1]+0.2 {
		t.Fatalf("ramp not extrapolated: level=%v trend=%v projected=%v", level, trend, projected)
	}
}

// At saturation the measured usage plateaus at the limit; censoring
// must keep the upward trend instead of collapsing it to the ceiling.
func TestHoltFitCensoringPreservesRampThroughSaturation(t *testing.T) {
	limitFrac := 3.0 // burn-style limit = 3x request
	censorLevel := censorFractionOfLimit * limitFrac
	ramp := []float64{0.5, 1.0, 1.5, 2.0, 2.5, 2.75, 2.85, 2.9, 2.9, 2.9, 2.9}
	_, trendCensored, _, censoredFrac := holtFit(ramp, censorLevel)
	_, trendRaw, _, _ := holtFit(ramp, math.Inf(1))
	if censoredFrac <= 0 {
		t.Fatal("saturation plateau was not detected as censored")
	}
	if trendCensored <= trendRaw {
		t.Fatalf("censoring did not preserve the trend: censored=%v raw=%v", trendCensored, trendRaw)
	}
	if trendCensored < 0.05 {
		t.Fatalf("censored trend %v collapsed despite pre-saturation ramp", trendCensored)
	}
}

func TestForecastCorePersistenceColdStart(t *testing.T) {
	// A single sample: no trend can exist, so the forecast must be the
	// persistence fallback — flat, labeled, and low-confidence.
	res, err := forecastFromSeries([]float64{0.5}, math.Inf(1), 300, 1_000_000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Method != "persistence" {
		t.Fatalf("method = %q, want persistence", res.Method)
	}
	if res.Confidence > 0.3 {
		t.Fatalf("cold-start confidence = %v, want low", res.Confidence)
	}
	if len(res.Points) != 10 {
		t.Fatalf("points = %d, want 10 for a 300 s horizon", len(res.Points))
	}
	for _, p := range res.Points {
		if p.PredictedCPU != 0.5 {
			t.Fatalf("persistence point drifted: %v", p.PredictedCPU)
		}
	}
	// No history at all: explicit error, not a fake forecast.
	if _, err := forecastFromSeries(nil, math.Inf(1), 300, 1_000_000); err == nil {
		t.Fatal("expected an error with no recorded history")
	}
}

func TestForecastCoreRampExtrapolates(t *testing.T) {
	ramp := []float64{0.4, 0.55, 0.7, 0.85, 1.0, 1.15, 1.3}
	res, err := forecastFromSeries(ramp, math.Inf(1), 300, 1_000_000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Method != "holt-trend" {
		t.Fatalf("method = %q, want holt-trend", res.Method)
	}
	first := res.Points[0].PredictedCPU
	last := res.Points[len(res.Points)-1].PredictedCPU
	if first <= ramp[len(ramp)-1] {
		t.Fatalf("first point %v does not exceed last observation %v", first, ramp[len(ramp)-1])
	}
	if last <= first {
		t.Fatalf("ramp forecast not increasing: first=%v last=%v", first, last)
	}
	if res.Confidence < 0.3 {
		t.Fatalf("clean ramp confidence = %v, suspiciously low", res.Confidence)
	}
}

func TestForecastConfidenceBounds(t *testing.T) {
	if c := forecastConfidence(1.0, 0.0, 0, 100); c <= 0.8 {
		t.Fatalf("perfect tracking confidence = %v, want high", c)
	}
	if c := forecastConfidence(1.0, 1.0, 0, 100); c != 0 {
		t.Fatalf("error equal to level should floor confidence, got %v", c)
	}
	if c := forecastConfidence(1.0, 0.1, 1.0, 100); c > 0.5 {
		t.Fatalf("fully censored series kept confidence %v", c)
	}
	if c := forecastConfidence(1.0, 0.0, 0, 2); c > 0.25 {
		t.Fatalf("cold-start confidence %v not penalized", c)
	}
	// An idle-flat series (level ~ 0, error ~ 0) is a *correct*
	// forecast: the denominator floor must keep its confidence high
	// instead of collapsing to 0 (found in the live smoke test).
	if c := forecastConfidence(1e-9, 1e-4, 0, 100); c < 0.8 {
		t.Fatalf("idle-flat forecast confidence = %v, want high", c)
	}
}

func TestHistoryPayloadTrendAndSeries(t *testing.T) {
	reqCPU, reqMem := 0.5, 0.125
	base := int64(1_000_000)
	// 2 replicas; per-pod CPU climbs 0.5 -> 1.25 of request over 3 min.
	pts := []observation{
		{CPUCores: 0.5, MemoryBytes: 0.25, ReadyReplicas: 2, T: base},
		{CPUCores: 0.75, MemoryBytes: 0.25, ReadyReplicas: 2, T: base + 60},
		{CPUCores: 1.0, MemoryBytes: 0.25, ReadyReplicas: 2, T: base + 120},
		{CPUCores: 1.25, MemoryBytes: 0.25, ReadyReplicas: 2, T: base + 180},
	}
	history, trend := historyPayload(pts, reqCPU, reqMem)
	if history == nil || trend == nil {
		t.Fatal("payload nil for a valid series")
	}
	if len(history) != 4 {
		t.Fatalf("history len = %d, want 4", len(history))
	}
	if history[0].CpuPerPod != 0.5 || history[3].CpuPerPod != 1.25 {
		t.Fatalf("per-pod fractions wrong: %v .. %v", history[0].CpuPerPod, history[3].CpuPerPod)
	}
	if history[0].MemPerPod != 1.0 {
		t.Fatalf("mem per pod = %v, want 1.0", history[0].MemPerPod)
	}
	if trend.Direction != "rising" {
		t.Fatalf("direction = %q, want rising", trend.Direction)
	}
	if math.Abs(trend.CpuSlopePerMin-0.25) > 0.01 {
		t.Fatalf("slope = %v, want ~0.25/min", trend.CpuSlopePerMin)
	}
	if trend.CpuPerPodMin != 0.5 || trend.CpuPerPodMax != 1.25 {
		t.Fatalf("min/max wrong: %v/%v", trend.CpuPerPodMin, trend.CpuPerPodMax)
	}
}

func TestHistoryPayloadStableDirection(t *testing.T) {
	base := int64(2_000_000)
	pts := []observation{
		{CPUCores: 0.5, ReadyReplicas: 2, T: base},
		{CPUCores: 0.505, ReadyReplicas: 2, T: base + 60},
		{CPUCores: 0.5, ReadyReplicas: 2, T: base + 120},
		{CPUCores: 0.502, ReadyReplicas: 2, T: base + 180},
	}
	_, trend := historyPayload(pts, 0.5, 0.125)
	if trend.Direction != "stable" {
		t.Fatalf("direction = %q, want stable (slope %v)", trend.Direction, trend.CpuSlopePerMin)
	}
}

func TestHistoryPayloadNeedsRequests(t *testing.T) {
	pts := []observation{obsAt(1000, 1.0, 2), obsAt(1060, 1.0, 2)}
	if h, tr := historyPayload(pts, 0, 0); h != nil || tr != nil {
		t.Fatal("payload must be nil without declared requests")
	}
}
