# Add a third-party backend

This guide is for a runner controller the broker does not ship. The contract is Adapter SDK v1: `adapter.APIVersion` is `"v1"`. The normative field rules live in [adapter-sdk.md](adapter-sdk.md). This page is the path from that interface to a broker that can call your controller.

The broker does not load out-of-tree Go plugins. You run your own controller and point a built-in external backend's secret at it. The backend name selects broker behavior (dispatch timeout, warm pool eligibility, cost class). The secret URLs select your controller. Always-on warm pools are allowed for `ec2`, `gce`, and ephemeral `azure-vm`, and refused for `codebuild`, `lambda`, `cloud-run`, and `azure-functions`.

Two extension points are different from this guide:

- `arc`, `azure-vm`, `desktop`, and `kubernetes` are built-in adapters with their own provisioning. A named [`driver: kubernetes`](../README.md#shared-in-cluster-pool-kubernetes-backend) target is an extra in-cluster pod backend, not a hook for an arbitrary cloud API.
- Forking the broker to register a new backend type is outside v1. The frozen surface is the adapter interface plus the HTTP contract below.

## What v1 requires

Implement the lifecycle in [adapter-sdk.md](adapter-sdk.md#lifecycle):

| Call | Required behavior |
| --- | --- |
| `Health` | Healthy controllers return `Healthy: true` and a non-zero `Checked` time. |
| `Capacity` | `MaxRunners > 0`. Counters are never negative. Every reserved, launching, warm, and running slot is visible before the mutating call returns. |
| `Reserve` | Keep a non-empty allocation id. Return a non-empty runner label and a zero or future `ExpiresAt`. Reserving an id you already hold returns that reservation and does not take a second slot. |
| `Reserve` when full | Return `ErrCapacityExhausted` (`adapter.IsCapacityExhausted`). Do not keep a slot for the rejected call. |
| `Launch` | Return a non-empty runner label once the runner is started. Do not wait for GitHub registration. `Warm: true` is a warm start. |
| `Cleanup` | Succeed for `canceled`, `expired`, `failed`, and `completed`. A repeat call, including an unknown allocation, returns nil and releases nothing extra. |
| Context | A context that is already canceled returns `context.Canceled` and does not change capacity. |

Run the kit against a fake or local controller. A conformance run reserves real slots up to the controller's free-slot count.

## Path 1 — Go adapter

1. Add a module dependency on this repository (use a `replace` directive until the commit that introduced adapter API v1 is in the release you pin).
2. Implement `adapter.Adapter`. `examples/adapter/mock` is a complete reference, including capacity phases, idempotent reserve, and `ErrCapacityExhausted`.
3. Prove it. Keep `MaxRunners` at or below 4 so exhaustion runs:

```go
func TestAdapterConformance(t *testing.T) {
    adaptertest.RunConformance(t, func(testing.TB) adapter.Adapter {
        return myadapter.New(1)
    }, adaptertest.Options{
        Backend: "my-backend",
        Pool:    "lite",
    })
}
```

4. Serve the broker's HTTP contract with `dispatch.NewHandler`:

```go
func main() {
    handler := dispatch.NewHandler(myadapter.New(4), dispatch.HandlerOptions{
        Token: os.Getenv("UECB_DISPATCH_TOKEN"),
    })
    log.Fatal(http.ListenAndServe(":8080", handler))
}
```

Default routes are `dispatch.PathDispatch` (`/dispatch`), `dispatch.PathCleanup` (`/cleanup`), `dispatch.PathHealth` (`/health`), and `dispatch.PathCapacity` (`/capacity`). The handler maps the broker JSON onto `Reserve` and `Launch`, copies GitHub registration fields into metadata (`github.target_url`, `github.repository`, `github.owner`, `github.organization`, `github.scope_type`, `github.runner_group`), and copies reservation and launch metadata back into the dispatch response. `launch_mode` `warm` sets `LaunchRequest.Warm`. A capacity rejection becomes HTTP 409. Cleanup success is HTTP 204. Unknown JSON fields are ignored.

`examples/adapter/httpdispatch` is this wiring around the mock adapter.

5. Run the HTTP kit against that server:

```go
func TestHTTPConformance(t *testing.T) {
    server := httptest.NewServer(dispatch.NewHandler(myadapter.New(1), dispatch.HandlerOptions{
        Token: "test-token",
    }))
    t.Cleanup(server.Close)
    adaptertest.RunHTTPConformance(t, server.URL, adaptertest.HTTPOptions{
        Token:   "test-token",
        Backend: "my-backend",
    })
}
```

Imports:

```text
github.com/Josh-Archer/unified-ephemeral-runner-broker/pkg/adapter
github.com/Josh-Archer/unified-ephemeral-runner-broker/pkg/adapter/adaptertest
github.com/Josh-Archer/unified-ephemeral-runner-broker/pkg/adapter/dispatch
```

## Path 2 — HTTP controller in any language

Implement the four endpoints yourself. JSON names match `pkg/adapter/dispatch` and the broker's external-dispatch client. Ignore unknown fields.

### Health — `GET health_url`

Return any `2xx` when the controller can accept work. The broker reads the status code only. Send `Authorization: Bearer <dispatch_token>` when the secret sets `dispatch_token`, and read `X-UECB-Backend`.

### Capacity — `GET capacity_url`

```json
{
  "max_runners": 4,
  "active_runners": 1,
  "pending_runners": 0,
  "warm_runners": 1,
  "free_slots": 2
}
```

`free_slots` is optional. When you send it next to `max_runners`, the broker honors the lower ceiling. Conformance requires the counters to move when a dispatch takes or releases a slot. The polling rules (`refreshInterval`, `staleAfter`, `failureMode`) are in [adapter-sdk.md](adapter-sdk.md#publishing-capacity).

### Dispatch — `POST dispatch_url`

```json
{
  "action": "dispatch",
  "backend": "codebuild",
  "allocation_id": "abc123",
  "pool": "lite",
  "runner_label": "uecb-codebuild-abc123",
  "runner_name": "uecb-codebuild-abc123",
  "runner_labels": ["self-hosted", "linux", "x64", "uecb-codebuild-abc123"],
  "requested_labels": ["linux", "x64"],
  "launch_mode": "cold",
  "job_timeout": "15m0s",
  "job_timeout_seconds": 900,
  "github": {
    "scope_type": "repository",
    "owner": "example",
    "repository": "example/repo",
    "target_url": "https://github.com/example/repo",
    "runner_group": ""
  }
}
```

With `registration: jit` on the backend the request also carries `jit_config`; see [Runner registration](#runner-registration).

Start one ephemeral runner registered at `github.target_url` with `runner_labels`. Prefer the broker's `runner_label` unless you must mint your own (with `registration: jit` the broker's label is fixed and a returned label is ignored); return the label the job will target:

```json
{
  "runner_label": "uecb-codebuild-abc123",
  "metadata": {"execution_id": "run-1"},
  "status_url": "https://controller.example/runs/run-1",
  "details_url": "https://controller.example/runs/run-1",
  "execution_id": "run-1"
}
```

The broker's HTTP client budget for `POST /dispatch` covers **Reserve plus Launch only** (20s by default, 90s for the `azure-functions` backend name). Launch must return once the runner process or cloud job is started. Do **not** wait for GitHub registration inside Launch. Registration happens afterward under `registrationTimeout` (default 20m on the broker, overridable per pool and backend). Slow boots that still finish starting within the dispatch budget should raise `registrationTimeout` rather than blocking Launch.

A second dispatch with the same `allocation_id` returns the same `runner_label` and does not take another slot. `launch_mode` `warm` is a warm start. When the controller is full, return HTTP 409 and an `{"error":"..."}` body. Include the word `capacity` in that error. Do not return `2xx` for a rejected reservation.

`job_timeout_seconds` wins when it is positive. The Go bridge also accepts Go duration strings in `job_timeout` (`15m0s`).

### Cleanup — `POST cleanup_url`

```json
{
  "action": "cleanup",
  "backend": "codebuild",
  "allocation_id": "abc123",
  "correlation_id": "corr-1",
  "pool": "lite",
  "runner_label": "uecb-codebuild-abc123",
  "state": "completed",
  "error": "",
  "metadata": {"execution_id": "run-1"}
}
```

Tear down the runner for that allocation. Treat a repeat call and an unknown allocation as success. HTTP `2xx` and `404` are both success to the broker. States you must accept: `canceled`, `expired`, `failed`, `completed`.

### Prove an HTTP controller from Go

`adaptertest.RunHTTPConformance` is the same kit as the Go path. Point it at the controller origin. Set `HTTPOptions.Token` when the controller requires a bearer token. The kit sends `X-UECB-Backend`, checks health, capacity, dispatch, idempotent dispatch, cleanup, capacity accounting, and HTTP 409 when the free slots are exhausted. It skips the exhaustion case when free slots exceed `MaxProbeReservations` (default 4) unless `RequireExhaustion` is set. Shrink the test controller instead of pointing the kit at a large production ceiling.

## Configure the broker

Create the secret in the broker namespace. Values below are placeholders; do not commit a real token.

```bash
kubectl create secret generic uecb-my-backend \
  --from-literal=dispatch_url=https://<YOUR_CONTROLLER_ORIGIN>/dispatch \
  --from-literal=cleanup_url=https://<YOUR_CONTROLLER_ORIGIN>/cleanup \
  --from-literal=health_url=https://<YOUR_CONTROLLER_ORIGIN>/health \
  --from-literal=capacity_url=https://<YOUR_CONTROLLER_ORIGIN>/capacity \
  --from-literal=dispatch_token=<DISPATCH_TOKEN>
```

| Key | Required | Role |
| --- | --- | --- |
| `dispatch_url` | yes | POST target for provision |
| `health_url` | yes when `circuitBreaker` recovery probes run | GET health |
| `dispatch_token` | no | Bearer token for dispatch, health, cleanup, and capacity |
| `cleanup_url` | no | POST target for cancel, expire, and complete. Omit it and the broker releases its own capacity without calling you |
| `capacity_url` | no | GET target for live free-slot routing when `broker.liveCapacity.enabled` is true |

Enable one existing external backend on the `lite` pool and set `secretRef` to that secret. The URLs decide which controller runs. The name decides broker defaults:

| Backend name | Dispatch timeout (Reserve + Launch) | Always-on warm pool |
| --- | --- | --- |
| `ec2`, `gce` | 20s | supported |
| `codebuild`, `lambda`, `cloud-run` | 20s | refused |
| `azure-functions` | 90s | refused |

These dispatch budgets come from the broker's external-dispatch client (`internal/backend/externaldispatch`: 20s default, 90s for `azure-functions`). They apply only to the `POST dispatch_url` round trip. After a successful dispatch, the broker waits up to `registrationTimeout` (default 20m from `broker.registrationTimeout`, overridable per pool and backend) for the runner to appear in GitHub. Use the `azure-functions` backend name when cold start can exceed 20 seconds; the controller behind the secret does not have to be that cloud product. Raise `registrationTimeout` when the runner needs a long time to register after Launch returns.

```yaml
pools:
  - name: lite
    backends:
      codebuild:
        enabled: true
        healthy: true
        maxRunners: 4
        registrationTimeout: 10m
        secretRef: uecb-my-backend
```

`maxRunners` remains the broker's local concurrency ceiling. Live capacity, when enabled, clamps that ceiling to the provider snapshot. `Reserve` rejection for capacity still falls back to another eligible backend for an unpinned request. See [adapter-sdk.md](adapter-sdk.md#publishing-capacity).

The workflow targets the returned `runner_label`. One job, then exit, then honor cleanup.

## Runner registration

Every job step inherits the runner's environment and usually runs as the runner's user. Anything the runner process or its cloud identity can read, a workflow can read. Set `registration: jit` so that no GitHub credential has to be there:

```yaml
pools:
  - name: lite
    backends:
      codebuild:
        enabled: true
        healthy: true
        maxRunners: 4
        registration: jit
        secretRef: uecb-my-backend
```

| `registration` | Who registers the runner | What the launcher needs |
| --- | --- | --- |
| `jit` (recommended) | The broker, with `github.auth.secretRef` | Nothing from GitHub. It starts `./run.sh` with `jit_config` |
| `launcher` (default) | The launcher, from the `github` block | Its own GitHub credential, which must stay out of the job's reach |

In `jit` mode:

- Start the runner with `ACTIONS_RUNNER_INPUT_JITCONFIG` set to `jit_config` (or `./run.sh --jitconfig`; the environment variable keeps it out of the process arguments). Do not run `config.sh`. The published runtime images take the value as `UECB_JIT_CONFIG`.
- Treat `jit_config` as a secret. Do not log it, return it in a response or error, or store it longer than the launch needs.
- `dispatch_url` must use `https`. Plain `http` is accepted only for loopback and in-cluster (`.svc`, `.svc.cluster.local`) hosts, and redirects are not followed.
- The broker deletes the registration when the dispatch fails and when the allocation is cleaned up, with or without `cleanup_url`.
- Give the runner an identity with no access to GitHub credentials or to the secrets of your controller.

The published `launcher`, `cloud-run`, `lambda` and `azure-functions` runtime images work only with `registration: jit`. They refuse to start when a GitHub token or a runner secret reference is in their environment.

### Moving an existing backend to `jit`

1. Upgrade the broker and make sure `github.auth.secretRef` can manage self-hosted runners on the target scope.
2. Change your controller to pass `jit_config` to the runner while the broker still uses `launcher`.
3. Set `registration: jit`. A launcher that ignores `jit_config` and registers with `--replace` keeps working, because it replaces the broker's registration of the same name.
4. Deploy the new runtime image or startup script, then remove the GitHub credential and the identity permissions that read it.

## Checklist

- `adapter.APIVersion` is the version you implemented (`v1`).
- `go test` runs `adaptertest.RunConformance` for a Go adapter, with a small ceiling.
- The process you deploy is `dispatch.NewHandler` or an HTTP implementation of the same routes.
- `adaptertest.RunHTTPConformance` passes against that process, including HTTP 409 when full.
- The secret carries `dispatch_url`, `cleanup_url`, `health_url`, and `capacity_url` for the endpoints you implemented.
- Cleanup is safe to call twice. Capacity counters drop when the runner is gone.
- No broker credentials or dispatch tokens are committed with the controller.
