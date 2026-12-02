# Azure Container Apps Jobs (staged)

`azure-container-apps-jobs` is separate from `azure-functions` and `azure-vm`.
It uses a pre-existing Manual Consumption Job with the ARM start and execution
APIs. Nothing polls a storage queue while idle. This change does not create an
Azure resource, change the existing Functions service, or enable a backend.
Broker validation deliberately rejects `enabled: true` until subscription-wide
allocated vCPU- and GiB-seconds can be reserved before start. An allocation
count or average observed CPU utilization cannot establish that free capacity.

## Staged contract

Under a trusted short shell pool:

```yaml
backends:
  azure-container-apps-jobs:
    enabled: false
    healthy: false
    maxRunners: 1
    maxJobDuration: 8m
    capabilities: [shell, os:linux, arch:amd64]
    registration: jit
    secretRef: uecb-azure-container-apps-jobs
```

The broker-only Secret defines `subscription_id`, `resource_group`,
`job_name`, `tenant_id`, `client_id`, `federated_token_file` (projected Azure
workload identity JWT under `/var/run/secrets/azure/tokens/`),
`runner_image` (published public GHCR digest for
`ghcr.io/josh-archer/uecb-azure-container-apps-job`), and
`trusted_repositories` (comma-separated exact GitHub owner/repo values).
There is no shared Azure client secret or GitHub PAT in the runner.
Configure GitHub runner group/workflow policies to block external PR jobs;
a repository allowlist is not a substitute for workflow trust.

The pre-existing Job must have one container named `runner` on the
`Consumption` profile with 1 vCPU, 2 GiB, Manual trigger, one completion and
one parallel replica, zero retries, and a 600-second replica timeout. Keep the
image's default entrypoint and leave environment overrides, volumes, registry
secrets, jobs secrets and identity off. Do not attach Azure Monitor log
destinations, networking components or other resources that incur costs.
The broker reads the Job shape before every start. It builds a fixed execution
template rather than accepting workflow overrides, and passes only a one-time
GitHub JIT config to the non-root runner.

Grant the broker identity only job read/start and execution read/stop
permissions scoped to the specific Job. Avoid the generic Job Operator role:
its wildcard includes access to job secrets. ARM execution records may contain
the per-execution JIT input, so grant execution read only to identities you
trust with that one-time value. Do not log ARM request or response bodies.

An ambiguous response isn’t retried, and that broker process withholds new
launches for the bounded execution timeout. The eventual real rollout needs
a shared durable reservation before POST, including ambiguous outcomes and
broker restarts, and fresh authoritative subscription-wide account readings
before each admission. Do not treat the local hold as that shared ledger.
