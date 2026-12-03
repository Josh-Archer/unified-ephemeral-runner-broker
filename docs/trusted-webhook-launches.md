# Exact workflow authorization for webhook launches

Optional `webhookWorkflowTrust` rules restrict a cold webhook pool to exact
same-repository jobs from the current protected `main` commit. Omit the field
to keep existing behavior. Example pool fragment:

```yaml
webhookLabels: [self-hosted, protected-canary]
webhookRepositories: [example/repository]
webhookWorkflowTrust:
  rules:
    - repository: example/repository
      path: .github/workflows/canary.yml
      job: Protected verification
      event: workflow_dispatch
```

Rules match the exact GitHub workflow file path, job display name, repository,
and `push` or `workflow_dispatch` event. Audit the protected workflow for a
unique job display name. The job and workflow run must be on their first attempt,
with matching IDs, head SHA and current protected main branch; both original
and triggering actors must be the repository owner and satisfy existing global
actor restrictions. GitHub job, run and branch metadata must be readable under
the existing installation permissions; missing or conflicting evidence cannot
launch a runner. No Actions variables, API token rules, or runner permissions
are changed. Direct allocations into a gated pool are refused. At capacity, the
broker waits for normal GitHub rediscovery and re-reads the metadata; it does
not replay an old authorization from a persisted pending allocation.
Gated pools cannot have warm backends, runner scale sets, or hosted overflow.

**Launch authorization is not execution assignment.** GitHub may dispatch
another matching queued job to a runner registered with shared webhook labels.
Do not treat this option alone as isolating what code a runner executes. Before
using a gated pool as an execution boundary, also enforce exact workflow runner
restrictions in GitHub or use allocation-specific routing with a verified job
binding. No pool uses this option by default.
