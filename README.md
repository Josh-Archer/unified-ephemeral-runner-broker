# unified-ephemeral-runner-broker

`unified-ephemeral-runner-broker` is a public control plane for allocating one-shot GitHub Actions runners across a unified ephemeral capacity pool.

```mermaid
graph TD
    subgraph "GitHub Actions Workflow"
        Step1[allocate-runner action]
        Step2[Job with dynamic label]
        Step3[finalize-allocation action]
    end

    subgraph "Kubernetes (Broker Namespace)"
        Broker[Broker Service]
        SecretAuth[GitHub App/OIDC Secret]
        SecretBackends[Backend Secrets]
    end

    subgraph "Compute Backends"
        ARC[ARC - Action Runner Controller]
        CB[AWS CodeBuild]
        Lambda[AWS Lambda]
        CR[GCP Cloud Run]
        AF[Azure Functions]
        AVM[Azure VM]
        EC2[AWS EC2]
        GCE[GCP Compute Engine]
    end

    Step1 -- "REST API (Allocation)" --> Broker
    Step3 -- "REST API (Complete)" --> Broker
    Broker -- "K8s API" --> SecretAuth
    Broker -- "K8s API" --> SecretBackends
    
    Broker -- "Native Provisioning" --> ARC
    Broker -- "HTTP Dispatch" --> CB
    Broker -- "HTTP Dispatch" --> Lambda
    Broker -- "HTTP Dispatch" --> CR
    Broker -- "HTTP Dispatch" --> AF
    Broker -- "Static Label" --> AVM
    Broker -- "HTTP Dispatch" --> EC2
    Broker -- "HTTP Dispatch" --> GCE

    ARC -. "Runner Label" .-> Step2
    CB -. "Runner Label" .-> Step2
    Lambda -. "Runner Label" .-> Step2
    CR -. "Runner Label" .-> Step2
    AF -. "Runner Label" .-> Step2
    AVM -. "Runner Label" .-> Step2
    EC2 -. "Runner Label" .-> Step2
    GCE -. "Runner Label" .-> Step2
    Step2 --> Step3
```

V1 models these backends:

- `arc`
- `codebuild`
- `lambda`
- `cloud-run`
- `azure-functions`
- `azure-vm`
- `ec2`
- `gce`

The public repo ships ARC provisioning, a static-label VM adapter for existing Azure VM runners, and generic secret-backed external launcher dispatch for `codebuild`, `lambda`, `cloud-run`, `azure-functions`, `ec2`, and `gce`. Each enabled external backend must point at a real launcher controller through a Kubernetes secret in the broker namespace.

It is intentionally split into two capability pools:

- `full`: ARC only in v1
- `lite`: ARC plus the supported external and VM backends

Default multi-backend scheduling is `round-robin`.

Built-in schedulers:

- `round-robin`
- `weighted-round-robin`

## What This Repo Ships

- A Kubernetes broker service with a small REST API
- Reusable GitHub Actions, `allocate-runner` and `finalize-allocation`
- A frozen public backend adapter SDK v1, with an in-process and HTTP conformance kit ([guide](docs/third-party-backend.md))
- An OCI Helm chart for installation
- Generic provider runner images for `launcher`, `lambda`, `cloud-run`, and `azure-functions`
- A generic Kustomize-facing GitOps consumption path
- Generic infrastructure examples for AWS, GCP, and Azure

## What This Repo Does Not Ship

- Homelab-specific manifests, overlays, or secret-store implementations
- Inline credentials or cloud secrets
- Private runner labels, cluster names, or internal network details
- A public release workflow that can touch self-hosted runners

## High-Level Flow

```mermaid
sequenceDiagram
    participant GH as GitHub Workflow
    participant AR as allocate-runner action
    participant B as Broker
    participant BE as Backend (e.g., ARC/Lambda)
    participant R as Ephemeral Runner
    participant FA as finalize-allocation action

    GH->>AR: Run action
    AR->>B: POST /v1/allocations (OIDC Token)
    B->>B: Validate OIDC & Auth
    B->>B: Capability Filtering
    B->>B: Scheduler Selection
    B->>BE: Dispatch Provisioning
    BE-->>B: Admission OK (Label)
    B-->>AR: Allocation Result (Label)
    AR-->>GH: Set outputs (runner_label, allocation_id)
    
    GH->>R: Run Job on label
    R->>R: Execute Job
    R->>GH: Job Complete
    R->>R: Self-Terminate

    GH->>FA: Cleanup job (if: always)
    FA->>B: POST /v1/allocations/{id}/complete (OIDC Token)
    B->>B: Mark terminal and release capacity
    B-->>FA: Terminal allocation status
```

1. A lightweight workflow step calls `allocate-runner`.
2. The broker selects an eligible backend from the chosen pool.
3. The broker sends the request to the selected backend integration. `codebuild`, `lambda`, `cloud-run`, `azure-functions`, `ec2`, and `gce` dispatch through a secret-backed HTTP controller contract. `azure-vm` returns a configured existing runner label.
4. `job_timeout` is accepted as duration strings like `15m`, with numeric nanoseconds still accepted for backward compatibility.
5. The heavy workflow job runs on that exact label.
6. The runner executes one job and exits.
7. A cleanup job (or step) calls `finalize-allocation` so the broker releases scheduler capacity immediately. If the callback never runs, orphan cleanup remains the fallback.

### Allocation API

Machine-readable reference: [docs/openapi.yaml](docs/openapi.yaml)
(`POST`/`GET` `/v1/allocations`, complete, cancel; OIDC auth and correlation headers).

Allocation endpoints require a GitHub OIDC bearer token. Enabling
`allowUnauthenticated` permits anonymous creation via `POST /v1/allocations`.

| Operation | Method and path | Success response |
| --- | --- | --- |
| Create | `POST /v1/allocations` | `201 Created` when a runner is ready, or `202 Accepted` with a `Retry-After` header when queued |
| Status | `GET /v1/allocations/{id}` | `200 OK` with the current allocation |
| Cancel | `POST /v1/allocations/{id}/cancel` | `200 OK` with the canceled allocation |
| Complete | `POST /v1/allocations/{id}/complete` | `200 OK` with the terminal allocation |

Create requests include a pool and job timeout:

```json
{
  "pool": "full",
  "job_timeout": "15m"
}
```

Every successful operation returns the allocation status. A ready allocation
has this core response shape:

```json
{
  "allocation_id": "alloc-123",
  "correlation_id": "request-123",
  "pool": "full",
  "selected_backend": "arc",
  "runner_label": "uecb-alloc-123",
  "expires_at": "2026-07-17T12:00:00Z",
  "state": "ready"
}
```

Queued allocations use `state: pending`, may omit the runner label until they
are ready, and include `retry_after` in the response body.

Completion callbacks accept these payload forms:

- `{ "state": "completed" }` (default state)
- `{ "state": "completed" | "failed" | "canceled", "reason": "...", "error": "..." }`
- `{ "state": "expired" }`
- `{ "state": "quarantined" }`

Duplicate callbacks for the same terminal state are idempotent and do not
re-release scheduler capacity.

### Workflow finalization pattern

Without an explicit complete callback, active allocations keep consuming
scheduler capacity until orphan expiry. Use `finalize-allocation` in a cleanup
job that always runs after the runner job, including failure and cancellation.

GitHub `job.result` values map deterministically to broker terminal states:

| GitHub `job.result` / action `result` | Broker `state` |
| --- | --- |
| `success` | `completed` |
| `failure` | `failed` |
| `cancelled` / `canceled` | `canceled` |
| `skipped` | `canceled` (capacity still released) |

You can also pass broker states directly (`completed`, `failed`, `canceled`)
via `result` or the explicit `state` input (`state` wins when both are set).

```yaml
permissions:
  id-token: write   # required for broker OIDC unless allow_unauthenticated
  contents: read

jobs:
  allocate:
    runs-on: ubuntu-latest
    outputs:
      allocation_id: ${{ steps.alloc.outputs.allocation_id }}
      runner_label: ${{ steps.alloc.outputs.runner_label }}
    steps:
      - id: alloc
        uses: Josh-Archer/unified-ephemeral-runner-broker/actions/allocate-runner@main
        with:
          broker_url: https://broker.example.com
          pool: lite
          job_timeout: 15m

  work:
    needs: allocate
    runs-on: ${{ needs.allocate.outputs.runner_label }}
    steps:
      - run: echo "heavy job on ephemeral runner"

  # Always finalize so success, failure, and cancellation release capacity.
  finalize:
    needs: [allocate, work]
    if: ${{ always() && needs.allocate.result == 'success' }}
    runs-on: ubuntu-latest
    steps:
      - uses: Josh-Archer/unified-ephemeral-runner-broker/actions/finalize-allocation@main
        with:
          broker_url: https://broker.example.com
          allocation_id: ${{ needs.allocate.outputs.allocation_id }}
          result: ${{ needs.work.result }}
```

Notes:

- Grant `id-token: write` on the finalize job (or workflow) so OIDC matches
  `allocate-runner`. Local/dev brokers may set `allow_unauthenticated: true`.
- Transient HTTP failures (408/429/5xx and network errors) retry with bounded
  exponential backoff (`max_retries`, `initial_backoff_seconds`,
  `max_backoff_seconds`). Permanent failures (400/401/403/404) fail the step
  with an actionable error.
- Duplicate finalize runs for the same terminal state are safe; the broker
  treats them as idempotent and does not double-release capacity.
- If the finalize job cannot run (for example the workflow was deleted mid-run),
  orphan cleanup still reclaims capacity and runner labels after the job-timeout
  TTL—see below.

