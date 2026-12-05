package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/model"
	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Compile-time checks: both implementations must satisfy Observer.
var (
	_ Observer = noopObserver{}
	_ Observer = (*PrometheusObserver)(nil)
)

func TestNoopObserver(t *testing.T) {
	var observer Observer = noopObserver{}
	observer.ObserveAllocationStart(model.PoolFull)
	observer.ObserveAllocationResult(model.PoolFull, model.BackendARC, "success", time.Second)
	observer.ObserveLaunchLatency(model.PoolFull, model.BackendARC, "cold", time.Second)
	observer.ObserveRegistrationLatency(model.PoolFull, model.BackendARC, time.Second)
	observer.ObserveFinalization(model.PoolFull, model.BackendARC, "completed", time.Second)
	observer.ObserveCancellation(model.PoolFull, model.BackendARC, "success", time.Second)
	observer.ObserveActiveAllocations(nil)
	observer.ObserveActiveAllocations([]model.AllocationStatus{{Pool: model.PoolFull, State: model.StateReady}})
	observer.ObserveCapacity(model.BrokerConfig{}, nil)
	observer.ObserveBackendCircuitState(nil)
	observer.ObserveBackendCircuitTransition(model.PoolFull, model.BackendARC, circuitStateClosed, circuitStateOpen, "timeout")
	observer.ObserveBackendAdmissionRejected(model.PoolFull, model.BackendARC, "circuit-open")
	observer.ObserveBackendProbe(model.PoolFull, model.BackendARC, "success")
	observer.ObserveTierState(nil)
	observer.ObserveTierFallback(model.PoolFull, "deprioritize", "approaching")
	observer.ObserveTierBlocked(model.PoolFull, model.BackendARC, "exceeded")
	observer.ObserveLiveCapacityState(nil)
	observer.ObserveLiveCapacityDecision(model.PoolFull, model.BackendARC, "provider-full", 0)
	observer.ObserveBudgetBlocked(model.PoolFull, model.BackendARC, "daily")
	observer.ObserveBudgetUsage(model.PoolFull, model.BackendARC, 1, 2, 3, 4)
	observer.ObserveBackendCosts(nil)
	observer.ObserveBackendCosts([]backendCostSnapshot{{
		Pool: model.PoolFull, Backend: model.BackendARC, CostClass: 10, UnitCost: 10,
	}})
	observer.ObserveEstimatedCost(model.PoolFull, model.BackendARC, 10)
	observer.ObserveEstimatedCost(model.PoolFull, model.BackendARC, 0)
	observer.ObserveEstimatedCost(model.PoolFull, model.BackendARC, math.NaN())
	observer.ObserveQualitySelection(model.PoolFull, model.BackendARC, "higher-score", 0.5)
	observer.ObserveQualityScore(model.PoolFull, model.BackendARC, 0.5, 1, time.Second, 0, 1)
	observer.ObserveAllocationReaped(model.PoolFull, model.BackendARC, "expired")
	observer.ObserveAllocationExpired(model.PoolFull, model.BackendARC, "unregistered")
	observer.ObserveOrphanCleanup(model.PoolFull, model.BackendARC, orphanActionExpired)
	observer.ObserveLabelGarbage(model.PoolFull, model.BackendARC, labelGarbageReclaimed)
	observer.ObserveStaleRunnerLabels(nil)
	observer.ObserveIdleRunners(nil)
	observer.ObserveIdleRunners([]idleRunnerSnapshot{{
		Pool: model.PoolFull, Backend: model.BackendARC, Count: 1, OldestSeconds: 30,
	}})
	observer.ObserveProcessLocalStateLoss(store.TypeMemory)
	observer.ObserveRestartOrphans(model.BackendARC, orphanReasonCapacityGap, 1)
}

func TestPrometheusObserverIdleRunners(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveIdleRunners([]idleRunnerSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, Count: 2, OldestSeconds: 90},
		{Pool: model.PoolLite, Backend: model.BackendKubernetes, Count: 1, OldestSeconds: 10},
		{Pool: model.PoolFull, Backend: model.BackendGCE, Count: 0, OldestSeconds: 5},
	})
	requireFloat(t, obs.idleAllocatedRunners.WithLabelValues("full", "arc"), 2)
	requireFloat(t, obs.idleAllocatedOldestSeconds.WithLabelValues("full", "arc"), 90)
	compareRegistered(t, reg, obs.idleAllocatedRunners, "uecb_idle_allocated_runners", expectFamily(
		"uecb_idle_allocated_runners",
		"Allocated runners that are online and not running a job. They still count toward maxRunners and crossPoolMaxRunners until the idle TTL reaps them.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 2},
		metricSeries{`backend="kubernetes",pool="lite"`, 1},
	))
	compareRegistered(t, reg, obs.idleAllocatedOldestSeconds, "uecb_idle_allocated_runner_oldest_seconds", expectFamily(
		"uecb_idle_allocated_runner_oldest_seconds",
		"Age in seconds of the oldest allocated runner that is online and not running a job, by pool and backend.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 90},
		metricSeries{`backend="kubernetes",pool="lite"`, 10},
	))

	obs.ObserveIdleRunners(nil)
	if n := testutil.CollectAndCount(obs.idleAllocatedRunners); n != 0 {
		t.Fatalf("idle runner gauge reset left %d series", n)
	}
	if n := testutil.CollectAndCount(obs.idleAllocatedOldestSeconds); n != 0 {
		t.Fatalf("idle age gauge reset left %d series", n)
	}
}

func TestPrometheusObserverRegister(t *testing.T) {
	reg := prometheus.NewRegistry()
	obs := NewPrometheusObserver(reg)
	if obs == nil {
		t.Fatal("NewPrometheusObserver returned nil")
	}
	if err := obs.Register(reg); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	err := obs.Register(reg)
	if !isAlreadyRegistered(err) {
		t.Fatalf("second Register = %v, want AlreadyRegisteredError", err)
	}

	other := NewPrometheusObserver(reg)
	err = other.Register(reg)
	if !isAlreadyRegistered(err) {
		t.Fatalf("second observer Register = %v, want AlreadyRegisteredError", err)
	}
}

func TestPrometheusObserverRegisterNilUsesDefaultRegisterer(t *testing.T) {
	reg := prometheus.NewRegistry()
	previousRegisterer := prometheus.DefaultRegisterer
	previousGatherer := prometheus.DefaultGatherer
	prometheus.DefaultRegisterer = reg
	prometheus.DefaultGatherer = reg
	t.Cleanup(func() {
		prometheus.DefaultRegisterer = previousRegisterer
		prometheus.DefaultGatherer = previousGatherer
	})

	obs := NewPrometheusObserver(nil)
	if err := obs.Register(nil); err != nil {
		t.Fatalf("Register(nil): %v", err)
	}
	if err := obs.Register(nil); !isAlreadyRegistered(err) {
		t.Fatalf("second Register(nil) = %v, want AlreadyRegisteredError", err)
	}
}

