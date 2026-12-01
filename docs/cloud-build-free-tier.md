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

## Dark lifecycle port

The Go package also contains an unregistered lifecycle client for the exact
`https://cloudbuild.googleapis.com/v1/projects/{project}/locations/{location}/builds`
origin and paths, using an injected bearer token source. It creates only a
pinned image invocation with no caller-controlled command, source, artifacts,
logs sink, or worker pool. The dedicated service account is bound to the
configured project. No JIT credential transport or controller ingress is
included yet.

Before its single create attempt, submit requires an atomic callback that
stores the account hold and request digest and permanently fences that attempt
across retries. There is no documented create idempotency key or absolute
server-side accept-by deadline. The client cutoff and disabled redirect
following are defense in depth, not a guarantee of server acceptance time.
Lost create acknowledgements are reconciled by a bounded lookup that can prove
a unique positive match by immutable attempt tag in the same project and
location. Missing, truncated, or ambiguous lookup results cannot authorize
resubmission. Cancel verifies scope first and never settles a hold.

Tests inject a fake HTTP transport and mock atomic claim. They do not prove
Google response behavior, service-account scope, provider deadline, arbitrary
egress safety, or persistent atomic accounting; configuration still rejects
activation. A production adapter must verify those boundaries, forbid transport
or proxy retry of create, and rule out generic paid fallback on uncertainty.

The dark controller handoff translates the exact account-window proof and
canonical wire digest to the Cloud Build reservation store, then claims the
attempt once. The returned database-clock absolute cutoff cannot widen the
client's local cutoff; it is checked again after token resolution just before
submission. An expired or failed handoff does not trigger a retry or refund.

No registration credential is sent in Build configuration, image arguments,
environment, substitutions, metadata or logs. A future runtime must prove the
worker's provider identity and exact build/attempt ownership before allowing
one short-lived, single-use fetch of that job's JIT registration material. An
arbitrary worker identity that can replay an attempt tag is not enough. Keep
activation disabled unless egress and this credential boundary can be proved
without adding paid storage, logging or secret services.

The offline fixed-image adapter now pairs the lifecycle with the reviewed
account window and durable one-shot claim. After a lost create acknowledgement,
a separate read-only observer requires a unique attempt match and verifies it
with an exact build GET. Observation never settles or releases the full hold.
Neither this positive provider receipt nor a terminal status authorizes a
runner to receive a GitHub credential. This adapter is still unregistered.

The worker claim prototype additionally requires independently attested,
short-lived evidence for the exact executing build and its immutable,
attempt-specific service-account subject, plus a direct provider readback
showing that build is working under the expected account. An account token,
email, metadata-supplied build ID or attempt tag alone cannot satisfy the
gate. The optional PostgreSQL claim is unique by attempt, provider build and
principal, and does not open a registration endpoint or call GitHub. Until a
production verifier and exclusively controlled build principal are proven,
there is no way for a live caller to reach this path.

The Google identity stage verifies an RS256 service-account ID token against
the fixed Google signing-key endpoint (no redirect), then requires an
independent exclusive identity lease and a separate provider build readback.
The audience is isolated by exact provider build and attempt. A fresh,
correctly signed Google service-account token still cannot prove which build
is using a shared account. There is no live source for an exclusive lease:
the deployment must establish unique build principals and prevent all other
token minting or assignment before this registration path can be exposed.

The worker gate also checks the exact read-back build program against the
request digest already stored with the hold. It removes only documented
provider output fields, verifies the one pinned step, and compares the
canonical remaining request, including image, account, timeout, queue TTL
and billed options. Extra source, runtime overrides, private pools or
unknown fields cannot authorize the claim. This check fails closed if
Google normalizes or omits a request field; check real response compatibility
before opening any registration path. A matching request still does not
prove exclusive service-account assignment or zero cost.