### Webhook-driven allocation (no explicit allocate/finalize jobs)

Instead of adding an `allocate` job and a finalize job to every workflow, a
pool can opt in to GitHub `workflow_job` webhooks. A `queued` event reserves
capacity through the normal scheduler, budget and admission path; a
`completed` event (including cancelled runs) releases it. Explicit
`POST /v1/allocations` usage is unchanged and pools without `webhookLabels`
are never touched by webhooks.

```yaml
broker:
  queue:
    enabled: true                 # retain webhook demand while all runner slots are full
  githubWebhook:
    secretRef: uecb-github-webhook   # Kubernetes secret; key defaults to webhook_secret
    reconcileInterval: 60s            # queued-job API reconciliation; defaults to 60s
    # secretKey: webhook_secret
    # secret: "..."                  # inline alternative for local testing only
pools:
  - name: full
    webhookLabels: [self-hosted, uecb-full]
    # ...backends as usual
```

Workflows then simply use `runs-on: [self-hosted, uecb-full]`.

Behavior:

- `POST /webhooks/github` verifies `X-Hub-Signature-256` (HMAC-SHA256 over the raw body) and answers `401` for a missing or wrong signature. Only `workflow_job` events with action `queued`, `in_progress` or `completed` are acted on; everything else (including `ping`) is acknowledged with `200` and counted as ignored.
- A job matches a pool when every `runs-on` label is in the pool's `webhookLabels` (case-insensitive) and at least one label is not `self-hosted`. The first matching pool in config order wins; two pools may not share an identical label set.
- On `queued` the allocation is requested with the pool's static labels, so the runner registers with them alongside its unique allocation label, and `workflow_job.id` is recorded on the allocation. A duplicate `queued` for the same job id never creates a second allocation.
- On startup and every `broker.githubWebhook.reconcileInterval` (default `60s`), the leader lists queued workflow runs and jobs in repositories served by webhook-enabled pools. Matching queued jobs are sent through the same actor, repository, pool, admission, and idempotency checks as webhook deliveries, recovering jobs whose webhook was missed during a restart or network outage. The scan is bounded: only `queued` runs are listed (in-progress runs are skipped); every cycle covers runs created in the last hour, and a deep pass over the last 7 days runs at most every 10 minutes. Each cycle spends at most 100 GitHub API calls, checked before every list call together with the rate-limit floor below. While a deep pass is open, 30 calls are reserved for the 1h scan across all repositories. The 1h scan and the deep scan each keep a round-robin cursor that includes the position inside a repository, so the next cycle resumes mid-repository and a large repository cannot starve the others (`uecb_github_reconcile_budget_exhausted_total`). The repository list is cached for 5 minutes. Repository, run, job and runner listings stop at page caps; a truncated reconcile listing logs a warning and increments `uecb_github_reconcile_page_cap_total{listing="repositories"|"runs"|"jobs"}`. The scan stops on broker shutdown and backs off while the GitHub API `X-RateLimit-Remaining` is below 1000 until the limit resets. A still-queued job whose earlier allocation failed is allocated again.
- A Kubernetes backend pinned to one node (`kubernetes.nodeGuard`, `podSpec.nodeName`, or a `kubernetes.io/hostname` nodeSelector) reports zero capacity while that node is NotReady, cordoned, or tainted `NoSchedule`/`NoExecute`. Routing then falls back to ARC or other shared backends, and this holds even when the capacity snapshot is stale under `failureMode: pass-through`.
- With `broker.queue.enabled`, temporary scheduler/provider capacity exhaustion persists matching webhook demand as `pending` and returns `202`. It retries when slots open, survives a durable state-store restart, and expires at its job deadline. Waiting for occupied slots does not consume the backend failure retry budget. Normal API allocations retain their fail-fast capacity behavior.
- On `in_progress` and `completed`, the actual runner name/ID identifies the allocation: GitHub may exchange runners that share labels. Cancellation removes pending demand without deleting another job's runner. Lost events are covered by the [stuck-allocation reaper](#stuck-allocation-reaper-orphan-cleanup).
- Idempotency: deliveries are deduplicated on `X-GitHub-Delivery`. A delivery whose processing failed (`500`) is not remembered, so GitHub redelivery retries it.
- Only the reconciliation leader acts, but no delivery is lost. With `broker.ha` enabled, a replica that does not hold the lease persists the delivery to a durable shared inbox (`uecb_webhook_inbox` in the postgres state store, deduplicated on `X-GitHub-Delivery`) and answers `202`. The leader drains the inbox every 5s (and before handling any direct delivery, to keep `queued`/`completed` ordering); a failed delivery stays queued and is retried every 30s, and entries older than 24h are dropped. If the inbox write itself fails the replica returns `503`. The in-memory delivery cache is per process; job-id lookup in the shared store keeps allocation creation idempotent across restarts.

GitHub setup: in the repository or organization settings add a webhook with
payload URL `https://<broker-host>/webhooks/github`, content type
`application/json`, the same secret as `githubWebhook`, and select only the
**Workflow jobs** event. This route is authenticated by signature, not OIDC,
so expose just `/webhooks/github` to GitHub's hook IP ranges.

Metrics: `uecb_github_webhook_events_received_total{event}` (valid-signature
deliveries), `uecb_github_webhook_events_matched_total{pool,action}` and
`uecb_github_webhook_events_enqueued_total{action}` (queued by a non-leader for the leader), and `uecb_github_webhook_events_ignored_total{reason}` (`unsupported_event`,
`unsupported_action`, `no_matching_pool`, `duplicate_delivery`,
`duplicate_job`, `unknown_job`, `not_leader` (no shared inbox), `enqueue_failed`, `invalid_signature`,
`missing_signature`, `scale_set_listener` (allocate mode owns the pool), and others).

### Runner Scale Set listener (preview)

`broker.scaleSetListener` can take demand from a Runner Scale Set message
session instead of the queued-run scan. It is off by default. `mode: observe`
logs `totalAssignedJobs` against local runners and leaves webhooks and
reconcile in place. `mode: allocate` places the deficit through the normal
tier, quota, and fallback path and, for those pools, stops webhook allocation
and the queued-run scan. Session creation and JIT runner registration are not
in this slice. See [docs/scaleset-listener.md](docs/scaleset-listener.md).

### Stuck-allocation reaper (orphan cleanup)

When finalize never runs (cancelled workflows, lost cleanup jobs), the broker-side
reaper reclaims capacity so stuck allocations cannot hold `maxRunners` forever.

A leader-only background loop (HA-safe under multi-replica postgres) periodically
reaps `reserved`/`ready` allocations past `expires_at` (set from `job_timeout`)
plus optional `gracePeriod`, marks them terminal, releases scheduler capacity,
and invokes provider cleanup hooks when available. Reaps are counted on
`uecb_allocations_reaped_total`.

```yaml
broker:
  orphanCleanup:
    enabled: false
    quarantineTTL: 15m
    gracePeriod: 0s   # wait this long after job_timeout before reaping
```

- `gracePeriod` (default `0s`): extra slack after the allocation deadline before
  capacity is reaped. Use a short grace when finalize may lag slightly past
  `job_timeout`.
- `enabled: false` (default): reaped allocations move directly to `expired`.
- `enabled: true`: reaped allocations move to `quarantined` for `quarantineTTL`
  (or immediately when `0`), then to `expired`. Capacity is released when the
  allocation first enters quarantine/expired.

#### Registration, idle, and claim timeouts

The `registrationTimeout` starts when the broker records `allocation_ready` after a successful launch. The default is `20m`. Set `broker.registrationTimeout` to change the broker-wide default. Override it with `pools[].registrationTimeout`, `pools[].backends.<name>.registrationTimeout`, or the allocation request's `registration_timeout`, in order of increasing precedence. Zero inherits the next default.

Dynamic allocations without registration or claim evidence expire with reason `unregistered`. Static labels (such as pre-registered Azure VMs) expire with reason `unclaimed` if no job claims them in that window. Expiries within the first 60 seconds after launch do not contribute to the registration penalty or circuit breaker. The independent `job_timeout` can elapse first and also covers existing allocations created before the broker stored `ready_at`.

`idleTimeout` (default `10m` when unset, overridable per backend) expires an ephemeral allocation whose runner registered but took no job. The broker deregisters the runner, deletes it, and drops the allocation from `maxRunners` and `crossPoolMaxRunners`. Reason is `idle`. A negative `idleTimeout` disables that reaper. Zero uses the 10 minute default. Static labels keep using `registrationTimeout`. Warm runners keep using `warmTTL`.

A claimed job is not idle. Claim it with the `workflow_job: in_progress` webhook or `POST /v1/allocations/{id}/claim`. `POST /v1/allocations/{id}/register` only records registration. Claimed work stays until `job_timeout` (or an explicit complete or cancel). A Kubernetes runner marked registered because its container is already running is not treated as idle until GitHub reports `busy=false`. `busy=true` claims the allocation instead, so a lost `in_progress` webhook cannot delete a live job.

Expiries are counted on `uecb_allocation_expired_total{pool,backend,reason}` (`unregistered`, `unclaimed`, `idle`, `job_timeout`, `quarantine_ttl_elapsed`). Runners confirmed idle and still holding a cap are `uecb_idle_allocated_runners{pool,backend}` and `uecb_idle_allocated_runner_oldest_seconds{pool,backend}`.

### Durable State Store

The broker keeps allocation state in memory by default. Supported modes:

- `memory` — process-local (default). **Development only:** a process restart
  drops every in-flight allocation. Cloud runners keep running until provider
  timeout or workflow finalize, while the new process can over-admit work.