func TestPrometheusObserverAllocationMetrics(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	latency := 500 * time.Millisecond

	obs.ObserveAllocationStart(model.PoolFull)
	obs.ObserveAllocationStart(model.PoolFull)
	obs.ObserveAllocationStart(model.PoolLite)
	requireFloat(t, obs.queueDepth.WithLabelValues("full", "reserved"), 2)
	requireFloat(t, obs.queueDepth.WithLabelValues("lite", "reserved"), 1)

	obs.ObserveAllocationResult(model.PoolFull, model.BackendARC, "success", latency)
	obs.ObserveAllocationResult(model.PoolFull, model.BackendARC, "success", latency)
	obs.ObserveAllocationResult(model.PoolFull, model.BackendARC, "error", latency)
	requireFloat(t, obs.allocations.WithLabelValues("full", "arc", "success"), 2)
	requireFloat(t, obs.allocations.WithLabelValues("full", "arc", "error"), 1)
	compareRegistered(t, reg, obs.allocations, "uecb_allocations_total", expectFamily(
		"uecb_allocations_total",
		"Allocation attempts by pool, backend, and result.",
		"counter",
		metricSeries{`backend="arc",pool="full",result="error"`, 1},
		metricSeries{`backend="arc",pool="full",result="success"`, 2},
	))
	compareRegistered(t, reg, obs.allocationLatency, "uecb_allocation_latency_seconds", expectHistogram(
		"uecb_allocation_latency_seconds",
		"End-to-end allocation latency from broker admission through backend provisioning.",
		histPoint{`backend="arc",pool="full",result="success"`, []float64{0.5, 0.5}},
		histPoint{`backend="arc",pool="full",result="error"`, []float64{0.5}},
	))

	obs.ObserveLaunchLatency(model.PoolFull, model.BackendARC, "cold", latency)
	obs.ObserveLaunchLatency(model.PoolLite, model.BackendLambda, "warm", latency)
	compareRegistered(t, reg, obs.launchLatency, "uecb_launch_latency_seconds", expectHistogram(
		"uecb_launch_latency_seconds",
		"Backend launch latency for a selected ephemeral runner.",
		histPoint{`backend="arc",launch_mode="cold",pool="full"`, []float64{0.5}},
		histPoint{`backend="lambda",launch_mode="warm",pool="lite"`, []float64{0.5}},
	))

	obs.ObserveRegistrationLatency(model.PoolFull, model.BackendARC, latency)
	compareRegistered(t, reg, obs.registrationLatency, "uecb_registration_latency_seconds", expectHistogram(
		"uecb_registration_latency_seconds",
		"Observed latency until a provisioned runner registration response is available to the broker.",
		histPoint{`backend="arc",pool="full"`, []float64{0.5}},
	))

	obs.ObserveFinalization(model.PoolFull, model.BackendARC, "completed", latency)
	obs.ObserveFinalization(model.PoolFull, model.BackendARC, "", latency)
	requireFloat(t, obs.finalizations.WithLabelValues("full", "arc", "completed"), 1)
	requireFloat(t, obs.finalizations.WithLabelValues("full", "arc", "unknown"), 1)
	compareRegistered(t, reg, obs.finalizations, "uecb_finalizations_total", expectFamily(
		"uecb_finalizations_total",
		"Allocation finalize callbacks by pool, backend, and result (completed, failed, error).",
		"counter",
		metricSeries{`backend="arc",pool="full",result="completed"`, 1},
		metricSeries{`backend="arc",pool="full",result="unknown"`, 1},
	))
	compareRegistered(t, reg, obs.finalizationLatency, "uecb_finalization_latency_seconds", expectHistogram(
		"uecb_finalization_latency_seconds",
		"Latency of allocation finalize (complete/fail) callbacks.",
		histPoint{`backend="arc",pool="full",result="completed"`, []float64{0.5}},
		histPoint{`backend="arc",pool="full",result="unknown"`, []float64{0.5}},
	))

	obs.ObserveCancellation(model.PoolFull, model.BackendARC, "success", latency)
	obs.ObserveCancellation(model.PoolLite, model.BackendLambda, "", latency)
	requireFloat(t, obs.cancellations.WithLabelValues("full", "arc", "success"), 1)
	requireFloat(t, obs.cancellations.WithLabelValues("lite", "lambda", "unknown"), 1)
	compareRegistered(t, reg, obs.cancellations, "uecb_cancellations_total", expectFamily(
		"uecb_cancellations_total",
		"Allocation cancel requests by pool, backend, and result.",
		"counter",
		metricSeries{`backend="arc",pool="full",result="success"`, 1},
		metricSeries{`backend="lambda",pool="lite",result="unknown"`, 1},
	))
	compareRegistered(t, reg, obs.cancellationLatency, "uecb_cancellation_latency_seconds", expectHistogram(
		"uecb_cancellation_latency_seconds",
		"Latency of allocation cancel requests.",
		histPoint{`backend="arc",pool="full",result="success"`, []float64{0.5}},
		histPoint{`backend="lambda",pool="lite",result="unknown"`, []float64{0.5}},
	))

	obs.ObserveAllocationExpired(model.PoolFull, model.BackendARC, "unregistered")
	obs.ObserveAllocationExpired(model.PoolFull, model.BackendARC, "job_timeout")
	obs.ObserveAllocationExpired(model.PoolFull, model.BackendARC, "job_timeout")
	obs.ObserveAllocationExpired(model.PoolLite, model.BackendLambda, "")
	requireFloat(t, obs.allocationExpired.WithLabelValues("arc", "full", "job_timeout"), 2)
	requireFloat(t, obs.allocationExpired.WithLabelValues("lambda", "lite", "unknown"), 1)
	compareRegistered(t, reg, obs.allocationExpired, "uecb_allocation_expired_total", expectFamily(
		"uecb_allocation_expired_total",
		"Total allocations that expired, by backend, pool, and reason (unregistered, unclaimed, idle, job_timeout, quarantine_ttl_elapsed).",
		"counter",
		metricSeries{`backend="arc",pool="full",reason="job_timeout"`, 2},
		metricSeries{`backend="arc",pool="full",reason="unregistered"`, 1},
		metricSeries{`backend="lambda",pool="lite",reason="unknown"`, 1},
	))

	obs.ObserveActiveAllocations([]model.AllocationStatus{
		{Pool: model.PoolFull, State: model.StateReady},
		{Pool: model.PoolFull, State: model.StateReady},
		{Pool: model.PoolLite, State: model.StatePending},
	})
	compareRegistered(t, reg, obs.queueDepth, "uecb_queue_depth", expectFamily(
		"uecb_queue_depth",
		"Current allocation count by state.",
		"gauge",
		metricSeries{`pool="full",state="ready"`, 2},
		metricSeries{`pool="lite",state="pending"`, 1},
	))
	requireFloat(t, obs.queueDepth.WithLabelValues("full", "ready"), 2)

	obs.ObserveActiveAllocations([]model.AllocationStatus{
		{Pool: model.PoolFull, State: model.StateReserved},
	})
	compareRegistered(t, reg, obs.queueDepth, "uecb_queue_depth", expectFamily(
		"uecb_queue_depth",
		"Current allocation count by state.",
		"gauge",
		metricSeries{`pool="full",state="reserved"`, 1},
	))
}

func TestPrometheusObserverPoolRoutingMode(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	cfg := model.BrokerConfig{Pools: []model.PoolConfig{
		{Name: model.PoolLite},
		{Name: model.PoolFull, RoutingMode: model.RoutingPercentage},
	}}
	obs.ObserveCapacity(cfg, nil)
	const metric = "uecb_pool_routing_mode"
	const help = "Configured routing mode for a pool. A value of 1 marks the active mode."
	compareRegistered(t, reg, obs.poolRoutingMode, metric, expectFamily(metric, help, "gauge",
		metricSeries{`mode="overflow",pool="lite"`, 1},
		metricSeries{`mode="percentage",pool="full"`, 1},
	))

	cfg.Pools = []model.PoolConfig{{Name: model.PoolFull, RoutingMode: model.RoutingRoundRobin}}
	obs.ObserveCapacity(cfg, nil)
	compareRegistered(t, reg, obs.poolRoutingMode, metric, expectFamily(metric, help, "gauge",
		metricSeries{`mode="round-robin",pool="full"`, 1},
	))
}

