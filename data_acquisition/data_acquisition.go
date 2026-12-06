// Data Acquisition Layer - collects workload predictions and cluster status
//
// GetWorkloadSnapshot implements Algorithm 2: it reads the target
// Deployment, its pods, utilization metrics, and the forecast in
// parallel, validates identity and values, and returns the decision
// snapshot. This layer dials no other gRPC services.
package dataacquisition

import (
	"context"
	"fmt"
	"log"
	"sort"
	"time"

	"google.golang.org/grpc"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	dataacpb "github.com/mhkarimi1383/llm-assisted-predictive-autoscaling/protos/dataacquisition"

	helpers "github.com/mhkarimi1383/llm-assisted-predictive-autoscaling/helpers"
)

// dataAcquisitionServer implements the DataAcquisitionService service
type dataAcquisitionServer struct {
	dataacpb.UnimplementedDataAcquisitionServiceServer
	history *historyStore
}

// Start initializes and starts the Data Acquisition Layer, including
// the background collector that feeds the built-in forecaster's
// observation history.
func Start(ctx context.Context, listenPort int) error {
	server := &dataAcquisitionServer{history: newHistoryStore()}
	server.startCollector(ctx, defaultSampleInterval)
	return helpers.ServeGRPC(ctx, listenPort, "Data Acquisition Layer", func(s *grpc.Server) {
		dataacpb.RegisterDataAcquisitionServiceServer(s, server)
	})
}

// GetWorkloadSnapshot implements the DataAcquisitionService
// .GetWorkloadSnapshot method (Algorithm 2).
func (s *dataAcquisitionServer) GetWorkloadSnapshot(ctx context.Context, req *dataacpb.WorkloadSnapshotRequest) (*dataacpb.WorkloadSnapshot, error) {
	log.Printf("Received GetWorkloadSnapshot request: %s/%s (metrics=%q forecast=%q)",
		req.GetNamespace(), req.GetResourceName(), req.GetMetricsProvider(), req.GetForecastProvider())

	if req.GetNamespace() == "" || req.GetResourceName() == "" {
		return nil, fmt.Errorf("namespace and resource_name are required")
	}

	// Parallel collection (Algorithm 2: bounded, time-aligned
	// observation). Two goroutines: K8s state (deployment + pods) and
	// the forecast provider; metrics depend on the pod list and run
	// after the state read.
	type stateResult struct {
		pods []corev1.Pod
		err  error
	}

	deployment, pods, err := deploymentState(ctx, req.GetNamespace(), req.GetResourceName())
	if err != nil {
		return nil, err
	}

	snapshot := &dataacpb.WorkloadSnapshot{
		Namespace:          req.GetNamespace(),
		ResourceName:       req.GetResourceName(),
		ObservedAt:         time.Now().Unix(),
		ResourceVersion:    deployment.ResourceVersion,
		DesiredReplicas:    derefInt32(deployment.Spec.Replicas),
		ReadyReplicas:      deployment.Status.ReadyReplicas,
		ObservedGeneration: deployment.Generation,
		Pods:               summarizePods(pods),
	}

	// Metrics: usage for the workload's pods, fraction against
	// requests. Failure is recorded in metrics_error, not fatal.
	podNames := podNamesOf(pods)
	metricsErr := s.collectMetrics(ctx, req, deployment, podNames, snapshot)

	// Capacity, quota, and declared pod resources/limits (Algorithm 6
	// inputs). Unavailable pieces stay unknown rather than fatal.
	s.collectCapacity(ctx, snapshot)
	s.collectQuota(ctx, req.GetNamespace(), snapshot)
	snapshot.PodResources = podResourcesOf(deployment)
	snapshot.PodLimits = podLimitsOf(deployment)

	// Record the observation for the built-in forecaster's history,
	// then expose the recent series and its trend to the reasoning
	// engine (both advisory: absence is recorded, not fatal).
	s.recordObservation(req.GetNamespace(), req.GetResourceName(), snapshot)
	s.attachHistory(req.GetNamespace(), req.GetResourceName(), snapshot)

	// Forecast: provider failure is recorded in forecast_error.
	forecastErr := s.collectForecast(ctx, req, snapshot)
	if metricsErr != nil && forecastErr != nil {
		// No observation source succeeded (Algorithm 2: required
		// information failed validation).
		return snapshot, nil
	}

	log.Printf("Snapshot for %s/%s: desired=%d ready=%d cpu=%.2f mem=%.2f forecast_points=%d (metrics_err=%q forecast_err=%q)",
		snapshot.GetNamespace(), snapshot.GetResourceName(),
		snapshot.GetDesiredReplicas(), snapshot.GetReadyReplicas(),
		snapshot.GetCpuUtilization(), snapshot.GetMemoryUtilization(),
		len(snapshot.GetForecast()), snapshot.GetMetricsError(), snapshot.GetForecastError())
	return snapshot, nil
}

