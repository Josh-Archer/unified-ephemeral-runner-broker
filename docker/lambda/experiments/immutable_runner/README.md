# Offline Lambda runner scratch experiment

This is an opt-in measurement harness, not a deployment path. It does not change
the Lambda handler, image, CI, secrets, costs, permissions, or scheduling. It
never registers a runner or makes an AWS request. Do not run it on a shared
writable mount.

Use the official [Linux x64 runner 2.338.2 release archive][runner], a clean
disposable staging directory, and an already-installed local Debian amd64 image
with Bash, tar and GNU coreutils. Docker must be available through normal local
permissions. Start with the verified archive already present and no contact with
any registry. From this directory:

```sh
set -eu
archive=/absolute/path/to/actions-runner-linux-x64-2.338.2.tar.gz
image=local-debian-image-id-you-have-already-reviewed
printf '%s  %s\n' baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40 "$archive" | sha256sum --check
staging=$(mktemp -d)
trap 'rm -rf -- "$staging"' EXIT
# Staging is outside the 512,000,000-byte scratch mount, like immutable image files.
tar -xzf "$archive" -C "$staging"
chmod a+rx "$staging"
docker run --rm --pull=never --platform linux/amd64 --network none --read-only \
  --user 1000:1000 --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,exec,nosuid,nodev,size=512000000,mode=1777 \
  --mount "type=bind,src=$staging,dst=/opt/runner,readonly" \
  --mount "type=bind,src=$PWD/verify-capped-scratch.sh,dst=/opt/verify.sh,readonly" \
  --entrypoint /bin/bash "$image" /opt/verify.sh
```

The two trials each verify the real Listener version and diagnostic location,
write and compare 64 MiB of synthetic input and 64 MiB of output, and require
scratch to return to zero. The demonstrated offline run used 136,523,776 bytes
at the measurement point each time, with invariant globalization in the test
image because it lacks ICU. The original archive and extracted payload are
228,071,396 and 684,215,501 apparent bytes, respectively.

Copying just the launcher executables did not work: the .NET entry assembly
resolved under the immutable distribution and attempted to create its log
directory there. The experiment copies the coupled `Runner.*` executable,
assembly and metadata files under a real per-invocation bin directory, and links
remaining immutable files. Do not assume this layout is a drop-in production
contract across runner versions.

Still unverified: Ubuntu Lambda base-image compatibility, credential and
registration lifecycle, actual bounded job behavior, timeout/warm reuse cleanup
under Lambda, and zero spend. Any piloting would require immutable checksum-pinned
files in the image, a controlled update policy, and a separately proven
account-wide reservation covering relevant billing and ancillary costs.

[runner]: https://github.com/actions/runner/releases/tag/v2.338.2