func TestPrometheusObserverCapacityResetsMissingSeries(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveCapacity(model.BrokerConfig{Pools: []model.PoolConfig{
		{
			Name: model.PoolFull,
			Backends: map[model.BackendName]model.BackendConfig{
				model.BackendARC:    {Enabled: true, MaxRunners: 4},
				model.BackendLambda: {Enabled: true, MaxRunners: 2},
				model.BackendGCE:    {Enabled: false, MaxRunners: 4},
				model.BackendEC2:    {Enabled: true, MaxRunners: 0},
			},
		},
		{
			Name: model.PoolLite,
			Backends: map[model.BackendName]model.BackendConfig{
				model.BackendARC: {Enabled: true, MaxRunners: 4},
			},
		},
	}}, []model.AllocationStatus{
		{Pool: model.PoolFull, SelectedBackend: model.BackendARC, State: model.StateReady},
		{Pool: model.PoolFull, SelectedBackend: model.BackendARC, State: model.StateReserved},
		{Pool: model.PoolFull, SelectedBackend: model.BackendARC, State: model.StatePending},
		{Pool: model.PoolFull, SelectedBackend: model.BackendARC, State: model.StateWarm},
		{Pool: model.PoolFull, SelectedBackend: model.BackendLambda, State: model.StateReady},
		{Pool: model.PoolFull, SelectedBackend: model.BackendGCE, State: model.StateReady},
		{Pool: model.PoolLite, SelectedBackend: model.BackendARC, State: model.StateReady},
		{Pool: model.PoolLite, SelectedBackend: model.BackendARC, State: model.StateCompleted},
	})
	requireFloat(t, obs.capacityUtilization.WithLabelValues("full", "arc"), 0.5)
	requireFloat(t, obs.capacityUtilization.WithLabelValues("full", "lambda"), 0.5)
	requireFloat(t, obs.capacityUtilization.WithLabelValues("lite", "arc"), 0.25)
	compareRegistered(t, reg, obs.capacityUtilization, "uecb_capacity_utilization_ratio", expectFamily(
		"uecb_capacity_utilization_ratio",
		"Active allocations divided by configured backend capacity.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 0.5},
		metricSeries{`backend="lambda",pool="full"`, 0.5},
		metricSeries{`backend="arc",pool="lite"`, 0.25},
	))

	obs.ObserveCapacity(model.BrokerConfig{Pools: []model.PoolConfig{
		{
			Name: model.PoolLite,
			Backends: map[model.BackendName]model.BackendConfig{
				model.BackendLambda: {Enabled: true, MaxRunners: 4},
			},
		},
	}}, []model.AllocationStatus{
		{Pool: model.PoolLite, SelectedBackend: model.BackendLambda, State: model.StateReserved},
	})
	requireFloat(t, obs.capacityUtilization.WithLabelValues("lite", "lambda"), 0.25)
	compareRegistered(t, reg, obs.capacityUtilization, "uecb_capacity_utilization_ratio", expectFamily(
		"uecb_capacity_utilization_ratio",
		"Active allocations divided by configured backend capacity.",
		"gauge",
		metricSeries{`backend="lambda",pool="lite"`, 0.25},
	))
}

func TestPrometheusObserverCircuitMetrics(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveBackendCircuitState([]backendCircuitSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, State: circuitStateOpen},
		{Pool: model.PoolLite, Backend: model.BackendLambda, State: circuitStateHalfOpen},
	})
	requireFloat(t, obs.circuitState.WithLabelValues("full", "arc", circuitStateOpen), 1)
	requireFloat(t, obs.circuitState.WithLabelValues("full", "arc", circuitStateClosed), 0)
	requireFloat(t, obs.circuitState.WithLabelValues("lite", "lambda", circuitStateHalfOpen), 1)
	compareRegistered(t, reg, obs.circuitState, "uecb_backend_circuit_state", expectFamily(
		"uecb_backend_circuit_state",
		"Runtime backend circuit state. A value of 1 marks the active state for a pool/backend.",
		"gauge",
		append(
			circuitSeries(model.PoolFull, model.BackendARC, circuitStateOpen),
			circuitSeries(model.PoolLite, model.BackendLambda, circuitStateHalfOpen)...,
		)...,
	))

	obs.ObserveBackendCircuitState([]backendCircuitSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, State: circuitStateClosed},
	})
	requireFloat(t, obs.circuitState.WithLabelValues("full", "arc", circuitStateClosed), 1)
	compareRegistered(t, reg, obs.circuitState, "uecb_backend_circuit_state", expectFamily(
		"uecb_backend_circuit_state",
		"Runtime backend circuit state. A value of 1 marks the active state for a pool/backend.",
		"gauge",
		circuitSeries(model.PoolFull, model.BackendARC, circuitStateClosed)...,
	))

	obs.ObserveBackendCircuitTransition(model.PoolFull, model.BackendARC, circuitStateClosed, circuitStateOpen, "timeout")
	obs.ObserveBackendCircuitTransition(model.PoolFull, model.BackendARC, circuitStateClosed, circuitStateOpen, "timeout")
	requireFloat(t, obs.circuitTransitions.WithLabelValues("full", "arc", circuitStateClosed, circuitStateOpen, "timeout"), 2)
	compareRegistered(t, reg, obs.circuitTransitions, "uecb_backend_circuit_transitions_total", expectFamily(
		"uecb_backend_circuit_transitions_total",
		"Runtime backend circuit transitions by pool, backend, state, and reason.",
		"counter",
		metricSeries{`backend="arc",from="closed",pool="full",reason="timeout",to="open"`, 2},
	))

	obs.ObserveBackendAdmissionRejected(model.PoolFull, model.BackendARC, "rate-limited")
	requireFloat(t, obs.admissionRejections.WithLabelValues("full", "arc", "rate-limited"), 1)
	compareRegistered(t, reg, obs.admissionRejections, "uecb_backend_admission_rejections_total", expectFamily(
		"uecb_backend_admission_rejections_total",
		"Backend admission rejections before scheduler reservation.",
		"counter",
		metricSeries{`backend="arc",pool="full",reason="rate-limited"`, 1},
	))

	obs.ObserveBackendProbe(model.PoolFull, model.BackendARC, "failure")
	obs.ObserveBackendProbe(model.PoolFull, model.BackendARC, "success")
	requireFloat(t, obs.probeResults.WithLabelValues("full", "arc", "success"), 1)
	compareRegistered(t, reg, obs.probeResults, "uecb_backend_probe_results_total", expectFamily(
		"uecb_backend_probe_results_total",
		"Background backend recovery probe results.",
		"counter",
		metricSeries{`backend="arc",pool="full",result="failure"`, 1},
		metricSeries{`backend="arc",pool="full",result="success"`, 1},
	))
}

func TestPrometheusObserverTierMetrics(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveTierState([]tierDecisionSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, State: "exceeded", Stale: true},
		{Pool: model.PoolLite, Backend: model.BackendLambda, State: "approaching", Stale: false},
	})
	requireFloat(t, obs.tierState.WithLabelValues("full", "arc", "exceeded", "true"), 1)
	requireFloat(t, obs.tierState.WithLabelValues("full", "arc", "healthy", "true"), 0)
	requireFloat(t, obs.tierState.WithLabelValues("lite", "lambda", "approaching", "false"), 1)
	compareRegistered(t, reg, obs.tierState, "uecb_tier_state", expectFamily(
		"uecb_tier_state",
		"Cached tier routing state. A value of 1 marks the active state for a pool/backend.",
		"gauge",
		append(
			tierSeries(model.PoolFull, model.BackendARC, "exceeded", "true"),
			tierSeries(model.PoolLite, model.BackendLambda, "approaching", "false")...,
		)...,
	))

	obs.ObserveTierState([]tierDecisionSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendGCE, State: "healthy", Stale: false},
	})
	requireFloat(t, obs.tierState.WithLabelValues("full", "gce", "healthy", "false"), 1)
	compareRegistered(t, reg, obs.tierState, "uecb_tier_state", expectFamily(
		"uecb_tier_state",
		"Cached tier routing state. A value of 1 marks the active state for a pool/backend.",
		"gauge",
		tierSeries(model.PoolFull, model.BackendGCE, "healthy", "false")...,
	))

	obs.ObserveTierFallback(model.PoolFull, "deprioritize", "approaching")
	obs.ObserveTierFallback(model.PoolLite, "blocked", "all-backends-exceeded")
	requireFloat(t, obs.tierFallbacks.WithLabelValues("full", "deprioritize", "approaching"), 1)
	compareRegistered(t, reg, obs.tierFallbacks, "uecb_tier_fallback_total", expectFamily(
		"uecb_tier_fallback_total",
		"Tier routing fallback decisions by pool, mode, and reason.",
		"counter",
		metricSeries{`mode="blocked",pool="lite",reason="all-backends-exceeded"`, 1},
		metricSeries{`mode="deprioritize",pool="full",reason="approaching"`, 1},
	))

	obs.ObserveTierBlocked(model.PoolFull, model.BackendLambda, "exceeded")
	obs.ObserveTierBlocked(model.PoolFull, model.BackendLambda, "exceeded")
	requireFloat(t, obs.tierBlocked.WithLabelValues("full", "lambda", "exceeded"), 2)
	compareRegistered(t, reg, obs.tierBlocked, "uecb_tier_blocked_allocations_total", expectFamily(
		"uecb_tier_blocked_allocations_total",
		"Allocation attempts blocked by tier routing.",
		"counter",
		metricSeries{`backend="lambda",pool="full",reason="exceeded"`, 2},
	))
}