// collectMetrics fills cpu/memory utilization and metrics metadata.
// Utilization is the per-pod average, expressed as a fraction of the
// declared per-pod requests (HPA-style), so the value stays
// comparable across replica counts; cpu_limit_utilization adds the
// fraction of the declared limits, which is the saturation signal a
// requests-based utilization cannot show.
func (s *dataAcquisitionServer) collectMetrics(
	ctx context.Context,
	req *dataacpb.WorkloadSnapshotRequest,
	deployment *appsv1.Deployment,
	podNames []string,
	snapshot *dataacpb.WorkloadSnapshot,
) error {
	provider := s.metricsProvider(req)
	snapshot.MetricsProvider = provider.Name()

	usage, err := provider.Usage(ctx, req.GetNamespace(), podNames)
	if err != nil {
		snapshot.MetricsError = err.Error()
		snapshot.CpuUtilization = -1
		snapshot.MemoryUtilization = -1
		snapshot.CpuLimitUtilization = -1
		return err
	}

	reqCPU, reqMem := requestedResources(deployment)
	ready := max(1, snapshot.GetPods().GetReadyPods())
	snapshot.CpuUtilization = perPodFraction(usage.CPUCores, reqCPU, ready)
	snapshot.MemoryUtilization = perPodFraction(usage.MemoryBytes, reqMem, ready)
	limCPU := podLimitsOf(deployment).GetCpuCores()
	snapshot.CpuLimitUtilization = perPodFraction(usage.CPUCores, limCPU, ready)
	if snapshot.GetCpuUtilization() < 0 && snapshot.GetMemoryUtilization() < 0 {
		snapshot.MetricsError = "workload pods declare no resource requests; utilization cannot be computed"
		return fmt.Errorf("%s", snapshot.GetMetricsError())
	}
	return nil
}

// perPodFraction converts aggregate usage into the per-pod average as
// a fraction of the per-pod declared amount; -1 when undeclared.
func perPodFraction(usage, perPod float64, readyReplicas int32) float64 {
	if perPod <= 0 || readyReplicas <= 0 {
		return -1
	}
	return usage / (float64(readyReplicas) * perPod)
}

// recordObservation feeds the snapshot's fresh measurement into the
// built-in forecaster's history store. Raw usage is reconstructed
// from the utilization fraction and the declared requests.
func (s *dataAcquisitionServer) recordObservation(namespace, name string, snapshot *dataacpb.WorkloadSnapshot) {
	if snapshot.GetCpuUtilization() < 0 {
		return
	}
	ready := max(1, snapshot.GetPods().GetReadyPods())
	s.history.record(namespace, name, observation{
		T:             snapshot.GetObservedAt(),
		CPUCores:      snapshot.GetCpuUtilization() * float64(ready) * snapshot.GetPodResources().GetCpuCores(),
		MemoryBytes:   snapshot.GetMemoryUtilization() * float64(ready) * snapshot.GetPodResources().GetMemoryBytes(),
		ReadyReplicas: ready,
	})
}

// attachHistory fills the snapshot's history series and trend summary
// from the observation store (nil when no usable history exists yet).
func (s *dataAcquisitionServer) attachHistory(namespace, name string, snapshot *dataacpb.WorkloadSnapshot) {
	pts := s.history.series(namespace, name, defaultRetention)
	history, trend := historyPayload(pts,
		snapshot.GetPodResources().GetCpuCores(),
		snapshot.GetPodResources().GetMemoryBytes())
	snapshot.History = history
	snapshot.Trend = trend
}

