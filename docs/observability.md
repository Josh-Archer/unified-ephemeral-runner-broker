# Observability Pack

The broker exposes Prometheus metrics on `/metrics`, optional OpenTelemetry traces over OTLP/HTTP, and a shared correlation ID through HTTP responses, allocation state, structured logs, and span attributes.

Prometheus scrape annotations and OTLP export can be enabled in the Helm chart without changing broker scheduling behavior:

```yaml
observability:
  prometheus:
    scrape: true
  otel:
    enabled: true
    endpoint: otel-collector.observability.svc.cluster.local:4318
    serviceName: uecb-broker
    insecure: true
```

Standalone scrape and collector examples live in the pack:

- `observability/prometheus-scrape-example.yaml`
- `observability/otel-collector-config.yaml`

## Correlation Model

- Clients may send `X-Correlation-ID` on broker requests.
- If the header is absent, the broker generates one.
- The broker returns the same value in the `X-Correlation-ID` response header.
- Allocation responses include `correlation_id`.
- Broker lifecycle logs include `correlation_id=<value>` with allocation, pool, backend, and error fields where available.
- Trace spans carry `uecb.correlation_id` so logs and traces join without PII.

Use the correlation ID as the join key across HTTP access logs, broker lifecycle logs, backend controller logs, and OpenTelemetry spans for allocate → backend dispatch → finalize/cancel.

## Metrics

Core metrics:

- `uecb_http_requests_total{route,method,status}`: broker HTTP request count.
- `uecb_allocations_total{pool,backend,result}`: allocation attempts and success or failure results.
- `uecb_allocation_latency_seconds{pool,backend,result}`: end-to-end broker allocation latency.
- `uecb_launch_latency_seconds{pool,backend,launch_mode}`: backend launch handoff latency by launch mode (`cold` or `warm`).
- `uecb_registration_latency_seconds{pool,backend}`: time until the broker has a provisioned runner label.
- `uecb_finalizations_total{pool,backend,result}`: finalize callbacks (`completed`, `failed`, `error`, …).
- `uecb_finalization_latency_seconds{pool,backend,result}`: finalize callback latency.
- `uecb_cancellations_total{pool,backend,result}`: cancel requests (`success`, `already_terminal`, `not_found`, …).
- `uecb_cancellation_latency_seconds{pool,backend,result}`: cancel request latency.
- `uecb_allocation_expired_total{pool,backend,reason}`: expired allocations by pool, backend, and expiry reason (`unregistered`, `unclaimed`, `idle`, `job_timeout`, `quarantine_ttl_elapsed`). `idle` means a registered ephemeral runner took no job within `idleTimeout` and was deregistered and deleted.
- `uecb_idle_allocated_runners{pool,backend}`: allocated runners confirmed online and not running a job. They still count toward `maxRunners` and `crossPoolMaxRunners`. The series is absent until a sweep has an idle runner inside the TTL.
- `uecb_idle_allocated_runner_oldest_seconds{pool,backend}`: age of the oldest runner in that idle set.
- `uecb_queue_depth{pool,state}`: current allocations by state.
- `uecb_capacity_utilization_ratio{pool,backend}`: active allocation count divided by configured backend capacity.
- `uecb_pool_routing_mode{pool,mode}` has value 1 for each pool’s effective routing mode.
- `uecb_backend_circuit_state{pool,backend,state}`: active runtime circuit state for opt-in backends.
- `uecb_backend_circuit_transitions_total{pool,backend,from,to,reason}`: circuit open/close transitions.
- `uecb_backend_admission_rejections_total{pool,backend,reason}`: pre-scheduler backend admission rejections.
- `uecb_backend_probe_results_total{pool,backend,result}`: background recovery probe results.
- `uecb_tier_state{pool,backend,state,stale}`: cached tier-routing decision state.
- `uecb_tier_fallback_total{pool,mode,reason}`: fallback mode activations caused by tier routing.
- `uecb_tier_blocked_allocations_total{pool,backend,reason}`: allocation attempts blocked by tier routing.
- `uecb_live_capacity_free_slots{backend,source}`: cached provider-reported free runner slots.
- `uecb_live_capacity_stale{backend}`: `1` when the cached live capacity reading is stale.
- `uecb_live_capacity_decisions_total{pool,backend,reason}`: live capacity routing decisions (`live`, `provider-full`, `stale-pass-through`, `provider-reject`, …).
- `uecb_backend_budget_blocked_total{pool,backend,reason}`: allocations skipped because a daily/monthly backend budget was exceeded.
- `uecb_backend_budget_usage{pool,backend,window,kind}`: current budget counters (`window=daily|monthly`, `kind=used|limit`).
- `uecb_backend_cost_class{pool,backend}`: effective scheduler cost class (lower is cheaper).
- `uecb_backend_estimated_unit_cost{pool,backend}`: estimated cost of one successful allocation. Uses `estimatedCostPerAllocation` when set; otherwise the effective cost class.
- `uecb_backend_estimated_cost_total{pool,backend}`: cumulative estimated cost of successful allocations. This is an operator estimate for comparison, not a cloud bill.
- `uecb_scaleset_decisions_total{pool,mode,outcome}`: Runner Scale Set demand decisions (`match`, `disagree`, `allocated`, `capacity`) when `broker.scaleSetListener.enabled` is true. `disagree` is observe mode seeing assigned jobs the broker has not covered.
- `uecb_scaleset_runners_allocated_total{pool}`: runners placed from scale-set statistics. This path does not list queued workflow runs.

