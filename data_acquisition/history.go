// In-memory observation history backing the built-in forecaster
// (Algorithm 2, forecast collection).
//
// The Data Acquisition service records one observation of every
// workload it snapshots, and a background collector keeps sampling
// recently seen workloads between decision cycles, so the forecaster
// sees a denser series than the control cadence alone would produce
// (metrics resolution permitting). Duplicate measurements — the
// metrics API serves a stable value within one scrape window — are
// dropped so they cannot dilute the estimated trend.
//
// History is process-local: it resets when the service restarts, and
// the forecaster degrades to persistence until enough samples exist.
package dataacquisition

import (
	"context"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	dataacpb "github.com/mhkarimi1383/llm-assisted-predictive-autoscaling/protos/dataacquisition"
)

// Collector defaults. The interval only bounds API polling; a sample
// is stored when the measured value actually changes.
const (
	defaultSampleInterval = 10 * time.Second
	defaultRetention      = 15 * time.Minute
	defaultMaxPoints      = 240
	// Keep polling workloads seen this recently, even when no
	// decision cycle has asked for them in the meantime.
	defaultCollectMaxAge = 10 * time.Minute
	// Cap on the history series attached to a snapshot payload.
	maxHistoryPoints = 32
)

// observation is one recorded measurement of a workload.
type observation struct {
	T             int64   // unix seconds
	CPUCores      float64 // total usage across the workload's containers
	MemoryBytes   float64
	ReadyReplicas int32
}

// nearlyIdentical reports whether two observations carry the same
// measurement (same replica count and CPU/memory rounded to the
// metrics API's quantization).
func (a observation) nearlyIdentical(b observation) bool {
	return a.ReadyReplicas == b.ReadyReplicas &&
		math.Abs(a.CPUCores-b.CPUCores) < 1e-6 &&
		math.Abs(a.MemoryBytes-b.MemoryBytes) < 1e-3
}

// historyStore keeps a bounded, per-workload observation series.
type historyStore struct {
	mu        sync.Mutex
	retention time.Duration
	maxPoints int
	perKey    map[string][]observation
	seen      map[string]time.Time
}

func newHistoryStore() *historyStore {
	return &historyStore{
		retention: defaultRetention,
		maxPoints: defaultMaxPoints,
		perKey:    make(map[string][]observation),
		seen:      make(map[string]time.Time),
	}
}

// record appends one observation, dropping stale, duplicate, or
// out-of-order samples and trimming beyond the retention window.
func (s *historyStore) record(namespace, name string, obs observation) {
	if obs.T <= 0 || obs.CPUCores < 0 {
		return
	}
	key := namespace + "/" + name
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[key] = time.Now()

	buf := s.perKey[key]
	if n := len(buf); n > 0 {
		last := buf[n-1]
		if obs.T <= last.T || obs.nearlyIdentical(last) {
			return
		}
	}
	buf = append(buf, obs)

	cutoff := time.Now().Add(-s.retention).Unix()
	i := 0
	for i < len(buf) && buf[i].T < cutoff {
		i++
	}
	buf = buf[i:]
	if len(buf) > s.maxPoints {
		buf = buf[len(buf)-s.maxPoints:]
	}
	s.perKey[key] = buf
}

// series returns a copy of the stored observations for the workload
// within the retention window, oldest first. Nil when nothing (or no
// recent enough data) is recorded.
func (s *historyStore) series(namespace, name string, window time.Duration) []observation {
	key := namespace + "/" + name
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := s.perKey[key]
	if len(buf) == 0 {
		return nil
	}
	cutoff := time.Now().Add(-window).Unix()
	i := 0
	for i < len(buf) && buf[i].T < cutoff {
		i++
	}
	out := make([]observation, len(buf)-i)
	copy(out, buf[i:])
	return out
}

// recentKeys lists workloads observed within maxAge, oldest first.
func (s *historyStore) recentKeys(maxAge time.Duration) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-maxAge)
	type entry struct {
		key  string
		seen time.Time
	}
	entries := make([]entry, 0, len(s.seen))
	for k, t := range s.seen {
		if t.After(cutoff) {
			entries = append(entries, entry{k, t})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seen.Before(entries[j].seen) })
	keys := make([]string, 0, len(entries))
	for _, e := range entries {
		keys = append(keys, e.key)
	}
	return keys
}

// startCollector launches the background sampling loop; it stops
// when ctx is cancelled.
func (s *dataAcquisitionServer) startCollector(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.collectOnce(ctx)
			}
		}
	}()
}