- `file` — process-local records for single-replica restart recovery. Each
  allocation is its own JSON file next to `path`, so one change does not
  rewrite the others. A legacy single-document snapshot at `path` is imported
  once.
- `postgres` — shared transactional store for multi-replica HA

```yaml
broker:
  stateStore:
    type: file
    path: /var/lib/uecb/allocations.json
```

Multi-replica deployments must use PostgreSQL:

```yaml
broker:
  stateStore:
    type: postgres
    dsnEnv: UECB_STATE_STORE_DSN
  ha:
    leaseTTL: 15s
```

Set `UECB_STATE_STORE_DSN` (or chart `config.broker.stateStore.secretRef`) to a
reachable Postgres DSN. The chart fails when `replicaCount > 1` unless
`stateStore.type` is `postgres`. Background sweeps run under a leader lease so
only one replica drives warm/queue/expiry reconciliation at a time.

On startup the broker:

1. Rehydrates active `reserved`, `ready`, and `warm` allocations into scheduler
   accounting (no-op for empty memory).
2. Quarantines or expires incomplete mid-allocate `reserved` records (no runner
   label), releases capacity, and best-effort cleans up reconstructed labels.
3. For process-local stores, compares provider `Capacity()` with local counts
   and installs short-lived capacity holds plus metrics when a gap suggests
   orphaned cloud runners after restart.

