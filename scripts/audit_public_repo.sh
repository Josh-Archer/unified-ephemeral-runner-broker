#!/usr/bin/env bash
set -euo pipefail

denylist=(
  "archer.casa"
  "home-gh-runner"
  "homelab"
  "vaultwarden-webhook"
  "ops/arc-github-secret"
  "Josh-Archer/home"
)

status=0
for needle in "${denylist[@]}"; do
  # config/consumers.yaml is the release pin manifest. It has to name the
  # consumer repository, so that one token is ignored in that one file.
  # Every other denylist token is still rejected there.
  excludes=(':!scripts/audit_public_repo.sh')
  if [[ "${needle}" == "Josh-Archer/home" ]]; then
    excludes+=(':!config/consumers.yaml')
  fi
  if git grep -n "${needle}" -- . "${excludes[@]}"; then
    echo "Found forbidden token: ${needle}" >&2
    status=1
  fi
done

exit "${status}"