Per-backend SLO series:

- Allocation latency: `uecb_allocation_latency_seconds{pool,backend,result}`. Successful dispatch uses `result="success"`.
- Allocation failure: `uecb_allocations_total{pool,backend,result="failure"}`. `queued` is not a failure.
- Estimated cost: `uecb_backend_estimated_cost_total{pool,backend}`, with `uecb_backend_cost_class` and `uecb_backend_estimated_unit_cost` showing the rate used.

Runtime admission metrics change only when a backend has opted into circuit breaking or rate limiting.
Tier-routing metrics appear when cached decisions are present or tier policies affect allocation.
Live-capacity metrics appear when `broker.liveCapacity.enabled` is true and backends publish capacity.
Budget metrics appear when a backend enables `budget` and allocations are recorded or blocked.
Cost-class and estimated-cost series appear for every configured backend. Successful cold and warm allocations add the unit cost. Set `estimatedCostPerAllocation` to currency units (for example USD per allocation). Leave it at `0` to accumulate the effective cost class instead.

### GitHub queue observations

These observations differ from broker allocation depth. A matching GitHub job
remains queued until GitHub confirms assignment or completion, even if this
broker already allocated a runner. Pool matching uses the existing repository
scope and webhook label rules; a match does not imply policy admission.

- `uecb_github_queue_observed_jobs{pool}`: jobs last observed queued; not a
  current GitHub total. A missing pool series means there is no tracked observation.
- `uecb_github_queue_oldest_observed_created_timestamp_seconds{pool}` and
  `uecb_github_queue_oldest_observed_last_seen_timestamp_seconds{pool}`: GitHub
  creation time and the last confirmed queue observation for that same job.
  Zero means no tracked queued job with a known creation time.
- `uecb_github_queue_oldest_fresh_created_timestamp_seconds{pool}` and
  `uecb_github_queue_oldest_fresh_last_seen_timestamp_seconds{pool}`: the same
  timestamps, restricted to jobs confirmed queued within the last five minutes.
  An older stale observation cannot mask a recently reconfirmed stuck job.
- `uecb_github_queue_stale_observed_jobs{pool}`: tracked queued observations
  past freshness whose current state is unknown.
- `uecb_github_queue_observations_expired_total`: stale queued entries removed
  after 24 hours without new evidence. Expiration is not a job recovery.
- `uecb_github_queue_recent_scan_complete` and
  `uecb_github_queue_recent_scan_last_complete_timestamp_seconds`: coverage and
  freshness of the configured recent window, not a claim of all-age coverage.
- `uecb_github_queue_observation_saturated`: the bounded local tracker has
  dropped a new observation while full rather than evict pending demand;
  clears when space becomes available.

