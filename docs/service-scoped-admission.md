# Service-scoped cloud admission

Use `broker.tierRouting.backendAdmissionChecks` when a cold backend needs to
prove its own free allowance before accepting a job. The exact backend key is
the same key used in `pools[].backends`. A check is shared across every pool
that can route to that backend; a pool cannot opt out.

For example, these recording rules are placeholders for independently
verified evidence, not metrics the broker supplies:

```yaml
broker:
  tierRouting:
    enabled: true
    prometheus:
      url: http://prometheus:9090
    backendAdmissionChecks:
      azure-functions:
        - name: consumption-grant
          query: scalar(local_aca_consumption_admission_safe)
        - name: supporting-services
          query: scalar(local_aca_supporting_services_admission_safe)
      cloud-run:
        - name: cloud-run-grant
          query: scalar(local_cloud_run_admission_safe)
```

Each check must have a unique name within its backend and return a complete Prometheus scalar
with value 1. Missing, ambiguous, false, or failed checks block only
that backend. A pinned allocation does not fall back to another service.
Automatic routing may still select other already-allowed backends. Existing
pool-level `freshPressureQuery`, cost/tier rules, launch caps, and budget
reservations still apply; a service check is not a billing override.
These checks require an enabled Prometheus tier router and cold-only backends,
so warm-pool replenishment cannot launch outside the allocation check.

Define the evidence per provider billing scope, SKU and allowance window.
Assert source freshness inside the query; the evaluation timestamp does not
prove the source was refreshed. Use fresh provider or Prometheus evidence
first; include pending usage and a
worst-case job reservation, and require independent evidence for extras such
as queue, storage, logging, and egress. Do not make absent usage equal zero or
treat consumption telemetry as billable allocation. A whole-subscription
Azure cost sample can be a separate safety policy, but VM charges are not
usage of the Container Apps grant. An exporter that only reports cost cannot
prove grant headroom.
