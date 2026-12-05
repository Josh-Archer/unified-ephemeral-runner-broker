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

## Cloud Run worker assignment

A trusted pool with an enabled Cloud Run backend requires `registration: jit`
and registration on the repository that requested the job. After launch
admission, the broker re-reads the queued workflow job, follows its linked
same-repository check run, and verifies the GitHub Actions app, head SHA,
name, and nonzero external UUID. The existing installation needs Checks read
access. An unavailable read stops registration.

The provider must accept the distinct `dispatch-bound-job` action and pass
`bound_jit_config` and `expected_job_id` only as `UECB_BOUND_JIT_CONFIG` and
`UECB_EXPECTED_JOB_ID` to the compatible Cloud Run image. A legacy controller
must reject this action. Keep its normal JIT credential input empty. The
bound launcher verifies the SHA256 of the Linux x64 v2.338.2 Actions runner,
wraps its worker, and starts its listener once. Before starting the stock
worker the wrapper reads the first anonymous-pipe message from the listener
and compares its job GUID to the admitted check UUID. It refuses missing,
ambiguous, malformed and differing assignments before job setup. Matching
frames and subsequent cancellation messages pass through to the stock
worker. On a match the wrapper prints the verified UUID and supplies it to
the stock worker as `UECB_VERIFIED_JOB_ID` so a trusted step can record it
alongside the provider execution ID.
No GitHub API credential or new service-account role goes to the runner.

GitHub documents `external_id` as app-provided. Equality to the listener's
job GUID must be qualified against the installed runner release. Before
enabling the route, verify the exact approved check UUID appears in the
worker acceptance marker for a controlled job on the correct execution,
then check that the job completed on that runner. Keep a first-attempt
budget and fail closed if that correlation stops working. Public GitHub
labels alone cannot restrict where a job executes. The worker check applies
to the Cloud Run image; other providers need their own execution boundary.

The runner wire format is versioned with the [Actions listener channel](https://github.com/actions/runner/blob/v2.338.2/src/Runner.Common/ProcessChannel.cs)
and [message framing](https://github.com/actions/runner/blob/v2.338.2/src/Runner.Common/StreamString.cs).
Keep the same File store, pool, backend, and rolling-cap key to preserve
attempts across release rollouts. See [shared rolling caps](shared-rolling-cloud-cap.md).