func TestPrometheusObserverLiveCapacityMetrics(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveLiveCapacityState([]liveCapacitySnapshot{
		{Backend: model.BackendARC, Free: 3, Max: 10, Stale: false, Source: "provider"},
		{Backend: model.BackendLambda, Free: 0, Max: 4, Stale: true, Source: "provider", Err: true},
		{Backend: model.BackendGCE, Free: 1, Max: 2, Stale: false, Source: ""},
	})
	requireFloat(t, obs.liveCapacityFree.WithLabelValues("arc", "provider"), 3)
	requireFloat(t, obs.liveCapacityFree.WithLabelValues("lambda", "error"), 0)
	requireFloat(t, obs.liveCapacityFree.WithLabelValues("gce", "unknown"), 1)
	requireFloat(t, obs.liveCapacityStale.WithLabelValues("arc"), 0)
	requireFloat(t, obs.liveCapacityStale.WithLabelValues("lambda"), 1)
	compareRegistered(t, reg, obs.liveCapacityFree, "uecb_live_capacity_free_slots", expectFamily(
		"uecb_live_capacity_free_slots",
		"Cached provider-reported free runner slots per backend.",
		"gauge",
		metricSeries{`backend="arc",source="provider"`, 3},
		metricSeries{`backend="gce",source="unknown"`, 1},
		metricSeries{`backend="lambda",source="error"`, 0},
	))
	compareRegistered(t, reg, obs.liveCapacityStale, "uecb_live_capacity_stale", expectFamily(
		"uecb_live_capacity_stale",
		"Whether the cached live capacity reading for a backend is stale (1) or fresh (0).",
		"gauge",
		metricSeries{`backend="arc"`, 0},
		metricSeries{`backend="gce"`, 0},
		metricSeries{`backend="lambda"`, 1},
	))

	obs.ObserveLiveCapacityState([]liveCapacitySnapshot{
		{Backend: model.BackendARC, Free: 4, Max: 10, Stale: false, Source: "provider"},
	})
	requireFloat(t, obs.liveCapacityFree.WithLabelValues("arc", "provider"), 4)
	requireFloat(t, obs.liveCapacityStale.WithLabelValues("arc"), 0)
	compareRegistered(t, reg, obs.liveCapacityFree, "uecb_live_capacity_free_slots", expectFamily(
		"uecb_live_capacity_free_slots",
		"Cached provider-reported free runner slots per backend.",
		"gauge",
		metricSeries{`backend="arc",source="provider"`, 4},
	))
	compareRegistered(t, reg, obs.liveCapacityStale, "uecb_live_capacity_stale", expectFamily(
		"uecb_live_capacity_stale",
		"Whether the cached live capacity reading for a backend is stale (1) or fresh (0).",
		"gauge",
		metricSeries{`backend="arc"`, 0},
	))

	obs.ObserveLiveCapacityDecision(model.PoolFull, model.BackendARC, "", 7)
	obs.ObserveLiveCapacityDecision(model.PoolFull, model.BackendARC, "provider-full", 3)
	obs.ObserveLiveCapacityDecision(model.PoolFull, model.BackendARC, "provider-full", 3)
	requireFloat(t, obs.liveCapacityDecisions.WithLabelValues("full", "arc", "unknown"), 1)
	requireFloat(t, obs.liveCapacityDecisions.WithLabelValues("full", "arc", "provider-full"), 2)
	compareRegistered(t, reg, obs.liveCapacityDecisions, "uecb_live_capacity_decisions_total", expectFamily(
		"uecb_live_capacity_decisions_total",
		"Live capacity routing decisions by pool, backend, and reason.",
		"counter",
		metricSeries{`backend="arc",pool="full",reason="provider-full"`, 2},
		metricSeries{`backend="arc",pool="full",reason="unknown"`, 1},
	))
}

func TestPrometheusObserverEstimatedCost(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveBackendCosts([]backendCostSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, CostClass: 10, UnitCost: 10},
		{Pool: model.PoolLite, Backend: model.BackendLambda, CostClass: 40, UnitCost: 0.5},
	})
	requireFloat(t, obs.backendCostClass.WithLabelValues("full", "arc"), 10)
	requireFloat(t, obs.backendUnitCost.WithLabelValues("lite", "lambda"), 0.5)
	compareRegistered(t, reg, obs.backendCostClass, "uecb_backend_cost_class", expectFamily(
		"uecb_backend_cost_class",
		"Effective scheduler cost class for a pool and backend. Lower is cheaper.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 10},
		metricSeries{`backend="lambda",pool="lite"`, 40},
	))
	compareRegistered(t, reg, obs.backendUnitCost, "uecb_backend_estimated_unit_cost", expectFamily(
		"uecb_backend_estimated_unit_cost",
		"Estimated cost added for one successful allocation. Uses estimatedCostPerAllocation when set; otherwise the effective cost class.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 10},
		metricSeries{`backend="lambda",pool="lite"`, 0.5},
	))

	// A later sample replaces gauges so removed backends do not linger.
	obs.ObserveBackendCosts([]backendCostSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendEC2, CostClass: 90, UnitCost: 90},
	})
	compareRegistered(t, reg, obs.backendCostClass, "uecb_backend_cost_class", expectFamily(
		"uecb_backend_cost_class",
		"Effective scheduler cost class for a pool and backend. Lower is cheaper.",
		"gauge",
		metricSeries{`backend="ec2",pool="full"`, 90},
	))

	obs.ObserveEstimatedCost(model.PoolFull, model.BackendARC, 10)
	obs.ObserveEstimatedCost(model.PoolFull, model.BackendARC, 10)
	obs.ObserveEstimatedCost(model.PoolLite, model.BackendLambda, 0.5)
	obs.ObserveEstimatedCost(model.PoolFull, model.BackendARC, 0)
	obs.ObserveEstimatedCost(model.PoolFull, model.BackendARC, -1)
	obs.ObserveEstimatedCost(model.PoolFull, model.BackendARC, math.NaN())
	obs.ObserveEstimatedCost("", "", 2)
	requireFloat(t, obs.estimatedCost.WithLabelValues("full", "arc"), 20)
	requireFloat(t, obs.estimatedCost.WithLabelValues("lite", "lambda"), 0.5)
	requireFloat(t, obs.estimatedCost.WithLabelValues("unknown", "unknown"), 2)
	compareRegistered(t, reg, obs.estimatedCost, "uecb_backend_estimated_cost_total", expectFamily(
		"uecb_backend_estimated_cost_total",
		"Cumulative estimated cost of successful allocations by pool and backend. Not a cloud bill.",
		"counter",
		metricSeries{`backend="arc",pool="full"`, 20},
		metricSeries{`backend="lambda",pool="lite"`, 0.5},
		metricSeries{`backend="unknown",pool="unknown"`, 2},
	))
}