Alert on sustained age using the nonzero fresh-oldest creation timestamp.
Warn separately on stale positive counts, expiry, saturation, or incomplete
scan coverage. Partial or failed scans and jobs disappearing from queued-run
results do not remove known demand. A missed terminal delivery can leave an
observation stale until expiry; missing or zero observations do not by
themselves confirm a clear GitHub queue. This is process-local telemetry and
does not survive leadership changes; use the active reconcile replica.
No extra GitHub API calls are made to maintain the observations.

## Runner expiry evidence

Registration-deadline and job-deadline sweep events include `runner_evidence`
alongside the existing `reason`. A job deadline can pass before the registration
deadline, so `stale_label_without_finalize` alone does not show that a runner
picked up work.

- `no_registration_or_claim`: the broker saw neither signal for a dynamic runner.
- `registered_unclaimed`: the broker saw registration but not a job claim.
- `static_label_unclaimed`: the label was reserved but no job claim was observed.
  Static labels are recorded as registered when allocated and do not prove startup.
- `claimed`: the broker saw a job claim but the allocation still reached its deadline.

This field describes recorded broker evidence at sweep time, not a cloud provider
diagnosis, a GitHub job result, or proof that a missing signal never occurred.

## Artifacts

- `observability/grafana-dashboard.json`: importable Grafana dashboard for per-backend latency, failure ratio, estimated cost, queue depth, and capacity utilization. The same document is shipped in the chart at `charts/unified-ephemeral-runner-broker/dashboards/uecb-slo.json`.
- `observability/prometheus-rules.yaml`: Prometheus alert rules for per-backend allocation latency and failure SLOs, plus dispatch latency, saturated capacity, stuck allocations, and idle allocated runners (`UECBIdleAllocatedRunners`, `for: 15m`, longer than the default 10m idle TTL).
- `observability/prometheus-scrape-example.yaml`: example Prometheus scrape config.
- `observability/otel-collector-config.yaml`: example OTLP collector pipeline for broker traces.

## Chart

The Helm chart publishes the dashboard and the per-backend SLO alerts. Both are on by default:

```yaml
observability:
  dashboard:
    enabled: true
    folder: UECB
  slo:
    enabled: true
    prometheusOperator: false
    latency:
      quantile: 0.95
      seconds: 60
      for: 15m
      window: 10m
    failure:
      ratio: 0.05
      for: 10m
      window: 10m
```

- Dashboard ConfigMap `<release>-slo-dashboard` carries `grafana_dashboard: "1"` and `uecb-slo.json` for a Grafana sidecar.
- Rule ConfigMap `<release>-slo-rules` contains Prometheus rule groups. Set `observability.slo.prometheusOperator: true` to emit a `PrometheusRule` instead, and set `observability.slo.labels` to the labels your Prometheus selects.
- Installing that chart output and `observability/prometheus-rules.yaml` together duplicates `UECBBackendAllocationLatencyHigh` and `UECBBackendAllocationFailureRateHigh`. Use one source for those two alerts.

## Failure Modes

High allocation latency usually means the broker can accept requests but a backend is slow to launch or register a runner. Compare `uecb_allocation_latency_seconds` with `uecb_launch_latency_seconds` by backend and launch mode, and `uecb_registration_latency_seconds`.

High allocation failure rate means requests are being rejected or backend provisioning is failing. Check broker logs by `correlation_id`, then inspect the selected backend controller logs for the same ID.

Open backend circuits mean the broker is intentionally draining a backend after repeated timeout, wait, throttling, transport, or server-error signals. Check `uecb_backend_circuit_transitions_total` for the trip reason and `uecb_backend_probe_results_total` for recovery progress.

High `uecb_backend_admission_rejections_total{reason="rate-limited"}` with
flat `uecb_queue_depth` means cold-launch permits are being exhausted before
the queue path is reached. Expect immediate allocation errors when no fallback
backend remains; check whether another backend should be enabled, warm capacity
should be raised, or the backend `rateLimit` should be relaxed.

