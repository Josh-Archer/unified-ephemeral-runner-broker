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
if [[ -z "${jit_config}" ]]; then
  echo "missing required environment variable: UECB_JIT_CONFIG (the dispatch request's jit_config; set registration: jit on the broker backend)" >&2
  exit 1
fi

RUNNER_VERSION="${RUNNER_VERSION:-2.333.1}"
RUNNER_ROOT="${RUNNER_ROOT:-/runner}"
RUNNER_ARCHIVE="actions-runner-linux-x64-${RUNNER_VERSION}.tar.gz"
RUNNER_URL="https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${RUNNER_ARCHIVE}"

mkdir -p "${RUNNER_ROOT}"
cd "${RUNNER_ROOT}"

if [[ ! -x "${RUNNER_ROOT}/bin/Runner.Listener" ]]; then
  curl -fsSLo "${RUNNER_ARCHIVE}" "${RUNNER_URL}"
  tar -xzf "${RUNNER_ARCHIVE}"
  rm -f "${RUNNER_ARCHIVE}"
fi

# The listener reads this variable, masks it and removes it from the
# environment it gives to job steps.
export ACTIONS_RUNNER_INPUT_JITCONFIG="${jit_config}"
unset jit_config
exec ./run.sh