func TestAllocateRecordsEstimatedCostForColdAndWarm(t *testing.T) {
	now := time.Unix(1000, 0)
	counting := &countingBackend{testBackend: testBackend{name: model.BackendEC2}}
	service := newServiceWithCountingBackend(func(pool *model.PoolConfig) {
		if pool.Name != model.PoolLite {
			return
		}
		for name, backendCfg := range pool.Backends {
			backendCfg.Enabled = false
			pool.Backends[name] = backendCfg
		}
		codebuildCfg := pool.Backends[model.BackendEC2]
		codebuildCfg.Enabled = true
		codebuildCfg.Healthy = true
		codebuildCfg.MaxRunners = 2
		codebuildCfg.WarmMin = 1
		codebuildCfg.WarmMax = 1
		codebuildCfg.EstimatedCostPerAllocation = 1.5
		pool.Backends[model.BackendEC2] = codebuildCfg
	}, counting)
	service.now = func() time.Time { return now }

	reg := prometheus.NewRegistry()
	obs := NewPrometheusObserver(reg)
	if err := obs.Register(reg); err != nil {
		t.Fatalf("register observer: %v", err)
	}
	service.SetObserver(obs)

	service.ReconcileWarmPools()
	warmAllocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("warm allocation: %v", err)
	}
	if warmAllocation.Metadata[backend.MetadataLaunchModeKey] != launchModeWarm {
		t.Fatalf("launch mode = %q, want warm", warmAllocation.Metadata[backend.MetadataLaunchModeKey])
	}
	requireFloat(t, obs.estimatedCost.WithLabelValues("lite", "ec2"), 1.5)

	coldAllocation, err := service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("cold allocation: %v", err)
	}
	if coldAllocation.Metadata[backend.MetadataLaunchModeKey] != launchModeCold {
		t.Fatalf("launch mode = %q, want cold", coldAllocation.Metadata[backend.MetadataLaunchModeKey])
	}
	requireFloat(t, obs.estimatedCost.WithLabelValues("lite", "ec2"), 3)
	requireFloat(t, obs.backendCostClass.WithLabelValues("lite", "ec2"), 90)
	requireFloat(t, obs.backendUnitCost.WithLabelValues("lite", "ec2"), 1.5)
	requireFloat(t, obs.allocations.WithLabelValues("lite", "ec2", "success"), 2)

	_, err = service.Allocate(context.Background(), model.AllocationRequest{
		Pool:       model.PoolLite,
		JobTimeout: 30 * time.Minute,
	})
	if err == nil {
		t.Fatal("expected timeout limit to fail the allocation")
	}
	requireFloat(t, obs.estimatedCost.WithLabelValues("lite", "ec2"), 3)
	if got := testutil.ToFloat64(obs.allocations.WithLabelValues("lite", "ec2", "failure")); got != 0 {
		// Timeout rejection happens before a backend is selected, so the failure
		// series is unlabeled by the selected backend.
		t.Fatalf("selected-backend failure series = %v, want 0", got)
	}
	requireFloat(t, obs.allocations.WithLabelValues("lite", "", "failure"), 1)
}

func TestAllocateUsesCostClassWhenEstimateUnset(t *testing.T) {
	service := newService()
	reg := prometheus.NewRegistry()
	obs := NewPrometheusObserver(reg)
	if err := obs.Register(reg); err != nil {
		t.Fatalf("register observer: %v", err)
	}
	service.SetObserver(obs)

	if _, err := service.Allocate(context.Background(), model.AllocationRequest{Pool: model.PoolFull}); err != nil {
		t.Fatalf("allocate: %v", err)
	}
	requireFloat(t, obs.estimatedCost.WithLabelValues("full", "arc"), 10)
	requireFloat(t, obs.backendCostClass.WithLabelValues("full", "arc"), 10)
	requireFloat(t, obs.backendUnitCost.WithLabelValues("full", "arc"), 10)
	requireFloat(t, obs.allocations.WithLabelValues("full", "arc", "success"), 1)
}

func TestPrometheusObserverBudgetAndQuality(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveBudgetBlocked(model.PoolFull, model.BackendARC, "")
	obs.ObserveBudgetBlocked(model.PoolFull, model.BackendARC, "monthly-budget")
	obs.ObserveBudgetBlocked(model.PoolFull, model.BackendARC, "monthly-budget")
	requireFloat(t, obs.budgetBlocked.WithLabelValues("full", "arc", "unknown"), 1)
	requireFloat(t, obs.budgetBlocked.WithLabelValues("full", "arc", "monthly-budget"), 2)
	compareRegistered(t, reg, obs.budgetBlocked, "uecb_backend_budget_blocked_total", expectFamily(
		"uecb_backend_budget_blocked_total",
		"Allocation attempts skipped because a backend daily/monthly budget was exceeded.",
		"counter",
		metricSeries{`backend="arc",pool="full",reason="monthly-budget"`, 2},
		metricSeries{`backend="arc",pool="full",reason="unknown"`, 1},
	))

	obs.ObserveBudgetUsage(model.PoolFull, model.BackendARC, 2, 10, 4, 100)
	requireFloat(t, obs.budgetUsage.WithLabelValues("full", "arc", "daily", "used"), 2)
	requireFloat(t, obs.budgetUsage.WithLabelValues("full", "arc", "daily", "limit"), 10)
	requireFloat(t, obs.budgetUsage.WithLabelValues("full", "arc", "monthly", "used"), 4)
	requireFloat(t, obs.budgetUsage.WithLabelValues("full", "arc", "monthly", "limit"), 100)
	compareRegistered(t, reg, obs.budgetUsage, "uecb_backend_budget_usage", expectFamily(
		"uecb_backend_budget_usage",
		"Current backend budget usage against configured limits (window is daily or monthly).",
		"gauge",
		metricSeries{`backend="arc",kind="limit",pool="full",window="daily"`, 10},
		metricSeries{`backend="arc",kind="used",pool="full",window="daily"`, 2},
		metricSeries{`backend="arc",kind="limit",pool="full",window="monthly"`, 100},
		metricSeries{`backend="arc",kind="used",pool="full",window="monthly"`, 4},
	))

	obs.ObserveQualitySelection(model.PoolFull, model.BackendARC, "", 0.25)
	requireFloat(t, obs.qualitySelections.WithLabelValues("full", "arc", "unknown"), 1)
	requireFloat(t, obs.qualityScore.WithLabelValues("full", "arc"), 0.25)
	obs.ObserveQualityScore(model.PoolFull, model.BackendARC, 0.75, 1, 2*time.Second, 3, 4)
	requireFloat(t, obs.qualityScore.WithLabelValues("full", "arc"), 0.75)
	requireFloat(t, obs.qualitySuccessRate.WithLabelValues("full", "arc"), 1)
	requireFloat(t, obs.qualityP95Ready.WithLabelValues("full", "arc"), 2)
	requireFloat(t, obs.qualityCapacityErrors.WithLabelValues("full", "arc"), 3)
	requireFloat(t, obs.qualityFreeSlots.WithLabelValues("full", "arc"), 4)
	obs.ObserveQualitySelection(model.PoolFull, model.BackendLambda, "higher-score", 0.5)
	requireFloat(t, obs.qualitySelections.WithLabelValues("full", "lambda", "higher-score"), 1)
	requireFloat(t, obs.qualityScore.WithLabelValues("full", "lambda"), 0.5)

	compareRegistered(t, reg, obs.qualitySelections, "uecb_quality_selection_total", expectFamily(
		"uecb_quality_selection_total",
		"Quality-aware backend selection decisions by pool, backend, and reason.",
		"counter",
		metricSeries{`backend="arc",pool="full",reason="unknown"`, 1},
		metricSeries{`backend="lambda",pool="full",reason="higher-score"`, 1},
	))
	compareRegistered(t, reg, obs.qualityScore, "uecb_quality_score", expectFamily(
		"uecb_quality_score",
		"Latest quality-aware composite score observed for a pool/backend candidate.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 0.75},
		metricSeries{`backend="lambda",pool="full"`, 0.5},
	))
	compareRegistered(t, reg, obs.qualitySuccessRate, "uecb_quality_success_rate", expectFamily(
		"uecb_quality_success_rate",
		"Rolling success rate used by quality-aware selection (0-1).",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 1},
	))
	compareRegistered(t, reg, obs.qualityP95Ready, "uecb_quality_p95_ready_seconds", expectFamily(
		"uecb_quality_p95_ready_seconds",
		"Rolling p95 ready/launch latency used by quality-aware selection.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 2},
	))
	compareRegistered(t, reg, obs.qualityCapacityErrors, "uecb_quality_capacity_errors", expectFamily(
		"uecb_quality_capacity_errors",
		"Recent capacity-error count in the quality-aware rolling window.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 3},
	))
	compareRegistered(t, reg, obs.qualityFreeSlots, "uecb_quality_free_slots", expectFamily(
		"uecb_quality_free_slots",
		"Free slots considered by quality-aware selection for a pool/backend candidate.",
		"gauge",
		metricSeries{`backend="arc",pool="full"`, 4},
	))
}

