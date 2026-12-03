# Separate Tiny image, based on the signed, JIT-only Lambda runtime.
FROM ghcr.io/josh-archer/unified-ephemeral-runner-broker/lambda:v0.3.8@sha256:d99a3bc49c71fbe51034de94543dd5136bcb75be74377ed12753eb222926a8c6
ARG TARGETARCH=amd64
RUN test "${TARGETARCH}" = "amd64" \
    && mkdir -p /opt/uecb/immutable-runner \
    && curl --proto '=https' -fsSL -o /tmp/uecb-actions-runner.tar.gz \
      https://github.com/actions/runner/releases/download/v2.338.2/actions-runner-linux-x64-2.338.2.tar.gz \
    && echo 'baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40  /tmp/uecb-actions-runner.tar.gz' | sha256sum -c - \
    && tar -xzf /tmp/uecb-actions-runner.tar.gz -C /opt/uecb/immutable-runner \
    && rm /tmp/uecb-actions-runner.tar.gz \
    && printf '%s\n' 2.338.2 > /opt/uecb/immutable-runner/.uecb-runner-version \
    && chmod -R a+rX /opt/uecb/immutable-runner
COPY examples/lambda-tiny/tiny_immutable_layout.py examples/lambda-tiny/tiny_immutable_entrypoint.py /opt/uecb/
COPY examples/lambda-tiny/tiny_immutable_entrypoint.sh /bootstrap/tiny-immutable-entrypoint.sh
RUN ln -sfn /bootstrap/tiny-immutable-entrypoint.sh /opt/uecb/runner-entrypoint.sh
