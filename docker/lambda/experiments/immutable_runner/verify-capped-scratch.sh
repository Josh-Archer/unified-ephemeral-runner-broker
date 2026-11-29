#!/usr/bin/env bash
set -euo pipefail
ulimit -c 0
export HOME=/tmp
# This cached Debian probe lacks ICU; invariant mode is test-only.
export DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1
test "$(df -B1 --output=size /tmp | tail -1 | tr -d ' ')" = 512000000
trial() (
  local root n f
  root=$(mktemp -d /tmp/invocation.XXXXXX)
  trap 'rm -rf -- "$root"' EXIT
  mkdir "$root/bin" "$root/_work"
  for n in config.sh env.sh run.sh run-helper.sh.template; do cp "/opt/runner/$n" "$root/$n"; done
  for f in /opt/runner/bin/*; do n=${f##*/}; case "$n" in Runner.*) cp "$f" "$root/bin/$n";; *) ln -s "$f" "$root/bin/$n";; esac; done
  ln -s /opt/runner/externals "$root/externals"
  test "$(cd "$root"; ./bin/Runner.Listener --version)" = 2.338.2
  test -d "$root/_diag"
  test ! -e /opt/runner/_diag
  dd if=/dev/zero of="$root/_work/checkout.bin" bs=1M count=64 status=none
  cp "$root/_work/checkout.bin" "$root/_work/generated.bin"
  cmp "$root/_work/checkout.bin" "$root/_work/generated.bin"
  df -B1 /tmp | tail -1
  rm -rf -- "$root"
  test -z "$(find /tmp -maxdepth 1 -name 'invocation.*' -print -quit)"
)
trial
trial
test "$(df -B1 --output=used /tmp | tail -1 | tr -d ' ')" = 0
echo 'scratch returned to zero'