Tier fallback activity means all eligible cloud backends were unavailable under the current tier policy or tier data was stale/unknown. Check `uecb_tier_state` first, then validate the Prometheus recording rules and provider budget/free-tier/credit API responses that feed the cache.

Rising `uecb_backend_budget_blocked_total` means operator-set daily/monthly allocation quotas are exhausted for one or more backends. Check `uecb_backend_budget_usage` against configured `maxAllocationsDaily` / `maxAllocationsMonthly`, then either raise the quota, enable a cheaper fallback backend, or wait for the UTC day/month window to reset.

A rising `uecb_backend_estimated_cost_total` for a cloud backend, next to a flat ARC series, means fallback traffic is accumulating the higher estimate. Compare `uecb_backend_estimated_unit_cost` and `uecb_backend_cost_class` before treating the counter as spend. It does not read a cloud billing API.

Saturated capacity means the scheduler has few or no healthy slots available for a pool/backend. Check `maxRunners`, runner cleanup, and whether completed jobs are leaving allocations in `ready` or `reserved`.

Stuck queue depth means allocations are not moving to terminal states. Check the stuck-allocation reaper (`SweepExpired` / `uecb_allocations_reaped_total`), backend cancellation behavior, explicit completion callbacks, and quarantine transitions (`quarantined` -> `expired`). A rising reaped rate usually means finalize callbacks are missing or jobs outlive `job_timeout` + `orphanCleanup.gracePeriod`.

Non-zero `uecb_orphaned_runners` or a jump in `uecb_restart_orphans_total` after a broker restart means the process lost (or could not rehydrate) in-flight allocations while providers still report active runners. With `stateStore.type: memory` this is expected on every restart—switch to `file` or `postgres`, keep `finalize-allocation` in workflow cleanup, and inspect synthetic `restart-orphan-*` capacity holds until they expire.

## Example SLOs

Dispatch latency SLO:

- Objective: 99 percent of successful allocations complete within 60 seconds over 30 days.
- Indicator: `histogram_quantile(0.99, sum by (le) (rate(uecb_allocation_latency_seconds_bucket{result="success"}[30d])))`.
- Per backend: `histogram_quantile(0.95, sum by (le, pool, backend) (rate(uecb_allocation_latency_seconds_bucket{result="success"}[10m])))`.
- Initial alert: `UECBBackendAllocationLatencyHigh`, p95 over 60 seconds for 15 minutes, grouped by pool and backend.

Successful runner completion SLO:

- Objective: 99 percent of allocation attempts reach a usable runner label without broker-side failure over 30 days.
- Indicator: `sum(rate(uecb_allocations_total{result="success"}[30d])) / sum(rate(uecb_allocations_total[30d]))`.
- Per-backend failure ratio: `sum by (pool, backend) (rate(uecb_allocations_total{result="failure"}[10m])) / clamp_min(sum by (pool, backend) (rate(uecb_allocations_total[10m])), 0.001)`.
- Initial alert: `UECBBackendAllocationFailureRateHigh`, failure ratio above 5 percent for 10 minutes, grouped by pool and backend.

Estimated cost is a comparison series, not an SLO. Chart the rate of `uecb_backend_estimated_cost_total` beside the latency and failure panels when ARC-first routing falls back to a cloud backend.

### Kubernetes runner exit evidence

When the existing finished-runner sweep observes a failed Kubernetes pod for
an active allocation, the broker emits `event=runner_exit_diagnostics` before
normal cleanup. Search the existing **broker** log rather than the deleted
runner's log. The record includes the allocation, pool/backend and known
node, the GitHub runner ID if available, and separate fields for the observed
execution job ID and originally requested job ID. `claim_seen` describes the
broker's evidence, not whether GitHub started setup or any job step. Pod and
runner/container state and allowlisted reason, exit code, and image digest are
included when present. Both regular and native DinD sidecars are supported.

This uses the existing broker pod-inventory request and log retention. It
does not fetch container logs, decode or retain environment values or termination
messages, or retain the pod. A pod deleted before the sweep (including by a
GitHub completion callback), lost on node failure, or never reaching a
terminal phase may produce no record. The absence of this event is not proof
that startup succeeded. GitHub setup/step-level evidence is still separate.
