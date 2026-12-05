# Standalone Lambda Tiny prototype

Source and a disposable, no-push image build only. Nothing here enables an
AWS function, changes the current Lambda runner, or publishes a runner image.
It is not a CodeBuild runtime.

The PR check assembles the in-tree Lambda runtime and Tiny fragment from the
reviewed checkout, without reading any access-controlled registry package. It
installs the SHA-256-pinned Linux x64 Actions runner at image build time. The dedicated
bootstrap stages only the writable runner components in invocation-local
scratch and requires JIT input. It never falls back to downloading a runtime
or to PAT registration. The original handler, image, and release matrix are
unchanged; the example and PR-validation workflow are not release triggers.

The offline CI check runs the real container with no network, read-only root,
512,000,000 bytes of scratch, 1,024 MiB memory, and a 0.6 CPU Docker limit. It
runs the pinned Listener version check with a synthetic 128 MiB workspace,
twice. It also invokes the stock Lambda handler with a deliberately wrong
runner version to verify that the actual installed Tiny bootstrap rejects it
before attempting GitHub registration and removes invocation scratch.
That is not a registered GitHub runner, Lambda invocation, or cost proof.

Before any live canary, require exact JIT-only identity and job assignment,
actual timeout and warm-reuse cleanup, in-job scratch and runtime measurements,
and room for AWS compute, requests, ECR, logs, status writes, and egress. The
included 512 MB scratch allocation does not establish those other allowances.
Run the first job only as a separately approved, short, cache-free and
artifact-free trusted shell check.

## Explicit release (approval required)

The separate **Publish Lambda Tiny Runtime** workflow stages publication to the
new private-by-default `ghcr.io/josh-archer/uecb-lambda-tiny` package using
only this repository's `GITHUB_TOKEN`. It never runs on merge, a tag push,
or a regular UECB release. Before first dispatch, the owner must approve
creation and the access/visibility of this distinct package, and set repo
variable `UECB_LAMBDA_TINY_PUBLISH_APPROVED=true`. If an existing private
package at that exact name is not already linked, the owner must grant the
UECB repository write access under that package's Manage Actions access.
Do not add a PAT or broaden any legacy package's permissions.

Only the repository owner can dispatch or rerun this job on protected `main`. Supply a new Tiny-specific semantic
version (such as `v0.1.0`) and the exact reviewed 40-character main commit
as `source_commit`. If main advanced, review the new commit before retrying.
The job reruns the bounded, networkless runtime smoke before logging in. It
pushes that tested image, checks its registry config ID and single Docker v2
manifest, attaches source provenance and an SPDX SBOM by digest, then checks
that the tag still matches the manifest digest. Use only the digest in the
job's successful summary, not a mutable tag. Existing tags are not overwritten;
a failure after publication may leave an incomplete tag that must not be used.
If the registry cannot prove tag absence, stop and investigate without
weakening the check. Unset the approval variable once the release is done.

This publishes to GitHub Packages only. AWS Lambda needs an ECR image in the
function's region. The ECR digest, AWS layout/limits, and a genuine isolated
Tiny CI run remain separate deployment work. This workflow neither publishes
to ECR nor enables any runner backend or adds provider credentials.