func TestPrometheusObserverReapOrphanAndStaleLabels(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveAllocationReaped(model.PoolFull, model.BackendARC, "")
	obs.ObserveAllocationReaped(model.PoolFull, model.BackendARC, "quarantined")
	requireFloat(t, obs.allocationsReaped.WithLabelValues("full", "arc", "expired"), 1)
	requireFloat(t, obs.allocationsReaped.WithLabelValues("full", "arc", "quarantined"), 1)
	compareRegistered(t, reg, obs.allocationsReaped, "uecb_allocations_reaped_total", expectFamily(
		"uecb_allocations_reaped_total",
		"Stuck allocations reaped by the broker-side reaper after job_timeout (+ grace), by pool, backend, and terminal result.",
		"counter",
		metricSeries{`backend="arc",pool="full",result="expired"`, 1},
		metricSeries{`backend="arc",pool="full",result="quarantined"`, 1},
	))

	obs.ObserveOrphanCleanup(model.PoolFull, model.BackendARC, "")
	obs.ObserveOrphanCleanup(model.PoolFull, model.BackendARC, orphanActionExpired)
	obs.ObserveOrphanCleanup(model.PoolFull, model.BackendARC, orphanActionQuarantineExpired)
	requireFloat(t, obs.orphanCleanupActions.WithLabelValues("full", "arc", "unknown"), 1)
	requireFloat(t, obs.orphanCleanupActions.WithLabelValues("full", "arc", orphanActionExpired), 1)
	compareRegistered(t, reg, obs.orphanCleanupActions, "uecb_orphan_cleanup_actions_total", expectFamily(
		"uecb_orphan_cleanup_actions_total",
		"Orphan cleanup sweep actions for stale allocations (missing finalize / hard job kill).",
		"counter",
		metricSeries{`action="expired",backend="arc",pool="full"`, 1},
		metricSeries{`action="quarantine_expired",backend="arc",pool="full"`, 1},
		metricSeries{`action="unknown",backend="arc",pool="full"`, 1},
	))

	obs.ObserveLabelGarbage(model.PoolFull, model.BackendARC, "")
	obs.ObserveLabelGarbage(model.PoolFull, model.BackendARC, labelGarbageCleanupFailed)
	obs.ObserveLabelGarbage(model.PoolFull, model.BackendARC, labelGarbageNoCleanupHook)
	requireFloat(t, obs.labelGarbage.WithLabelValues("full", "arc", "unknown"), 1)
	requireFloat(t, obs.labelGarbage.WithLabelValues("full", "arc", labelGarbageNoCleanupHook), 1)
	compareRegistered(t, reg, obs.labelGarbage, "uecb_label_garbage_total", expectFamily(
		"uecb_label_garbage_total",
		"Runner label garbage-collection outcomes during orphan cleanup.",
		"counter",
		metricSeries{`backend="arc",pool="full",result="cleanup_failed"`, 1},
		metricSeries{`backend="arc",pool="full",result="no_cleanup_hook"`, 1},
		metricSeries{`backend="arc",pool="full",result="unknown"`, 1},
	))

	obs.ObserveStaleRunnerLabels([]staleRunnerLabelSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, Phase: stalePhaseOverdue, Count: 3},
		{Pool: model.PoolFull, Backend: model.BackendARC, Phase: stalePhaseQuarantined, Count: 1},
		{Pool: model.PoolLite, Backend: model.BackendLambda, Phase: "", Count: 2},
	})
	requireFloat(t, obs.staleRunnerLabels.WithLabelValues("full", "arc", stalePhaseOverdue), 3)
	requireFloat(t, obs.staleRunnerLabels.WithLabelValues("full", "arc", stalePhaseQuarantined), 1)
	requireFloat(t, obs.staleRunnerLabels.WithLabelValues("lite", "lambda", "unknown"), 2)
	compareRegistered(t, reg, obs.staleRunnerLabels, "uecb_stale_runner_labels", expectFamily(
		"uecb_stale_runner_labels",
		"Active or quarantined allocations holding runner labels past their job-timeout TTL.",
		"gauge",
		metricSeries{`backend="arc",phase="overdue",pool="full"`, 3},
		metricSeries{`backend="arc",phase="quarantined",pool="full"`, 1},
		metricSeries{`backend="lambda",phase="unknown",pool="lite"`, 2},
	))

	obs.ObserveStaleRunnerLabels([]staleRunnerLabelSnapshot{
		{Pool: model.PoolFull, Backend: model.BackendARC, Phase: stalePhaseOverdue, Count: 5},
	})
	requireFloat(t, obs.staleRunnerLabels.WithLabelValues("full", "arc", stalePhaseOverdue), 5)
	compareRegistered(t, reg, obs.staleRunnerLabels, "uecb_stale_runner_labels", expectFamily(
		"uecb_stale_runner_labels",
		"Active or quarantined allocations holding runner labels past their job-timeout TTL.",
		"gauge",
		metricSeries{`backend="arc",phase="overdue",pool="full"`, 5},
	))
}

func TestPrometheusObserverRestartMetrics(t *testing.T) {
	obs, reg := newRegisteredObserver(t)
	obs.ObserveProcessLocalStateLoss("")
	obs.ObserveProcessLocalStateLoss(store.TypeMemory)
	obs.ObserveProcessLocalStateLoss(store.TypeFile)
	requireFloat(t, obs.processLocalStateLoss.WithLabelValues(store.TypeMemory), 2)
	requireFloat(t, obs.processLocalStateLoss.WithLabelValues(store.TypeFile), 1)
	compareRegistered(t, reg, obs.processLocalStateLoss, "uecb_process_local_state_loss_total", expectFamily(
		"uecb_process_local_state_loss_total",
		"Broker startups that use a process-local state store with no durable allocation history (memory).",
		"counter",
		metricSeries{`store="file"`, 1},
		metricSeries{`store="memory"`, 2},
	))

	obs.ObserveRestartOrphans(model.BackendARC, orphanReasonCapacityGap, 0)
	obs.ObserveRestartOrphans("", "", 2)
	requireFloat(t, obs.restartOrphansTotal.WithLabelValues("unknown", "unknown"), 2)
	requireFloat(t, obs.orphanedRunners.WithLabelValues("unknown", "unknown"), 2)
	obs.ObserveRestartOrphans("", "", -1)
	requireFloat(t, obs.restartOrphansTotal.WithLabelValues("unknown", "unknown"), 2)
	requireFloat(t, obs.orphanedRunners.WithLabelValues("unknown", "unknown"), 2)
	obs.ObserveRestartOrphans(model.BackendLambda, orphanReasonMidAllocate, 1)
	obs.ObserveRestartOrphans(model.BackendLambda, orphanReasonMidAllocate, 3)
	requireFloat(t, obs.restartOrphansTotal.WithLabelValues("lambda", orphanReasonMidAllocate), 4)
	requireFloat(t, obs.orphanedRunners.WithLabelValues("lambda", orphanReasonMidAllocate), 4)
	compareRegistered(t, reg, obs.restartOrphansTotal, "uecb_restart_orphans_total", expectFamily(
		"uecb_restart_orphans_total",
		"Orphaned allocations or provider runners detected during startup restart reconciliation.",
		"counter",
		metricSeries{`backend="lambda",reason="mid_allocate"`, 4},
		metricSeries{`backend="unknown",reason="unknown"`, 2},
	))
	compareRegistered(t, reg, obs.orphanedRunners, "uecb_orphaned_runners", expectFamily(
		"uecb_orphaned_runners",
		"Estimated orphaned runners observed at the last startup reconciliation (capacity gap or mid-allocate).",
		"gauge",
		metricSeries{`backend="lambda",reason="mid_allocate"`, 4},
		metricSeries{`backend="unknown",reason="unknown"`, 2},
	))
}