// metricsProvider selects the provider for this request.
func (s *dataAcquisitionServer) metricsProvider(req *dataacpb.WorkloadSnapshotRequest) MetricsProvider {
	if req.GetMetricsProvider() == "prometheus" {
		url := req.GetPrometheusUrl()
		if url == "" {
			url = "http://prometheus.monitoring.svc:9090"
		}
		return newPrometheusProvider(url)
	}
	return newMetricsServerProvider()
}

// collectForecast fills the forecast series and forecast metadata
// (method and confidence when the provider supplies them).
func (s *dataAcquisitionServer) collectForecast(
	ctx context.Context,
	req *dataacpb.WorkloadSnapshotRequest,
	snapshot *dataacpb.WorkloadSnapshot,
) error {
	provider := s.forecastProvider(req)
	snapshot.ForecastProvider = provider.Name()

	result, err := provider.Forecast(ctx, req.GetNamespace(), req.GetResourceName(), req.GetForecastHorizonSeconds())
	if err != nil {
		snapshot.ForecastError = err.Error()
		return err
	}
	snapshot.ForecastMethod = result.Method
	snapshot.ForecastConfidence = result.Confidence
	for _, p := range result.Points {
		snapshot.Forecast = append(snapshot.Forecast, &dataacpb.ForecastPoint{
			Timestamp:       p.Timestamp,
			PredictedCpu:    p.PredictedCPU,
			PredictedMemory: p.PredictedMemory,
			PredictedRps:    p.PredictedRPS,
		})
	}
	return nil
}

// forecastProvider selects the provider for this request. The empty
// name and the deprecated "stub" both select the built-in forecaster.
func (s *dataAcquisitionServer) forecastProvider(req *dataacpb.WorkloadSnapshotRequest) ForecastProvider {
	if req.GetForecastProvider() == "rest" {
		url := req.GetForecastUrl()
		if url == "" {
			snapshotErr := "rest forecast provider selected without forecast_url"
			return &errorForecastProvider{err: fmt.Errorf("%s", snapshotErr)}
		}
		return newRESTForecastProvider(url)
	}
	return newBuiltinForecastProvider(s.history)
}

// errorForecastProvider fails immediately with a fixed error; used
// when the request configuration is incomplete.
type errorForecastProvider struct{ err error }

func (p *errorForecastProvider) Name() string { return "error" }

func (p *errorForecastProvider) Forecast(ctx context.Context, namespace, workload string, horizonSeconds int32) (ForecastResult, error) {
	return ForecastResult{}, p.err
}

// summarizePods builds the pod health summary from the pod list.
func summarizePods(pods *corev1.PodList) *dataacpb.PodStatusSummary {
	summary := &dataacpb.PodStatusSummary{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		summary.TotalPods++
		switch {
		case pod.DeletionTimestamp != nil:
			summary.TerminatingPods++
		case pod.Status.Phase == corev1.PodPending:
			summary.PendingPods++
		case isPodReady(pod):
			summary.ReadyPods++
		}
	}
	return summary
}

func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// collectCapacity fills the eligible node capacity (nil = unknown).
func (s *dataAcquisitionServer) collectCapacity(ctx context.Context, snapshot *dataacpb.WorkloadSnapshot) {
	if cap := clusterCapacity(ctx); cap != nil {
		snapshot.Capacity = cap
	}
}

// collectQuota fills the namespace pods quota (nil = no quota known).
func (s *dataAcquisitionServer) collectQuota(ctx context.Context, namespace string, snapshot *dataacpb.WorkloadSnapshot) {
	if q := namespaceQuota(ctx, namespace); q != nil {
		snapshot.Quota = q
	}
}

func podNamesOf(pods *corev1.PodList) []string {
	names := make([]string, 0, len(pods.Items))
	for i := range pods.Items {
		names = append(names, pods.Items[i].Name)
	}
	sort.Strings(names)
	return names
}
