# Share a rolling cloud launch cap

A backend can set `rateLimit.rollingDayStarts` to bound **attempted** starts
over the previous 24 hours, independently of the short rate window and
successful-allocation budgets. Each reservation is persisted before contacting
the provider and is not refunded on failure, cancellation, or ambiguous
acceptance. An omitted group uses the existing per-pool, per-backend ledger.

To share a cap across cloud providers, put the qualified workloads in the
same broker pool and use one matching `rollingDayStartGroup` and positive
`rollingDayStarts` on each enabled remote backend. Example configuration
fragment (disabled until separately qualified):

```yaml
pools:
  - name: shell-large-cloud-overflow
    backends:
      cloud-run:
        enabled: false
        rateLimit:
          rollingDayStartGroup: large-overflow
          rollingDayStarts: 5
      codebuild:
        enabled: false
        rateLimit:
          rollingDayStartGroup: large-overflow
          rollingDayStarts: 5
```

Only cold serverless cloud backends can enter this group. Every enabled
remote backend must join the one group or be disabled; local backends do not
consume these permits and GitHub-hosted overflow cannot be combined with it.
The name and pool scope the ledger, so keep both stable across rollouts:
a different pool or group has a separate counter. Use the single-writer File
store and keep its rolling-start sidecar on persistent storage. Verify any
prior per-backend attempts have aged out before switching an active lane to
a new group key. PostgreSQL support is not implied. This cap neither
activates a backend nor proves any provider's free-tier headroom.