func newRegisteredObserver(t *testing.T) (*PrometheusObserver, *prometheus.Registry) {
	t.Helper()
	reg := prometheus.NewRegistry()
	obs := NewPrometheusObserver(reg)
	if obs == nil {
		t.Fatal("NewPrometheusObserver returned nil")
	}
	if err := obs.Register(reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return obs, reg
}

func isAlreadyRegistered(err error) bool {
	var already prometheus.AlreadyRegisteredError
	return errors.As(err, &already)
}

func requireFloat(t *testing.T, c prometheus.Collector, want float64) {
	t.Helper()
	got := testutil.ToFloat64(c)
	if got != want {
		t.Fatalf("metric value = %v, want %v", got, want)
	}
}

func compareRegistered(t *testing.T, reg prometheus.Gatherer, c prometheus.Collector, name, expected string) {
	t.Helper()
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected)); err != nil {
		t.Fatalf("metric %s:\n%v", name, err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() == name {
			if len(family.GetMetric()) == 0 {
				t.Fatalf("metric %s is registered but has no series", name)
			}
			return
		}
	}
	t.Fatalf("registry missing metric %s", name)
}

type metricSeries struct {
	labels string
	value  float64
}

func expectFamily(name, help, kind string, series ...metricSeries) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	for _, s := range series {
		fmt.Fprintf(&b, "%s{%s} %s\n", name, s.labels, strconv.FormatFloat(s.value, 'f', -1, 64))
	}
	return b.String()
}

type histPoint struct {
	labels string
	values []float64
}

func expectHistogram(name, help string, points ...histPoint) string {
	bounds := []struct {
		label string
		le    float64
	}{
		{"0.1", 0.1},
		{"0.25", 0.25},
		{"0.5", 0.5},
		{"1", 1},
		{"2.5", 2.5},
		{"5", 5},
		{"10", 10},
		{"30", 30},
		{"60", 60},
		{"90", 90},
		{"+Inf", math.Inf(1)},
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for _, point := range points {
		for _, bound := range bounds {
			n := 0
			for _, value := range point.values {
				if value <= bound.le {
					n++
				}
			}
			fmt.Fprintf(&b, "%s_bucket{%s,le=%q} %d\n", name, point.labels, bound.label, n)
		}
		sum := 0.0
		for _, value := range point.values {
			sum += value
		}
		fmt.Fprintf(&b, "%s_sum{%s} %s\n", name, point.labels, strconv.FormatFloat(sum, 'f', -1, 64))
		fmt.Fprintf(&b, "%s_count{%s} %d\n", name, point.labels, len(point.values))
	}
	return b.String()
}

func circuitSeries(pool model.PoolName, backend model.BackendName, active string) []metricSeries {
	series := make([]metricSeries, 0, 3)
	for _, state := range []string{circuitStateClosed, circuitStateOpen, circuitStateHalfOpen} {
		value := 0.0
		if state == active {
			value = 1
		}
		series = append(series, metricSeries{
			labels: fmt.Sprintf(`backend=%q,pool=%q,state=%q`, backend, pool, state),
			value:  value,
		})
	}
	return series
}

func tierSeries(pool model.PoolName, backend model.BackendName, active, stale string) []metricSeries {
	series := make([]metricSeries, 0, 4)
	for _, state := range []string{"healthy", "approaching", "exceeded", "unknown"} {
		value := 0.0
		if state == active {
			value = 1
		}
		series = append(series, metricSeries{
			labels: fmt.Sprintf(`backend=%q,pool=%q,stale=%q,state=%q`, backend, pool, stale, state),
			value:  value,
		})
	}
	return series
}

func TestFormatLogFields(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]string
		want   string
	}{
		{
			name:   "empty",
			fields: map[string]string{},
			want:   "",
		},
		{
			name:   "nil",
			fields: nil,
			want:   "",
		},
		{
			name: "sorted keys",
			fields: map[string]string{
				"pool":          "lite",
				"backend":       "arc",
				"allocation_id": "abc",
				"state":         "ready",
			},
			want: " allocation_id=abc backend=arc pool=lite state=ready",
		},
		{
			name: "safe tokens stay unquoted",
			fields: map[string]string{
				"fallback_reason": "saturated",
				"backend":         "arc",
			},
			want: " backend=arc fallback_reason=saturated",
		},
		{
			name: "quotes spaces equals and quotes",
			fields: map[string]string{
				"note":  "has space and = sign",
				"error": `say "hi" it's bad`,
			},
			want: " error=" + strconv.Quote(`say "hi" it's bad`) + " note=" + strconv.Quote("has space and = sign"),
		},
		{
			name: "quotes crlf and control characters",
			fields: map[string]string{
				"error": "line1\r\nline2\x00\x1b",
				"pool":  "lite",
			},
			want: " error=" + strconv.Quote("line1\r\nline2\x00\x1b") + " pool=lite",
		},
		{
			name: "quotes unsafe keys",
			fields: map[string]string{
				"bad key": "value",
				"ok":      "plain",
			},
			want: " " + strconv.Quote("bad key") + "=value ok=plain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for attempt := range 32 {
				got := formatLogFields(tt.fields)
				if got != tt.want {
					t.Fatalf("attempt %d formatLogFields() = %q, want %q", attempt, got, tt.want)
				}
				if strings.ContainsAny(got, "\r\n") {
					t.Fatalf("attempt %d formatLogFields() broke into multiple lines: %q", attempt, got)
				}
			}
		})
	}
}