// collectOnce re-observes every recently seen workload. Failures are
// transient by design: the stored history is kept and the next tick
// retries, so a deleted workload simply times out of recentKeys.
func (s *dataAcquisitionServer) collectOnce(ctx context.Context) {
	for _, key := range s.history.recentKeys(defaultCollectMaxAge) {
		ns, name, found := strings.Cut(key, "/")
		if !found {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		obs, err := observeWorkload(cctx, ns, name)
		cancel()
		if err != nil {
			log.Printf("history collector: %s: %v", key, err)
			continue
		}
		s.history.record(ns, name, obs)
	}
}

// observeWorkload measures one workload: deployment readiness plus
// aggregated usage of its pods (always via the metrics API; the
// collector feeds the utilization history the builtin forecaster
// extrapolates).
func observeWorkload(ctx context.Context, namespace, name string) (observation, error) {
	deployment, pods, err := deploymentState(ctx, namespace, name)
	if err != nil {
		return observation{}, err
	}
	usage, err := newMetricsServerProvider().Usage(ctx, namespace, podNamesOf(pods))
	if err != nil {
		return observation{}, err
	}
	return observation{
		T:             time.Now().Unix(),
		CPUCores:      usage.CPUCores,
		MemoryBytes:   usage.MemoryBytes,
		ReadyReplicas: deployment.Status.ReadyReplicas,
	}, nil
}

// downsample thins a series to at most maxPoints entries, keeping the
// first and last samples and an even stride in between.
func downsample(pts []observation, maxPoints int) []observation {
	if len(pts) <= maxPoints {
		return pts
	}
	stride := float64(len(pts)-1) / float64(maxPoints-1)
	out := make([]observation, 0, maxPoints)
	for i := 0; i < maxPoints; i++ {
		out = append(out, pts[int(math.Round(float64(i)*stride))])
	}
	return out
}

// historyPayload converts stored observations into the snapshot's
// history series (downsampled to maxHistoryPoints) and its trend
// summary, with per-pod utilization expressed as a fraction of the
// declared per-pod requests. Nil values when requests are undeclared
// or no sample has at least one ready replica.
func historyPayload(pts []observation, reqCPU, reqMem float64) ([]*dataacpb.HistoryPoint, *dataacpb.TrendSummary) {
	if reqCPU <= 0 || len(pts) == 0 {
		return nil, nil
	}
	usable := make([]observation, 0, len(pts))
	for _, o := range pts {
		if o.ReadyReplicas >= 1 {
			usable = append(usable, o)
		}
	}
	if len(usable) == 0 {
		return nil, nil
	}

	perPodCPU := func(o observation) float64 {
		return (o.CPUCores / float64(o.ReadyReplicas)) / reqCPU
	}
	perPodMem := func(o observation) float64 {
		if reqMem <= 0 {
			return -1
		}
		return (o.MemoryBytes / float64(o.ReadyReplicas)) / reqMem
	}

	history := make([]*dataacpb.HistoryPoint, 0, maxHistoryPoints)
	for _, o := range downsample(usable, maxHistoryPoints) {
		history = append(history, &dataacpb.HistoryPoint{
			Timestamp:     o.T,
			CpuPerPod:     round3(perPodCPU(o)),
			MemPerPod:     round3(perPodMem(o)),
			ReadyReplicas: o.ReadyReplicas,
		})
	}

	trend := &dataacpb.TrendSummary{
		PointCount:    int32(len(usable)),
		WindowSeconds: float64(usable[len(usable)-1].T - usable[0].T),
		CpuPerPodMin:  perPodCPU(usable[0]),
		CpuPerPodMax:  perPodCPU(usable[0]),
	}
	sum, sumT, sumTT, sumTY := 0.0, 0.0, 0.0, 0.0
	t0 := float64(usable[0].T)
	for _, o := range usable {
		minutes := (float64(o.T) - t0) / 60
		cpu := perPodCPU(o)
		if cpu < trend.CpuPerPodMin {
			trend.CpuPerPodMin = cpu
		}
		if cpu > trend.CpuPerPodMax {
			trend.CpuPerPodMax = cpu
		}
		sum += cpu
		sumT += minutes
		sumTT += minutes * minutes
		sumTY += minutes * cpu
	}
	n := float64(len(usable))
	trend.CpuPerPodFirst = perPodCPU(usable[0])
	trend.CpuPerPodLast = perPodCPU(usable[len(usable)-1])
	trend.CpuPerPodAvg = sum / n
	denom := n*sumTT - sumT*sumT
	if denom != 0 && n > 1 {
		trend.CpuSlopePerMin = (n*sumTY - sumT*sum) / denom
	}
	switch {
	case trend.CpuSlopePerMin > trendStableThreshold:
		trend.Direction = "rising"
	case trend.CpuSlopePerMin < -trendStableThreshold:
		trend.Direction = "falling"
	default:
		trend.Direction = "stable"
	}
	return history, trend
}

// trendStableThreshold is the per-minute per-pod utilization change
// (fraction of request) below which the trend reads as stable.
const trendStableThreshold = 0.05

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
