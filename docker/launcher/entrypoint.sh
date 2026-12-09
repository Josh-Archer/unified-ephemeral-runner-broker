#!/usr/bin/env bash
# Runs one ephemeral GitHub Actions runner from a just-in-time (JIT) runner
# configuration that the broker minted (backends[].registration: jit).
#
# Every job step inherits the runner's environment and runs as the same user,
# so this launcher accepts no GitHub credential. The JIT configuration
# registers exactly one runner for one job.
set -euo pipefail

forbidden_vars=(
  GITHUB_TOKEN
  GITHUB_PAT
  GH_TOKEN
  GH_ENTERPRISE_TOKEN
  UECB_GITHUB_PAT
  GITHUB_APP_PRIVATE_KEY
  RUNNER_GITHUB_APP_SECRET_ARN
  RUNNER_PAT_SECRET_ARN
)
for name in "${forbidden_vars[@]}"; do
  if [[ -n "${!name:-}" ]]; then
    echo "refusing to start: ${name} would be exposed to every job step; remove it and set registration: jit on the broker backend" >&2
    exit 1
  fi
done

jit_config="${UECB_JIT_CONFIG:-${ACTIONS_RUNNER_INPUT_JITCONFIG:-}}"
unset UECB_JIT_CONFIG ACTIONS_RUNNER_INPUT_JITCONFIG
bound=false
if [[ -n "${UECB_BOUND_JIT_CONFIG+x}" || -n "${UECB_EXPECTED_JOB_ID+x}" ]]; then
  if [[ -n "${jit_config}" || -z "${UECB_BOUND_JIT_CONFIG:-}" ||
        ! "${UECB_EXPECTED_JOB_ID:-}" =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ||
        "${UECB_EXPECTED_JOB_ID}" == 00000000-0000-0000-0000-000000000000 ]]; then
    echo "incomplete or mixed bound registration" >&2
    exit 1
  fi
  jit_config="${UECB_BOUND_JIT_CONFIG}"
  unset UECB_BOUND_JIT_CONFIG UECB_VERIFIED_JOB_ID
  bound=true
fi
if [[ -z "${jit_config}" ]]; then
  echo "missing required environment variable: UECB_JIT_CONFIG (the dispatch request's jit_config; set registration: jit on the broker backend)" >&2
  exit 1
fi

RUNNER_VERSION="${RUNNER_VERSION:-2.333.1}"
RUNNER_ROOT="${RUNNER_ROOT:-/runner}"
if [[ "${bound}" == true ]]; then
  # The frame guard and archive checksum are reviewed together.
  [[ "${RUNNER_VERSION}" == 2.338.2 ]] || { echo "unsupported bound runner version" >&2; exit 1; }
  RUNNER_ROOT="$(mktemp -d)"
fi
RUNNER_ARCHIVE="actions-runner-linux-x64-${RUNNER_VERSION}.tar.gz"
RUNNER_URL="https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${RUNNER_ARCHIVE}"

mkdir -p "${RUNNER_ROOT}"
cd "${RUNNER_ROOT}"

# Cloud Run keeps /tmp on a different filesystem from the job workspace
# under ${RUNNER_ROOT}/_work. Python tempfile and similar tools follow
# TMPDIR, and a cross-device link or rename trips jobs that expect
# same-filesystem publish.
if [[ "${UECB_PROVIDER:-}" == "cloud-run" ]]; then
  runner_tmp="${RUNNER_ROOT}/tmp"
  mkdir -p "${runner_tmp}"
  export TMPDIR="${runner_tmp}"
  export RUNNER_TEMP="${runner_tmp}"
fi

if [[ ! -x "${RUNNER_ROOT}/bin/Runner.Listener" ]]; then
  curl -fsSLo "${RUNNER_ARCHIVE}" "${RUNNER_URL}"
  if [[ "${bound}" == true ]]; then
    printf '%s  %s\n' baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40 "${RUNNER_ARCHIVE}" | sha256sum --check --status
  fi
  tar -xzf "${RUNNER_ARCHIVE}"
  rm -f "${RUNNER_ARCHIVE}"
fi

# The listener reads this variable, masks it and removes it from the
# environment it gives to job steps.
export ACTIONS_RUNNER_INPUT_JITCONFIG="${jit_config}"
unset jit_config
if [[ "${bound}" == true ]]; then
  mv bin/Runner.Worker bin/Runner.Worker.stock
  install -m 0755 /bootstrap/bound_worker.py bin/Runner.Worker
  # An update request ends this one-shot container. Never restart on an
  # updated version whose worker has not been guarded.
  exec ./bin/Runner.Listener run
fi
exec ./run.sh