func TestCorrelationIDFromRequest(t *testing.T) {
	validMax := strings.Repeat("a", maxCorrelationIDLength)
	tooLong := strings.Repeat("a", maxCorrelationIDLength+1)

	tests := []struct {
		name   string
		set    bool
		header string
		want   string
		regen  bool
	}{
		{name: "valid", set: true, header: "abc-123_DEF.ghi:jkl", want: "abc-123_DEF.ghi:jkl"},
		{name: "valid trimmed", set: true, header: "  trace-correlation-1  ", want: "trace-correlation-1"},
		{name: "surrounding crlf stripped", set: true, header: "\r\nvalid-id\r\n", want: "valid-id"},
		{name: "max length", set: true, header: validMax, want: validMax},
		{name: "too long", set: true, header: tooLong, regen: true},
		{name: "crlf injection", set: true, header: "legit\r\nX-Injected: true", regen: true},
		{name: "lf injection", set: true, header: "legit\ninjected=1", regen: true},
		{name: "cr injection", set: true, header: "legit\rinjected", regen: true},
		{name: "control chars", set: true, header: "bad\x00id\x1b", regen: true},
		{name: "del control", set: true, header: "bad\x7fid", regen: true},
		{name: "tab", set: true, header: "bad\tid", regen: true},
		{name: "empty", set: true, header: "", regen: true},
		{name: "whitespace only", set: true, header: " \t\r\n", regen: true},
		{name: "missing", set: false, regen: true},
		{name: "space", set: true, header: "bad id", regen: true},
		{name: "equals", set: true, header: "bad=id", regen: true},
		{name: "quote", set: true, header: `bad"id`, regen: true},
		{name: "slash", set: true, header: "bad/id", regen: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/v1/allocations", nil)
			if tt.set {
				request.Header.Set(correlationIDHeader, tt.header)
			}
			got := correlationIDFromRequest(request)
			if tt.regen {
				if !validCorrelationID(got) {
					t.Fatalf("regenerated correlation id %q is not valid", got)
				}
				if got == tt.header || got == strings.TrimSpace(tt.header) {
					t.Fatalf("expected a new correlation id, got %q", got)
				}
				if strings.ContainsAny(got, "\r\n\x00") {
					t.Fatalf("regenerated correlation id contains controls: %q", got)
				}
				return
			}
			if got != tt.want {
				t.Fatalf("correlationIDFromRequest() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWithCorrelationID(t *testing.T) {
	if got := correlationIDFromContext(context.Background()); got != "" {
		t.Fatalf("missing correlation id = %q, want empty", got)
	}

	tests := []struct {
		name string
		ids  []string
		want string
	}{
		{name: "stores id", ids: []string{"corr-123"}, want: "corr-123"},
		{name: "overwrites id", ids: []string{"first", "second"}, want: "second"},
		{name: "empty id", ids: []string{""}, want: ""},
		{name: "safe charset", ids: []string{"Az09._:-"}, want: "Az09._:-"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			for _, id := range tt.ids {
				ctx = withCorrelationID(ctx, id)
			}
			if got := correlationIDFromContext(ctx); got != tt.want {
				t.Fatalf("correlation id = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWithPrincipalAndApplyPrincipal(t *testing.T) {
	t.Run("withPrincipal", func(t *testing.T) {
		tests := []struct {
			name   string
			prior  *OIDCClaims
			claims OIDCClaims
			want   OIDCClaims
			ok     bool
		}{
			{
				name:   "stores claims",
				claims: OIDCClaims{Sub: "repo:acme/widgets:ref:refs/heads/main", Repository: "acme/widgets", RepositoryOwner: "acme"},
				want:   OIDCClaims{Sub: "repo:acme/widgets:ref:refs/heads/main", Repository: "acme/widgets", RepositoryOwner: "acme"},
				ok:     true,
			},
			{
				name:   "empty subject is not stored",
				claims: OIDCClaims{Repository: "acme/widgets", RepositoryOwner: "acme"},
				ok:     false,
			},
			{
				name:   "empty subject does not replace a stored principal",
				prior:  &OIDCClaims{Sub: "keep", Repository: "keep/repo", RepositoryOwner: "keep"},
				claims: OIDCClaims{Repository: "other/repo", RepositoryOwner: "other"},
				want:   OIDCClaims{Sub: "keep", Repository: "keep/repo", RepositoryOwner: "keep"},
				ok:     true,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ctx := context.Background()
				if tt.prior != nil {
					ctx = withPrincipal(ctx, *tt.prior)
				}
				ctx = withPrincipal(ctx, tt.claims)
				got, ok := principalFromContext(ctx)
				if ok != tt.ok {
					t.Fatalf("principal present = %t, want %t", ok, tt.ok)
				}
				if ok && got != tt.want {
					t.Fatalf("principal = %+v, want %+v", got, tt.want)
				}
			})
		}
	})

	t.Run("applyPrincipal", func(t *testing.T) {
		tests := []struct {
			name   string
			status *model.AllocationStatus
			claims OIDCClaims
			want   model.AllocationStatus
		}{
			{
				name:   "nil status",
				status: nil,
				claims: OIDCClaims{Sub: "repo:acme/widgets:ref:refs/heads/main", Repository: "acme/widgets", RepositoryOwner: "acme"},
			},
			{
				name:   "empty subject does not overwrite",
				status: &model.AllocationStatus{Subject: "keep", Repository: "keep/repo", Owner: "keep"},
				claims: OIDCClaims{Repository: "other/repo", RepositoryOwner: "other"},
				want:   model.AllocationStatus{Subject: "keep", Repository: "keep/repo", Owner: "keep"},
			},
			{
				name:   "applies explicit repository and owner",
				status: &model.AllocationStatus{},
				claims: OIDCClaims{Sub: "repo:acme/widgets:ref:refs/heads/main", Repository: "acme/widgets", RepositoryOwner: "acme"},
				want:   model.AllocationStatus{Subject: "repo:acme/widgets:ref:refs/heads/main", Repository: "acme/widgets", Owner: "acme"},
			},
			{
				name:   "derives repository and owner from sub",
				status: &model.AllocationStatus{},
				claims: OIDCClaims{Sub: "repo:acme/widgets:environment:prod"},
				want:   model.AllocationStatus{Subject: "repo:acme/widgets:environment:prod", Repository: "acme/widgets", Owner: "acme"},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				applyPrincipal(tt.status, tt.claims)
				if tt.status == nil {
					return
				}
				if tt.status.Subject != tt.want.Subject || tt.status.Repository != tt.want.Repository || tt.status.Owner != tt.want.Owner {
					t.Fatalf("status subject/repository/owner = %q %q %q, want %q %q %q",
						tt.status.Subject, tt.status.Repository, tt.status.Owner,
						tt.want.Subject, tt.want.Repository, tt.want.Owner)
				}
			})
		}
	})
}

func TestLogAllocationEvent(t *testing.T) {
	tests := []struct {
		name          string
		correlationID string
		event         string
		fields        map[string]string
		want          string
	}{
		{
			name:          "sorted fields",
			correlationID: "corr-1",
			event:         "allocation_admitted",
			fields: map[string]string{
				"pool":          "lite",
				"backend":       "arc",
				"allocation_id": "abc",
			},
			want: "event=allocation_admitted correlation_id=corr-1 allocation_id=abc backend=arc pool=lite\n",
		},
		{
			name:          "escapes spaces equals quotes crlf and controls",
			correlationID: "corr-2",
			event:         "allocation_failed",
			fields: map[string]string{
				"error": "boom\r\nnext=injected \"quoted\"\x01",
				"note":  "has space and = sign",
				"pool":  "lite",
			},
			want: "event=allocation_failed correlation_id=corr-2 error=" + strconv.Quote("boom\r\nnext=injected \"quoted\"\x01") + " note=" + strconv.Quote("has space and = sign") + " pool=lite\n",
		},
		{
			name:          "quotes injected correlation id and event",
			correlationID: "ok\r\nevent=pwned",
			event:         "bad event",
			fields:        map[string]string{"reason": "still\none line"},
			want:          "event=" + strconv.Quote("bad event") + " correlation_id=" + strconv.Quote("ok\r\nevent=pwned") + " reason=" + strconv.Quote("still\none line") + "\n",
		},
		{
			name:          "empty correlation id and fields",
			correlationID: "",
			event:         "budget_skip",
			fields:        map[string]string{},
			want:          "event=budget_skip correlation_id=\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := captureLogOutput(t)
			ctx := withCorrelationID(context.Background(), tt.correlationID)
			logAllocationEvent(ctx, tt.event, tt.fields)
			got := output.String()
			if got != tt.want {
				t.Fatalf("log = %q, want %q", got, tt.want)
			}
			if strings.Count(got, "\n") != 1 || strings.Contains(got, "\r") {
				t.Fatalf("log event was not a single line: %q", got)
			}
		})
	}
}

func captureLogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previousOutput := log.Writer()
	previousFlags := log.Flags()
	previousPrefix := log.Prefix()
	log.SetOutput(&buf)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})
	return &buf
}
