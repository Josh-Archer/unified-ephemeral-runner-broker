# Cloud Build free-tier integration contract

Cloud Build is **not a launchable broker backend**. Configuration reserves
`gcp-cloud-build`; enabling it fails startup validation. This change only
provides a tested, offline admission calculation for a future adapter.

Google currently offers 2,500 build minutes monthly per **billing account**
for the default pool's `e2-standard-2` (`E2_STANDARD_2`) machine. Private
pools, other machine types, network egress and other services are not covered
by that compute allowance. See [Cloud Build pricing](https://cloud.google.com/build/pricing).
Billing export [does not guarantee delivery latency](https://docs.cloud.google.com/billing/docs/how-to/export-data-bigquery-tables);
an observed low usage value does not fence other projects or submissions.

The first candidate is one short no-Docker trusted job, no private pool,
bounded queue and execution time, no paid fallback. The queue is not billed,
but a queued build must not move the reserved work into a different billing
period. Reserve execution plus verified billable startup/teardown padding,
rounded up to seconds, against an externally verified remaining allowance.
The gate's minimum padding is policy, not proof of Google's maximum billable
overhead. The exact billing window is supplied by a trusted accounting source,
not inferred from a runner's UTC date.

Activation requires all of the following independently reviewed:

- Account-wide attribution, current eligibility, exclusive launch control or
  strictly accounted concurrent consumers, and no project-only/lagged substitute.
- One persistent atomic per-account ledger covering all adapters/replicas.
  Reserve before provider create with immutable allocation identity; never
  retry or release an ambiguous create, and retain holds through cancellation
  until an authoritative terminal receipt reconciles the billed maximum.
- A provider adapter that enforces exact eligible shape, same verified billing
  account and project, no overrides/triggers/paid fallback, and provider-side
  acceptance deadlines. It must never send after proof expiry or across windows.
- Truthful zero spending proof for logs, egress, default disk, registry/storage,
  encryption and all other ancillary services used by the approved job.

No egress or Cloud Build requests are exercised by these tests.