Use `file` or `postgres` whenever cloud backends are enabled in production. See
[docs/architecture.md](docs/architecture.md#failure-mode-in-memory--process-local-restart).

### Allocation Lifecycle Webhooks

Subscribe external systems to allocation lifecycle events (`ready`, `failed`,
`expired`, `completed`, `canceled`, `quarantined`). Each endpoint receives a
signed JSON POST with exponential backoff retries. See
[docs/architecture.md](docs/architecture.md#allocation-lifecycle-webhooks) and
[docs/openapi.yaml](docs/openapi.yaml) for the envelope and signature contract.

```yaml
broker:
  webhooks:
    enabled: true
    timeout: 5s
    maxAttempts: 3
    initialBackoff: 500ms
    maxBackoff: 10s
    endpoints:
      - url: https://hooks.example.com/uecb
        signingSecretRef: uecb-webhook
        # events: []  # empty = all lifecycle events
```

Verify deliveries with HMAC-SHA256 of the raw body using the configured signing
secret. The signature is sent as `X-UECB-Signature: sha256=<hex>`.

### Live Backend Capacity

By default the broker routes using local scheduler accounting and configured
`maxRunners` only. Enable provider-reported capacity so exhausted external
providers are skipped without a config change:

```yaml
broker:
  liveCapacity:
    enabled: true
    refreshInterval: 30s
    staleAfter: 2m
    probeTimeout: 2s
    failureMode: pass-through   # or block
    refreshOnStartup: true
```

HTTP-dispatch backends publish capacity via optional secret key `capacity_url`.
Built-in `arc` implements first-class `Capacity()` (optional `capacity_url` or
configured runner-scale `maxRunners`); `desktop` reports `maxRunners` plus an
optional host probe. SDK adapters implement `Adapter.Capacity`. See
[docs/adapter-sdk.md](docs/adapter-sdk.md#publishing-capacity),
[docs/third-party-backend.md](docs/third-party-backend.md), and
[docs/architecture.md](docs/architecture.md#live-backend-capacity).

### Quality-Aware Auto Backend Selection

Beyond free slots alone, enable quality-aware ranking so unpinned allocations
prefer backends with better historical success rate, lower p95 ready latency,
and fewer recent capacity errors. Pins, capability filters, tier policy, and
live capacity still apply first; provision failure still falls back to other
eligible backends.

```yaml
broker:
  qualityAware:
    enabled: true
    window: 15m
    minSamples: 3
    weights:
      freeSlots: 1
      successRate: 1
      latency: 1
      capacityErrors: 1
```

Selection reasons are exported as `uecb_quality_selection_total` and logged as
`quality_selection` events. See
[docs/architecture.md](docs/architecture.md#quality-aware-auto-backend-selection)
and [docs/observability.md](docs/observability.md).

### ARC-First Routing

In pools with `routingMode: overflow`, unpinned allocations prefer the ARC
backend on the local cluster. If ARC is unavailable, the broker tries other
eligible local backends before cloud. When ARC is saturated,
the broker waits briefly for capacity before falling back. The wait defaults to
2 seconds with a 100 millisecond polling interval; fallback events are logged
with an `arc_fallback` reason. `fallback_reason=unhealthy` means ARC itself is marked
unhealthy; `filtered-by-policy` means ARC is healthy but an admission, tier,
live-capacity or budget filter removed it. `fallback_to` is `cloud` only when a
cloud backend is in the fallback set. Otherwise it is `local`.

```yaml
broker:
  arcFirst:
    saturationWait: 2s
    pollInterval: 100ms
```

Omitting `saturationWait` uses the 2 second default. Set `saturationWait: 0s` to
skip the wait and fall back immediately. Explicitly pinned backend requests
continue to use the requested backend.

### Queued Admission

Queued admission is disabled by default. When enabled, retryable allocation
failures such as open backend circuits or transient provider dispatch failures
are stored as `pending` allocations. Capacity exhaustion and cold-launch rate
limits fail fast instead of entering the queue: rate-limited backends are
skipped in favor of another eligible backend, and the broker returns a direct
error when no backend can admit the request.

```yaml
broker:
  queue:
    enabled: true
    retryAfter: 30s
    maxAttempts: 3
```

`POST /v1/allocations` returns `202 Accepted` with `state: pending` and a
`Retry-After` header for queued allocations. The `allocate-runner` action polls
the allocation until it becomes `ready` or `queue_wait_timeout` expires.

## Project Layout

- `cmd/broker`: broker entrypoint
- `internal/`: broker, scheduler, backend, GitHub, and config packages
- `docker/azure-functions`: published Azure Functions controller and runner container
- `docker/lambda`: published AWS Lambda runner container handler
- `charts/unified-ephemeral-runner-broker`: Helm chart
- `actions/allocate-runner`: public allocate workflow integration surface
- `actions/finalize-allocation`: public complete/finalize workflow integration surface
- `examples/`: generic Terraform and GitOps consumption examples
- `docs/`: architecture notes, security boundary, [adapter SDK v1](docs/adapter-sdk.md), [third-party backend guide](docs/third-party-backend.md), and [OpenAPI](docs/openapi.yaml) for the allocation API
- `observability/`: reusable Prometheus alert rules and Grafana dashboard artifacts
- `pkg/adapter`: public backend adapter SDK v1, external-dispatch HTTP bridge, and conformance test kit

## Public CI and Trusted Release Boundary

This repository is designed for a split trust model:

- Public CI runs on GitHub-hosted runners only
- The trusted `release.yml` workflow publishes immutable releases from GitHub-hosted runners through the `release` environment
- `auto-release.yml` releases every merge to `main` once CI passes: it sets `Chart.yaml` to the next version (patch, or minor for a breaking change) in a commit on `main`, tags it, and starts `release.yml` on that tag, which ends by publishing the GitHub release. Docs, CI, test and chart-version-only merges are skipped; see `scripts/next-release-version.sh`
- Releases never open pull requests in downstream repositories. Consumers can group the Kustomize base ref and image tag in Renovate, then review the matching image digest before merging. The optional [pin helper](scripts/create-gitops-pin-pr.sh) requires an explicit consumer-scoped `GH_TOKEN` and a local manifest based on [the example](config/consumers.example.yaml). It does not update image digests.
- The former private release repository is archived and must stay retired
- Public forks and PRs must never reach self-hosted runners or publish credentials

See [docs/architecture.md](docs/architecture.md) and [docs/security-boundary.md](docs/security-boundary.md) for the full model.

## Quick Start

1. Install the Helm chart with external backends disabled.
2. Create the GitHub auth secret and any enabled backend secrets in the same namespace as the broker.
   The broker validates referenced `secretRef` objects via the Kubernetes API and stays unready until they exist.
   External backend secrets should provide:
   `dispatch_url`: the controller endpoint the broker should call for provision.
   `health_url`: health endpoint used by circuit-breaker recovery probes when the backend enables `circuitBreaker`.
   `dispatch_token`: optional bearer token sent to dispatch, health, and cleanup endpoints.
   `cleanup_url` (optional): controller endpoint the broker POSTs on cancel/expire/release so the provider can tear down runners. When omitted, cleanup is skipped (capacity is still released); when set, launchers should treat cleanup as idempotent (2xx and 404 both OK).
   `capacity_url` (optional): GET endpoint returning provider free-slot JSON for live-capacity routing when `broker.liveCapacity.enabled` is true. See [docs/adapter-sdk.md](docs/adapter-sdk.md#publishing-capacity).
3. Point the `allocate-runner` action at the broker URL. The broker accepts `job_timeout` in the same duration-string format used by the action, for example `15m`.
4. Add a cleanup job that always calls `finalize-allocation` with the allocation ID and the runner job result so capacity is released immediately (see [Workflow finalization pattern](#workflow-finalization-pattern)).
5. Start with the `full` pool or ARC-only `lite` pool. Only enable an external backend after you have supplied a real launcher integration for that platform and the matching `secretRef`.
6. Set `registration: jit` on external backends so the broker registers their runners and no GitHub credential reaches a job. The published runtime images require it. See [Runner registration](docs/third-party-backend.md#runner-registration).

## Broker OIDC Authentication

Allocation requests authenticate with `Authorization: Bearer <token>` using a
GitHub Actions OIDC token. The broker discovers GitHub's JWKS from
`https://token.actions.githubusercontent.com/.well-known/openid-configuration`,
caches signing keys, and accepts only RS256 tokens signed by that issuer.

The token must include:

- `iss`: `https://token.actions.githubusercontent.com`
- `aud`: the configured `broker.api.oidcAudience` value, `uecb-broker` by default
- `sub`: a non-empty GitHub Actions subject such as `repo:OWNER/REPO:ref:...`
- current `exp` and, when present, `nbf` claims

Optional GitHub Actions claims used for authorization and ownership:

- `repository` (`owner/repo`)
- `repository_owner`
- `workflow_ref` / `job_workflow_ref` (retained for future policy)

### Authorization policy (`broker.api.oidcPolicy`)

Authentication alone is not multi-tenant isolation. Configure an allowlist when
the broker is reachable beyond a single trusted tenant:

```yaml
broker:
  api:
    oidcAudience: uecb-broker
    oidcPolicy:
      allowedRepositories:
        - my-org/my-repo
        - my-org/other-*
      allowedOwners:
        - my-org
```

- Empty `allowedRepositories` and `allowedOwners` (default): any **authenticated**
  identity may allocate (backward compatible for single-tenant trusted deploys).
- Non-empty lists: the caller's repository or owner must match at least one entry
  (union). Patterns support a trailing `/*` (or `*`) wildcard.
- Policy denial returns HTTP 403.

### Allocation ownership (IDOR protection)

On allocate, the broker stores the OIDC principal (`subject`, `repository`,
`owner`) on the allocation. Access to an OIDC-owned allocation requires the
same `sub` or a matching `repository` claim. Cross-tenant access returns HTTP 403.
Status, cancel, complete, register, and claim requests without a token receive
HTTP 401 even when `allowUnauthenticated` is true.

Set `broker.allowUnauthenticated: true` only behind a separate trusted network
or gateway boundary. For multi-tenant or internet-exposed brokers, keep
authentication required and set a non-empty `oidcPolicy`.

## Azure Functions Launcher

The published Azure Functions launcher image lives in `docker/azure-functions` and is designed for a Linux custom-container Function App.

- The HTTP dispatch endpoint returns quickly and enqueues the allocation.
- The broker waits up to 90 seconds for the Azure Functions dispatch controller so a cold-started Function App can return its admission response.
- A queue-triggered function execution runs the ephemeral GitHub runner inside the same Function App container, as the unprivileged `uecb-runner` user and with an allowlisted environment, so job steps cannot read the storage connection string or dispatch token. The host must run as root to switch users, and refuses to start a runner otherwise.
- Requires `registration: jit`; no GitHub credential is configured on the Function App.
- A timer-triggered status reaper deletes terminal blobs past TTL and non-terminal blobs past runner timeout + grace so the status container stays bounded without relying only on capacity probes. Capacity GETs still reap opportunistically using the same metadata rules.
- Use a hosting plan that supports long-running non-HTTP executions, such as Premium or Dedicated with `alwaysOn` enabled. The HTTP request still needs to finish quickly even when the runner job itself can run longer.

## Provider Runner Images

The private release lane should publish these OCI images from one immutable source ref:

- `broker`: Kubernetes broker API
- `launcher`: generic one-shot runner launcher
- `cloud-run`: Cloud Run Job runner image built from the generic launcher
- `lambda`: AWS Lambda container runner image with the Lambda runtime handler
- `azure-functions`: Azure Functions dispatch controller and runner image

Environment-specific repositories can mirror images when a provider requires it. For example, AWS Lambda requires the function image to live in ECR, so a private consumer may mirror the published `lambda` image into its own ECR repository while still treating this repo as the image source of truth.

### Image provenance and SBOM verification

The public `Publish Runtime Images` workflow binds SLSA provenance and SPDX SBOM
attestations to each pushed image digest without changing the Lambda Docker v2
single-manifest format. After a release publish, consumers can verify:

```bash
REPO=Josh-Archer/unified-ephemeral-runner-broker

gh attestation verify oci://ghcr.io/josh-archer/uecb-lambda:TAG -R "${REPO}"
gh attestation verify oci://ghcr.io/josh-archer/uecb-lambda:TAG -R "${REPO}" \
  --predicate-type https://spdx.dev/Document/v2.3
```

Copy-paste commands for all three runtime images (and Lambda manifest checks)
are in [docs/image-attestations.md](docs/image-attestations.md).

## GitHub Scope

`github.scope.type` supports:

- `organization`
- `repository`
- `owner`

Repository scope requires `github.scope.owner` and `github.scope.repository`. Organization scope requires `github.scope.organization`.

Owner scope requires `github.scope.owner`. `github.scope.repository` is optional there: it is the default repository for allocations that name none, such as warm runners or unauthenticated callers. Each runner registers on the repository that asked for it: the `repository.full_name` of a `workflow_job` webhook, or the `repository` claim of the caller's OIDC token. Repositories of other owners are refused, and webhook deliveries from them are ignored with reason `foreign_repository`. Use it when the owner is a personal account. Personal accounts have no organization-level runners, so a repository or organization scope cannot serve all of their repositories from one pool. Under owner scope:

- The GitHub App installation (or fallback token) from `github.auth.secretRef` must be able to register runners on every repository that will use the pool.
- Warm runners register on the default repository and are handed only to allocations from that repository. Without a default repository, warm runners are rejected at config load.
- `broker.githubWebhook.allowedActors` limits runners to runs created (`actor`) and started or re-run (`triggering_actor`) by the listed GitHub logins, for example `[Josh-Archer, dependabot[bot], renovate[bot]]`. Pushes and pull requests by anyone else, and re-runs of their runs, are ignored with reason `actor_not_allowed`. `broker.api.oidcPolicy.allowedActors` applies the same check to the allocation API, using the token's `actor` claim.
- A pool's `webhookRepositories` (`owner/repo` or `owner/*`) limits which repositories it serves. A job whose labels match a pool that does not allow its repository falls through to the next matching pool, or is ignored with reason `repository_not_allowed`. Set it on pools whose runners carry privileges meant for one repository, so other repositories under the owner cannot request them by label.
- Webhook allocations use the repository, lower-cased, as their fair-share tenant, so `fairShare.quotas` can cap a single repository.
- Webhook jobs whose code comes from another repository get no runner (ignored with reason `fork_pull_request`). For a `pull_request` from a fork, the fork author writes the workflow, including its `runs-on` labels. The broker reads the job's workflow run (`head_repository`) with its own token. If that lookup fails, the delivery fails instead of allocating. Set `broker.githubWebhook.allowForkPullRequests: true` only if fork code may run on these runners.

### Shared in-cluster pool (`kubernetes` backend)

The `arc` backend only hands out the label of an existing ARC runner scale set, and a scale set registers on one repository or organization. The `kubernetes` backend instead registers one ephemeral runner per allocation on the allocation's resolved scope, then starts a pod for it, so together with owner scope one pool serves every repository. The broker registers the runner with its own token (`generate-jitconfig`). The pod receives only that runner's single-use just-in-time config, never the GitHub token, so a job cannot read credentials for other repositories:

```yaml
github:
  auth:
    mode: github-app
    secretRef: uecb-github-app
    appId: "12345"
    installationId: "67890"
  scope: {type: owner, owner: Josh-Archer}
broker:
  githubWebhook: {secretRef: uecb-github-webhook}
pools:
  - name: full
    labels: [self-hosted, linux, x64, uecb, uecb-full]
    webhookLabels: [self-hosted, uecb-full]
    scheduler: priority-fair-share
    capabilityProfile: full
    fairShare:
      enabled: true
      quotas: {josh-archer/deskquest: 3}
    backends:
      kubernetes:
        enabled: true
        healthy: true
        maxRunners: 6
        capabilities: [cluster-local, docker, privileged]
        kubernetes:
          namespace: arc-runners
          podSpec:
            nodeSelector: {kubernetes.io/arch: amd64}
            containers:
              - name: runner
                env: [{name: DOCKER_HOST, value: unix:///var/run/docker/docker.sock}]
                resources: {requests: {cpu: "1", memory: 2Gi}}
                volumeMounts: [{name: dind-sock, mountPath: /var/run/docker}]
              - name: dind
                image: docker:dind
                args: [dockerd, --host=unix:///var/run/docker/docker.sock]
                securityContext: {privileged: true}
                volumeMounts: [{name: dind-sock, mountPath: /var/run/docker}]
            volumes: [{name: dind-sock, emptyDir: {}}]
```

- `podSpec` is a plain Kubernetes PodSpec used as the template. The broker sets `restartPolicy: Never` and `activeDeadlineSeconds` (job timeout plus `deadlineGrace`, default 10m).
- The broker sets `ACTIONS_RUNNER_INPUT_JITCONFIG` on the container named `runnerContainer` (default `runner`). That container runs `image` (default `ghcr.io/actions/actions-runner:latest`) with command `/home/runner/run.sh` unless the template sets them.
- The JIT config is a pod environment value, so anyone who can read pods in the namespace can see it until the runner has used it. Keep `pods/get` there limited to the broker and admins.
- Protected-main admission can use a separate private GitHub App. Set `github.branchVerifier.secretRef` to its Kubernetes secret (`app_id`, `installation_id`, `private_key`) and `github.branchVerifier.repositories` to the allowed owner/repository names. Install the App on those selected repositories with read-only Contents permission. For each branch check the broker uses an installation token restricted to one repository. The registration credential continues to handle runner and workflow APIs.
- When `github.auth.mode` is `github-app` (the default), the broker mints a short-lived App JWT (`iat` 60s in the past, `exp` at most 10 minutes after `iat`, RS256) and exchanges it at `POST /app/installations/{id}/access_tokens`. The installation token is cached and refreshed about 5 minutes before it expires (GitHub issues these for one hour). A `401` response invalidates the cache, refreshes once, and retries the request. App ID and installation ID come from `github.auth.appId` and `github.auth.installationId` in config; secret keys `app_id` and `installation_id` are used instead when present. The PEM private key is always read from secret key `private_key` in `github.auth.secretRef`. If those App credentials are incomplete, the broker falls back to secret key `github_token` (a PAT) and logs `github auth: token (fallback)` instead of `github auth: app installation <id>`. Token and key material are never logged.
- The broker deletes the runner registration if the pod cannot be created, and again on finalize or reap if the runner never ran a job.
- Jobs from different repositories share the namespace and nodes. Give the pods a service account with no RBAC bindings and `automountServiceAccountToken: false`, and limit privileges to the dind sidecar.
- The broker needs pod `create`, `delete`, `get` and `list` there (`runnerPods.enabled` in the Helm chart).
- Pods are named `uecb-runner-<allocation-id>` and deleted when the allocation finishes or is reaped.
- `Capacity()` counts live pods that can run. Terminating pods, pods on a NotReady node, and Pending pods rejected as Unschedulable do not occupy slots.
- A broker-owned pod that stays `PodScheduled=False` / `Unschedulable` longer than `broker.unschedulableTimeout` (default 2 minutes, measured from the condition's last transition time or the pod's creation) is deleted. Its allocation is released and the workflow job is retried so it can overflow to another backend. Set the timeout to a negative duration to disable the reaper. Only pods with the broker's ownership labels are touched.
- For single-replica brokers, set `kubernetes.ephemeralStorageClass` on targets with Pod-owned scratch claims. Grant the broker `list` on PVCs and core events in the runner namespace. A pending claim in that class with a `ProvisioningFailed` event or an expired provisioning attempt makes the backend unavailable for five minutes. The broker releases affected Pending pods and retries their queued jobs against eligible capacity. After the cooldown, one new runner can probe recovery. The backend reopens when the reaper observes that runner Running. This pause is held in memory and uses the unschedulable reaper's timeout.
- Backends that share required node placement and a required pod anti-affinity topology key count against one shared cap (one runner per pinned hostname when the topology key is `kubernetes.io/hostname`). Set `capacityGroup` and optional `capacityGroupMax` to name a group explicitly. Desktop-style backends without that anti-affinity are not grouped.
- A ResourceQuota rejection is reported as capacity exhaustion, which lets the scheduler fall back to other backends.

#### Runner size classes

Every runner pod from a Kubernetes backend otherwise uses that backend's one `podSpec`. A job can ask for a different CPU, memory, and ephemeral-storage shape with a `runs-on` label:

```yaml
runs-on: [self-hosted, uecb-full, size-large]
```

`size-<name>` selects `broker.sizeClasses.<name>` (`size-large` selects `large`). Matching ignores case. A job may name only one size. With no size label, the class is `default`.

```yaml
broker:
  sizeClasses:
    small:
      runner:
        requests: {cpu: "500m", memory: "1Gi", ephemeral-storage: "8Gi"}
        limits: {cpu: "1", memory: "2Gi", ephemeral-storage: "8Gi"}
      dind:
        requests: {cpu: "250m", memory: "512Mi", ephemeral-storage: "8Gi"}
        limits: {cpu: "1", memory: "1Gi", ephemeral-storage: "8Gi"}
    large:
      runner:
        requests: {cpu: "2", memory: "4Gi", ephemeral-storage: "16Gi"}
        limits: {cpu: "2", memory: "4Gi", ephemeral-storage: "16Gi"}
      dind:
        requests: {cpu: "1", memory: "2Gi", ephemeral-storage: "16Gi"}
        limits: {cpu: "2", memory: "4Gi", ephemeral-storage: "16Gi"}
      backends: [kubernetes-desktop]
```

- Fields that a class sets replace those requests or limits on the actions runner container and on a container named `dind` (a regular container or a native sidecar in `initContainers`). Unset fields stay as the pod template defined them. Other containers are unchanged. The class does not create a dind container that the template omitted.
- `default` is optional. When it is omitted, a job with no size label keeps the pod template exactly, including its resources and pod labels. Configuring `default` applies that shape to unlabeled jobs.
- `backends`, when set, is the only set of backends that may run the class. A pinned backend outside that set fails the allocation. An empty list means every backend in the pool.
- An unknown class, a malformed `size-*` label, or more than one size label fails the allocation before a runner is registered. The API returns `error: unknown_size_class` and the message `unknown runner size class "<name>"`. A `workflow_job` webhook is acknowledged and ignored with reason `unknown_size_class`; the broker log carries the same message. A bad label is not treated as a broker outage, because GitHub does not retry HTTP 500.
- The runner registers with the size label the job asked for, so GitHub will not assign that job to a runner of another class. Unlabeled jobs do not gain a size label. Their registration labels stay the pool labels. A warm runner is reused only when it was registered with the same size label; otherwise the sized job cold-starts. `size-*` is not a pool identity: it is removed before `webhookLabels` matching, and it is rejected in `pools[].labels` and `pools[].webhookLabels`.
- Each pod still counts as one slot against `maxRunners`. Kubernetes packs the sized requests onto the node. A pod that cannot schedule (`Unschedulable`) does not keep that slot past `broker.unschedulableTimeout`. Set `maxRunners` for the largest class the node should run at once, or point a class at a backend with its own limit via `backends`.

Independent Kubernetes targets can share a pool while keeping their capacity and pod ownership separate. Use a non-builtin backend name and `driver: kubernetes`:

```yaml
backends:
  kubernetes-desktop:
    driver: kubernetes
    enabled: true
    healthy: true
    maxRunners: 5
    crossPoolMaxRunners: 5
    capabilities: [cluster-local, docker, privileged]
    kubernetes:
      namespace: runners
      nodeGuard:
        nodeName: desktop-node
        requiredLabels: {example.com/runner-admitted: "true"}
      podLabels: {example.com/evictable: "true"}
      podAnnotations: {example.com/eviction-policy: lossy}
      podSpec:
        containers:
          - name: runner
            resources:
              requests: {cpu: "1", memory: 2Gi}
              limits: {cpu: "1", memory: 2Gi}
```

A named target requires positive `maxRunners` and `crossPoolMaxRunners`. When the same target appears in multiple pools, its `driver`, `kubernetes` settings and cross-pool limit must match. The shared limit bounds concurrent allocations across those pools; capacity counts live pods with that target's backend label (not terminating, not Unschedulable) and clamps its ceiling to the shared limit. Named targets that share required anti-affinity on the same nodes also share a group cap, as described above. Explicit `costClass` still wins; named Kubernetes targets otherwise have the same local cost as the built-in adapter.

`nodeGuard` reads the named Node immediately before registration and during capacity collection. The Node must be Ready, uncordoned, match every required label, and have no `NoSchedule` or `NoExecute` taints. Unknown node or inventory state reports no free slots, and provisioning returns capacity exhaustion before requesting a JIT registration so another eligible backend can be selected. Grant the broker `get` on just that Node with a `resourceNames`-restricted ClusterRole. The broker adds required labels to the pod's node selector and pins the exact node through required affinity, preserving existing affinity constraints. A guarded template cannot set `nodeName`, which would bypass scheduler admission. Labels revoked before scheduling therefore keep the pod pending; eviction of already running pods remains the operator's responsibility.

Optional `podLabels` and `podAnnotations` carry operator metadata such as eviction policy. Broker ownership labels and the repository annotation override conflicting template entries. When adding a guarded target for hardware already used by ARC, first drain or disable that ARC target so the two provisioners do not each consume the hardware's runner allowance.

A pool can set `webhookJobTimeout` (for example `6h`) for jobs received through workflow-job webhooks, since those events do not include the workflow timeout. Zero preserves `broker.defaultJobTimeout`. This setting does not change timeouts on explicit allocation API requests.

Workflows then use `runs-on: [self-hosted, uecb-full]` in every repository, with the webhook set on each repository (or a GitHub App) for **Workflow jobs**. Add a size label to ask for a different pod shape, for example `runs-on: [self-hosted, uecb-full, size-large]`.

## Pool Routing Configuration

Set `pools[].routingMode` to choose how the broker places unpinned allocations after applying backend eligibility and capacity checks.

| `routingMode` | Behavior |
|---|---|
| `overflow` (default) | Prefer ARC, then other local backends. Use cloud capacity once the local lanes are full or unavailable. `broker.arcFirst.saturationWait` controls the grace period for saturated ARC. Existing `scheduler` and `qualityAware` settings still rank candidates within a lane. |
| `round-robin` | Rotate through eligible backends that have free slots. Each backend gets one turn per cycle. |
| `percentage` | Rotate through eligible backends with `pools[].backends.<name>.weight` turns per cycle. Omitted weights or `0` count as one turn. Positive weights can range from 1 to 100. |

The 1 to 100 weight bound also applies to an `overflow` pool that sets `scheduler: weighted-round-robin`, where weights shape the pick within a lane. Other schedulers ignore `weight`, so it is not checked for them.

For example, add the following routing fields to a pool with ARC and CodeBuild to reserve 75% of allocations on ARC and 25% on CodeBuild when both stay eligible and have free slots.

```yaml
pools:
  - name: lite
    routingMode: percentage
    backends:
      arc:
        enabled: true
        healthy: true
        maxRunners: 2
        weight: 3
      codebuild:
        enabled: true
        healthy: true
        maxRunners: 3
        weight: 1
```

Every complete weighted cycle matches the configured ratio exactly. For a partial cycle, the error per backend is less than the total effective weight in allocation counts. The 3:1 split is within one percentage point over at least 400 unpinned allocations on one broker with stable eligibility, free capacity, and successful provisioning. The rotation cursor is per pool and per broker process. Saturation, policy filters, provisioning retries, and restarts can change the observed split.

Both rotation modes use the scheduler ring in place of warm-backend preference, quality ranking, and fair-share load scoring. They retain explicit pins, tenant quotas, priority-based capacity reserves, and the ability to claim a warm runner on the selected backend. The `scheduler` field remains available under `overflow` for round-robin, weighted-round-robin, or priority fair-share scheduling within a lane.

Prometheus exposes `uecb_pool_routing_mode{pool,mode}` as a gauge with value 1 for the active mode. Each backend in the allocation failure capacity matrix includes `routing_mode`.

`hostedOverflow` controls GitHub-hosted overflow separately. Its GitHub Actions minutes check gates that hosted fallback. Pool routing selects among the broker's configured backends.

Set `broker.maxConcurrentRunners: 16` to share one admission limit across
every pool, repository, and backend using the same broker state store.
Reserved, ready, and warm allocations count toward this limit, including
allocations persisted before it was enabled. Pending jobs do not count.
Existing backend limits still constrain eligibility. Capacity matrix rows
show the shared headroom available to each backend and cannot be added together.
Warm handoff currently takes a temporary demand reservation before claiming
the warm runner, so leave headroom for that handoff when enabling prewarm.

Use the same limit on every replica and a shared PostgreSQL store for HA.
Roll out the supporting binary to every replica before activating the limit.
If the fleet starts above the limit, new reservations wait for allocations
to finish. An omitted or zero limit preserves existing behavior.

With a positive limit, GitHub-hosted fallback shares the same limit:

- GitHub fixes `runs-on` when it queues a job, so the broker cannot refuse a
  hosted job. It counts each one instead. A `workflow_job` `queued` event for a
  repository in a pool's `hostedOverflow.repositories` (and not in
  `selfHostedOnlyRepositories`) whose labels are all the pool's `hostedValue`
  takes one slot. The matching `completed` event frees it. The broker cannot
  tell a job routed by the overflow variable from one that names the hosted
  label directly, so both count. If the `completed` event is lost, the leader
  finds out during the queued-job reconcile: it looks up each hold older than
  two minutes at GitHub (at most 10 calls a cycle, each hold at most every five
  minutes) and frees the slot once GitHub reports the job completed or no longer
  has it. A hold that cannot be checked frees its slot after seven hours.
  `uecb_hosted_fallback_holds_active` reports how many hosted jobs hold slots.
- The hosted slots live in the shared state store (a `uecb_hosted_holds` table
  in PostgreSQL) beside allocations, so every replica and every pool sees
  them. They appear in capacity matrix headroom and make new broker
  reservations wait exactly like broker runners do. A hosted job that GitHub
  queued while the fleet was full is still counted, so usage can briefly exceed
  the limit.
- The `hostedOverflow` controller switches a variable to the hosted value only
  while the fleet has a free slot, in addition to its existing backlog and
  GitHub-minutes checks. It restores the self-hosted value as soon as the
  fleet is full, and also when the usage count cannot be read. Jobs queued
  between two reconcile passes can still overshoot the free slots, because
  they are admitted by GitHub rather than the broker.
- Roll out this binary to every replica before relying on it. An older binary
  restores every hosted variable to its self-hosted value while the limit is on
  and does not count hosted jobs.


`lambda` remains backward-compatible with older pinned requests: if the real `lambda` backend is disabled for a pool but `codebuild` is enabled, the broker treats a pinned `lambda` request as `codebuild`.

## Tier-Aware Routing

Tier-aware routing can keep cloud backends from consuming paid capacity once provider free tiers, budgets, or credits are surpassed or close to exhausted. It is disabled by default and reads cached tier decisions during allocation; Prometheus and provider API calls happen outside the allocation path so runner assignment is not delayed by billing APIs.

```yaml
broker:
  tierRouting:
    enabled: true
    refreshInterval: 5m
    staleAfter: 15m
    failureMode: pass-through-round-robin
    fallbackBackends:
      - arc
    prometheus:
      url: https://prometheus.example.invalid
      timeout: 2s
      secretRef: uecb-prometheus
    providers:
      aws-main:
        provider: aws
        mode: free-tier
        secretRef: uecb-aws-billing
    providerRules:
      - name: aws-free-tier
        providerRef: aws-main
        hardLimitRatio: 0.95
        action: disable
pools:
  - name: lite
    backends:
      codebuild:
        tierRules:
          - name: codebuild-free-tier
            providerRef: aws-main
            usageQuery: uecb:backend_usage:ratio{backend="codebuild"}
            burnRateQuery: uecb:backend_usage_burn_rate{backend="codebuild"}
            softLimitRatio: 0.8
            hardLimitRatio: 0.95
            action: observe-only
```

`providerRules` apply one provider budget, free-tier, or credit decision to every matching backend in every pool. The broker maps `aws` to CodeBuild, Lambda, and EC2; `gcp` to Cloud Run and GCE; and `azure` to Azure Functions and Azure VM. Use `backends` on a provider rule when only a subset should be affected.

Supported fallback modes:

- `pass-through-round-robin`: default; unknown or stale tier data does not block builds.
- `block`: fail allocations when tier data is unknown, stale, or over policy.
- `fallback-backends`: route to configured fallback backends such as `arc`.

Use `observe-only` first, then move a provider or backend rule to `deprioritize` or `disable` after validating Prometheus queries and provider snapshots. Pinned requests fail clearly when the requested backend is tier-blocked.

For disk I/O pressure, `runnerLimits` can lower a backend's shared
admission limit across all pools. Each step activates at its `at` ratio and
persists until measured pressure drops below `recoverBelow`. Order the steps
by rising thresholds and falling positive caps. The indicated limit only
reduces capacity available under existing caps.

```yaml
broker:
  tierRouting:
    enabled: true
    prometheus:
      url: https://prometheus.example.invalid
    runnerLimits:
      kubernetes-local:
        usageQuery: 'avg(rate(node_cpu_seconds_total{node="runner-node",mode="iowait"}[5m])) or vector(-1)'
        steps:
          - {at: 0.20, recoverBelow: 0.15, maxRunners: 4}
          - {at: 0.30, recoverBelow: 0.25, maxRunners: 3}
          - {at: 0.40, recoverBelow: 0.35, maxRunners: 2}
          - {at: 0.50, recoverBelow: 0.45, maxRunners: 1}
```

Running jobs and existing warm runners keep their normal lifetimes. Warm
refill pauses during pressure and resumes after recovery.
Failed queries and readings outside 0–1 retain the last decision until
`staleAfter`. A stale or missing decision leaves the configured cap in effect.
Use `or vector(-1)` with a label-free query to distinguish missing telemetry
from a measured zero. The capacity matrix reports exhausted pressure-limited
backends as `pressureLimit(active/limit)`.

For Prometheus-backed tier rules, the no-capacity log and capacity matrix show
the selected rule name, measured value, threshold and the time its state began.
Rules also driven by credit or projected usage are marked `combined-policy`
instead of implying the current usage threshold caused the block. An empty
vector is shown as `no-data`, distinct from a measured zero; it keeps the
existing routing behavior. `uecb_tier_rule_value{backend,rule}` and
`uecb_tier_rule_tripped{backend,rule}` expose fresh measured readings. When the
same backend and rule name occur in multiple pools, the value is the maximum
and tripped is true if any pool is disabled. Missing or stale readings are not
exported. Rule names should be stable operational labels, never secrets; query
text and credentials are not exposed as metric labels.

## GitHub-Hosted Overflow

A pool with `webhookLabels` can send jobs to GitHub-hosted runners while it is backed up. GitHub cannot move a job that is already queued for self-hosted labels, so the broker decides before jobs are queued: it sets a repository Actions variable that the workflows read in `runs-on`.

```yaml
pools:
  - name: shared
    webhookLabels: [self-hosted, uecb-shared]
    hostedOverflow:
      enabled: true
      variable: UECB_SHARED_RUNS_ON
      selfHostedValue: uecb-shared
      hostedValue: ubuntu-latest
      repositories: [Josh-Archer/DeskQuest]
      saturateAfter: 2m   # an allocation waiting this long means the pool is backed up
      recoverAfter: 5m    # no long waits for this long switches back
      budgetRules:        # private repositories switch only while these are under limit
        - name: github-actions-minutes
          usageQuery: max(cloud_budget_actual{cloud="github"} / cloud_budget_limit{cloud="github"})
          hardLimitRatio: 0.95
          action: disable
```

```yaml
jobs:
  build:
    runs-on: ${{ vars.UECB_SHARED_RUNS_ON || 'uecb-shared' }}
```

- **Backed up** means an allocation in the pool has waited `saturateAfter` without a runner picking up its job: queued for capacity, including a webhook or rescue allocation whose backends are all disabled by tier policy, or given a backend whose runner has not registered yet (for example a Pending pod). Tier policy still does not enable a disabled backend.
- **Public repositories** switch whenever the pool is backed up; standard GitHub-hosted runners are free for them.
- **Private repositories** use the account's included minutes, so they switch only while every `budgetRules` entry is under its limit. The rules are evaluated through `broker.tierRouting` under backend `github-hosted`. A missing, stale or unknown reading counts as over budget, and with no rules private repositories never switch.
- The broker writes a variable only when its value changes. It needs the GitHub App **Variables: write** repository permission, and it reads repository visibility once an hour.
- To keep selected managed repositories local, set `selfHostedOnlyRepositories: [Josh-Archer/DeskQuest]` inside `hostedOverflow`. Entries must also appear in `repositories`; matching is case-insensitive. Keep `enabled: true`: the controller restores those repositories to `selfHostedValue` even under backlog, without visibility or billing lookups for them. Other repositories retain normal overflow behavior. Disabling the controller does not reset existing variables.
- Roll out a broker version supporting this field before applying it. Verify the repository variable has returned to its self-hosted label before rerunning blocked jobs; already queued jobs do not move.
- Jobs that need cluster access or self-hosted-only tools should keep a fixed self-hosted `runs-on`.

## Per-Backend Budget and Cost Guardrails

Optional daily/monthly allocation budgets protect free-tier and student backends from retries and stuck runners. Configure per backend; disabled by default.

```yaml
pools:
  - name: lite
    backends:
      lambda:
        enabled: true
        maxRunners: 3
        costClass: 40   # lower is cheaper; used when free slots are equal
        budget:
          enabled: true
          maxAllocationsDaily: 50
          maxAllocationsMonthly: 800
      codebuild:
        enabled: true
        maxRunners: 3
        costClass: 50
        budget:
          enabled: true
          maxAllocationsDaily: 20
```

Behavior:

- Successful ready allocations (cold or warm consume) count against UTC calendar day/month windows.
- Over-budget backends are skipped for unpinned requests; pinned over-budget requests fail with a clear error.
- When only over-budget backends remain, allocation fails fast (not queued).
- Schedulers order candidates by lower `costClass` first so cheaper backends win when free capacity is otherwise equal; RR/WRR still rotate over that order.
- `estimatedCostPerAllocation` is an optional currency-unit estimate of one successful allocation. `0` exports the effective cost class instead. The broker adds that unit to `uecb_backend_estimated_cost_total` on cold and warm success. It is not a cloud bill. See [docs/observability.md](docs/observability.md).
- Counters share the admission-state document (memory/file/postgres) so multi-replica brokers stay aligned. External metrics/cloud sources can be plugged into the budget tracker for reported usage overrides.

This is complementary to [tier-aware routing](#tier-aware-routing) (provider billing APIs) and per-backend `rateLimit` (short cold-launch windows).

## Runtime Backend Admission

Backends can opt into circuit breaking and cold-launch rate limiting. This is separate from static `enabled` and `healthy`: operator config is still the hard source of truth, while circuit state is learned at runtime per `pool/backend`.

The broker opens a circuit after configured timeout-like failures, transport errors, throttling, server errors, allocation expiry, or completion callbacks with `failure_class: wait-timeout`. Open backends are skipped for unpinned requests so another eligible backend can run the job; pinned requests fail fast.

```yaml
pools:
  - name: lite
    backends:
      azure-vm:
        enabled: true
        healthy: true
        maxRunners: 1
        runnerLabel: replace-with-private-azure-vm-runner-label
        circuitBreaker:
          enabled: true
          failureThreshold: 1
          evaluationWindow: 5m
          openDuration: 2m
          probeInterval: 30s
          probeTimeout: 10s
          recoverySuccessThreshold: 1
```

`rateLimit` applies only to cold provisioning attempts. Warm runner reuse is
not rate limited, and each cold launch attempt consumes a permit even if the
allocation is later canceled or fails downstream. When a cold backend is
rate-limited, the broker tries another eligible backend; if none can run the
allocation, the request fails fast with a rate-limit fallback exhaustion error
instead of waiting in the queue.

### Allocation failure capacity snapshot

A rejected `POST /v1/allocations` returns `capacity_snapshot`, one entry per
backend of the pool, so a caller can tell why each backend could not take the
job:

| `status` | Meaning |
|---|---|
| `available` | Enabled, admitted, and has free slots. |
| `disabled` | `enabled: false` in config. |
| `exhausted` | Enabled but every slot is in use; `reason` names the cap, e.g. `maxRunners(1/1)`, `crossPoolMaxRunners(10/10)`, `capacityGroup(2/2)`. |
| `rate-limited` | Launch permits for the window are used; `retry_at` is the window reset. |
| `tier-blocked`, `budget-exceeded` | A tier rule or budget blocks the backend; `reason` carries the rule message. |
| `circuit-open` | The circuit breaker switched the backend off after failures; `reason` names the failure class and `retry_at` the next probe. |
| `quarantined` | Runners from the backend never registered, so it is skipped while another backend can serve; `retry_at` ends the cooldown. |
| `unhealthy`, `node-unavailable`, `provider-full`, `provider-ceiling` | Health or live-capacity signals. |

`reason`, `circuit_state` (`closed`, `open`, `half-open`; only for backends
with `circuitBreaker.enabled`) and `retry_at` are optional. Clients must
tolerate their absence and unknown `status` values.

Unlike circuit-open or tier-policy rejections, rate limiting can still redirect
a pinned request to another eligible backend. Pinning remains a preference for
the first cold-launch attempt, not a guarantee that a rate-limited backend will
be retried in place.

## Warm Capacity

Backend pools can keep idle registered runners ready for **ARC, Kubernetes, and VM** backends: builtin `arc` and `kubernetes`, any `driver: kubernetes` alias, `ec2`, `gce`, and ephemeral `azure-vm` (a `secretRef` launcher and no `azureVM` block).

Always-on warm is refused for serverless / job backends (`lambda`, `azure-functions`, `cloud-run`, `codebuild`). A config that sets `warmMin` or `warmMax` above 0 on those backends fails validation with an error that names the pool and the backend; that pool is disabled and the rest of the broker still starts. Managed `azure-vm` (named physical runners) and static-label `azure-vm` are also refused, because a warm hold would either double-count the machines or reuse one label. `desktop` is not warm-provisionable.

Warm behavior is configured per backend:

- `warmMin`: minimum number of idle registered runners to keep for the backend.
- `warmMax`: maximum number of idle registered runners to keep for the backend.
- `warmTTL`: how long a warm allocation stays idle before recycle.
- `warmSchedule` (optional): calendar windows when warm targets apply. Outside every window the effective target is zero so capacity can stay cold off-hours. Serverless backends do not start warm runners from a schedule.

Warm allocations are created only for warm-capable backends that are enabled and healthy. Kubernetes and `driver: kubernetes` aliases start the runner pod and JIT-register it before a job arrives. EC2, GCE, and ephemeral azure-vm dispatch `launch_mode: warm` to the launcher and hold the registration. Consuming a warm runner replenishes back to `warmMin` without passing `warmMax`, `maxRunners`, or `crossPoolMaxRunners`. Setting warm back to 0 recycles the idle runners. A durable state store restores the warm set on restart.

```yaml
pools:
  - name: full
    backends:
      kubernetes-primary:
        driver: kubernetes
        enabled: true
        maxRunners: 3
        crossPoolMaxRunners: 3
        warmMin: 1
        warmMax: 1
        warmTTL: 15m
        kubernetes:
          namespace: arc-runners
      ec2:
        enabled: true
        maxRunners: 2
        warmMin: 1
        warmMax: 1
        warmTTL: 15m
        secretRef: uecb-ec2
        # Optional: warm only during weekday CI hours.
        # warmSchedule:
        #   timezone: America/New_York
        #   windows:
        #     - days: [mon, tue, wed, thu, fri]
        #       start: "08:00"
        #       end: "18:00"
        #       warmMin: 1
        #       warmMax: 1
```

When warm capacity exists:

- auto (unpinned) selection prefers a backend that already holds idle warm capacity;
- the broker consumes an available warm slot before provisioning cold on that backend;
- idle warm runners are recycled on TTL expiry, schedule off-window, or capacity policy changes;
- warm capacity consumes active runner quota while in warm state;
- with `broker.liveCapacity.enabled`, warm refill respects provider `Capacity()` / `free_slots` so pre-warm does not intentionally overrun live headroom.

If a warm slot is unavailable or expired, the broker falls back to cold launch as before.

### Cost controls

Warm runners are **billed while idle** by the cloud provider (function instances, containers, or VMs held ready). Treat warm size as a cost dial:

| Control | Effect |
|---------|--------|
| `warmMin: 0` / `warmMax: 0` | Disable warm for a backend without disabling the backend |
| `warmMax` | Hard cap on concurrent idle warm runners |
| `warmTTL` | Recycle idle warm slots so long-lived idle cost is bounded |
| `warmSchedule` | Keep warm only during known CI windows; drain outside windows |
| `maxRunners` | Global ceiling shared by warm + active jobs |
| Live capacity | When enabled, warm growth stops when provider free slots are exhausted |
| Tier routing | Warm refill is skipped when the backend is tier-blocked |

**Guidance**

- Serverless lanes (`lambda`, `azure-functions`, `cloud-run`, `codebuild`) stay cold. `warmMin` / `warmMax` above 0 is a config error.
- Prefer schedule windows over always-on warm for VM backends when traffic is business-hours CI.
- Keep `warmMax` small (1–2) unless p95 allocate→ready smoke shows cold starts dominating UX.
- Monitor `uecb_launch_latency_seconds{launch_mode="warm"|"cold"}` and provider spend; shrink warm if idle cost exceeds latency benefit.

Use warm pools where VM or runner-pod cold-start latency dominates. Keep `warmMin` inside `maxRunners`.

### Priority And Fair-Share Scheduling

Pools can opt into tenant- and lane-aware dispatch with `fairShare.enabled`. Fair-share **composes** with the pool's backend scheduler (`round-robin` or `weighted-round-robin`):

1. **Tenant admission** — enforce optional per-tenant `quotas` (repo, workflow label, or other queue identity), track active usage by tenant and priority class.
2. **Soft reserves** — optional `softReserves` hold slots on each backend for higher-weight lanes so concurrent low-priority load cannot fill `maxRunners` and starve deploy/PR gates.
3. **Fair-share ranking** — prefer backends with lower active load and lower active usage for the requesting tenant; higher priority classes reduce the tenant penalty when capacity is available.
4. **Backend pick** — among backends with equal fair-share scores and free capacity, select using the pool scheduler. With `weighted-round-robin`, backend `weight` values still shape selection; with `round-robin`, each eligible backend gets one slot.

#### Priority rules

| Rule | Behavior |
|------|----------|
| `priorityClasses` weights | Higher weight = higher lane (example: `deploy: 3` > `pr: 2` > `smoke: 1`). Built-in defaults: `high=2`, `normal=1` (and empty). |
| Soft reserve admission | For a request, `effectiveMax = maxRunners - sum(softReserves[class] where weight(class) > weight(request))`. Lower lanes cannot use those slots. |
| Higher lane access | Protected classes still see the full `maxRunners` budget (soft reserves do not shrink their own capacity). |
| Tenant quotas | Hard concurrent caps per `tenant` string across backends in the pool. |
| No preemption | Active runners are never cancelled for a higher lane; soft reserves only shape *new* admissions. |

Recommended configuration (lane priorities + soft reserve + tenant fair-share):

```yaml
pools:
  - name: lite
    scheduler: weighted-round-robin   # weights apply when fair-share scores tie
    fairShare:
      enabled: true
      priorityClasses:                # lane / risk tiers (home-style deploy > pr > smoke)
        smoke: 1
        pr: 2
        deploy: 3
        normal: 1                     # aliases still accepted
        high: 2
      softReserves:                   # hold slots so low lanes cannot starve high
        deploy: 1
        pr: 1
      quotas:                         # optional hard caps on concurrent active allocations
        noisy-team: 4
        release: 20
    backends:
      arc:
        enabled: true
        maxRunners: 4
        weight: 3
      codebuild:
        enabled: true
        maxRunners: 4
        weight: 2
```

With `maxRunners: 4`, `softReserves.deploy: 1`, and `softReserves.pr: 1`, smoke traffic can use at most 2 slots per backend while deploy and pr can still admit into the held capacity.

Allocation requests may include:

- `tenant`: queue, team, repo, or workflow owner used for fair-share accounting and optional quotas
- `priority_class`: lane / priority class such as `deploy`, `pr`, `smoke`, `normal`, or `high`

Fair-share does not preempt active runners. Allocations without a tenant use the `default` tenant bucket. Optional `fairShare.quotas` reject new reservations for a tenant once its concurrent active count reaches the configured limit (other tenants are unaffected). Soft reserves require `fairShare.enabled: true`.

`usageWindow` and `starvationAfter` are reserved config keys and are not applied yet.

#### Config surface (single path)

| Knob | Role |
|------|------|
| `pools[].fairShare.enabled: true` | **Recommended** enable path for tenant/priority admission and ranking |
| `pools[].fairShare.priorityClasses` | Named lane weights (`deploy` / `pr` / `smoke` or `high` / `normal`) |
| `pools[].fairShare.softReserves` | Soft-held slots per higher lane so low-priority load cannot block them |
| `pools[].fairShare.quotas` | Optional hard concurrent caps keyed by `tenant` (repo/workflow label) |
| `pools[].scheduler: weighted-round-robin` / `round-robin` | Backend selection among equal fair-share scores (weights only for WRR) |
| `pools[].scheduler: priority-fair-share` | Standalone fair-share backend pick (no weight expansion); same shared scheduler instance as `fairShare.enabled` |

Prefer `fairShare.enabled` plus `weighted-round-robin` or `round-robin`. Setting `scheduler: priority-fair-share` alone is equivalent to fair-share ranking without WRR weight expansion.

```yaml
- uses: ./actions/allocate-runner
  with:
    broker_url: https://broker.example.com
    pool: lite
    tenant: release
    priority_class: deploy
```

## Capability-Aware Routing

Jobs can further narrow backend selection with optional capability filters on the allocation request:

- `required_capabilities`: every listed tag must be advertised by the backend
- `excluded_capabilities`: none of the listed tags may be advertised by the backend
- Capability matching is case-insensitive and uses normalized string tags
- Platform dimensions: `os:linux` / `os:windows` / `os:macos` and `arch:amd64` / `arch:arm64` (aliases such as `windows`, `arm64`, and `x64` expand automatically)
- The `allocate-runner` action also accepts first-class `os` and `arch` inputs that merge into `required_capabilities`
- If neither field is set, broker behavior is unchanged

Capability filtering happens before the pool scheduler runs. The scheduler registry stays unchanged and only sees the eligible backends that remain after filtering.

Full schema and alias table: [docs/capabilities.md](docs/capabilities.md). Example workflow: [examples/workflows/platform-routing.yml](examples/workflows/platform-routing.yml).

Backend capability tags are configured per pool:

```yaml
pools:
  - name: lite
    scheduler: weighted-round-robin
    backends:
      arc:
        enabled: true
        maxRunners: 2
        capabilities:
          - os:linux
          - arch:amd64
          - cluster-local
          - docker
          - region:local
      codebuild:
        enabled: true
        maxRunners: 3
        capabilities:
          - os:linux
          - arch:amd64
          - docker
          - region:aws-us-east-1
      azure-vm:
        enabled: true
        maxRunners: 1
        runnerLabel: replace-with-private-azure-vm-runner-label
        capabilities:
          - os:linux
          - arch:amd64
          - docker
          - privileged
          - vm
          - cloud:azure
      cloud-run:
        enabled: true
        maxRunners: 2
        capabilities:
          - os:linux
          - arch:amd64
          - region:gcp-us-central1
```

Examples:

- Cluster-local routing:

```yaml
- uses: ./actions/allocate-runner
  with:
    broker_url: https://broker.example.com
    pool: lite
    required_capabilities: cluster-local
```

- Docker-capable routing:

```yaml
- uses: ./actions/allocate-runner
  with:
    broker_url: https://broker.example.com
    pool: lite
    required_capabilities: docker
```

This excludes serverless-only backends such as `lambda`, `cloud-run`, and `azure-functions` unless an environment explicitly advertises Docker support for those backends.

- Windows + arm64 routing:

```yaml
- uses: ./actions/allocate-runner
  with:
    broker_url: https://broker.example.com
    pool: lite
    os: windows
    arch: arm64
```

Equivalent capability tags: `required_capabilities: os:windows,arch:arm64` (or aliases `windows,arm64`). Default backends advertise Linux/amd64 only; enable and tag a Windows/arm64 backend (for example a dedicated VM label) before using this filter.

- GPU routing:

```yaml
- uses: ./actions/allocate-runner
  with:
    broker_url: https://broker.example.com
    pool: lite
    required_capabilities: gpu
```

This requires at least one backend in the selected pool to advertise `gpu`, for example an ARC template or cloud backend dedicated to GPU jobs.

- Region-specific routing:

```yaml
- uses: ./actions/allocate-runner
  with:
    broker_url: https://broker.example.com
    pool: lite
    required_capabilities: region:aws-us-east-1
    excluded_capabilities: cluster-local
```

If no backend matches the requested capability filters, the broker rejects the allocation request before scheduling.

## Observability

The broker exposes Prometheus metrics on `/metrics`, optional OpenTelemetry traces (OTLP/HTTP), and a shared `X-Correlation-ID` model across HTTP responses, allocation responses, structured lifecycle logs, and span attributes. Metric labels and span attributes use only operational dimensions (pool, backend, result, launch mode, state)—never repository, subject, owner, or secrets.

The reusable pack includes:

- `observability/grafana-dashboard.json`
- `observability/prometheus-rules.yaml`
- `observability/prometheus-scrape-example.yaml`
- `observability/otel-collector-config.yaml`
- [docs/observability.md](docs/observability.md)

Enable Prometheus scrape annotations, the per-backend SLO dashboard, and OTLP export from Helm:

```yaml
observability:
  prometheus:
    scrape: true
  dashboard:
    enabled: true
  slo:
    enabled: true
  otel:
    enabled: true
    endpoint: otel-collector.observability.svc.cluster.local:4318
```

The chart publishes ConfigMap `<release>-slo-dashboard` (`grafana_dashboard: "1"`) and ConfigMap `<release>-slo-rules` with per-backend allocation latency and failure alerts. Set `observability.slo.prometheusOperator: true` to emit a `PrometheusRule` instead. The same dashboard JSON is `observability/grafana-dashboard.json`.

The pack observes allocate, backend dispatch, finalize, cancel, and estimated cost without changing scheduling behavior. Estimated cost uses `estimatedCostPerAllocation` when set and the effective cost class otherwise.

## License

Apache-2.0

Existing allocation clients may retain the logical backend name `arc` while
migrating its physical implementation with `driver: kubernetes`. Configure the
same driver in every pool using that name. The target then creates JIT runner
pods, enforces Kubernetes capacity and owns cleanup; the legacy label-only ARC
adapter is replaced. This preserves explicit backend pins and ARC-first
selection without changing consuming workflows.

For the staged queue-free Azure runner backend, see [Azure Container Apps Jobs](docs/azure-container-apps-jobs.md).

For per-backend allowance and evidence checks, see [Service-scoped cloud admission](docs/service-scoped-admission.md).
