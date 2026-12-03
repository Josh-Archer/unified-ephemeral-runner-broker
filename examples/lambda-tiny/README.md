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
