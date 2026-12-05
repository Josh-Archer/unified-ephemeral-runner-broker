"""Dedicated Lambda Tiny bootstrap. Never download a runner at invocation time."""
import os
from pathlib import Path

from tiny_immutable_layout import prepare_immutable_runner

_IMAGE_RUNNER = Path("/opt/uecb/immutable-runner")
_ACCEPTED_ENV = (
    "AWS_DEFAULT_REGION", "AWS_REGION", "DEBIAN_FRONTEND", "HTTP_PROXY", "HTTPS_PROXY",
    "LANG", "LC_ALL", "NODE_MAJOR", "NO_PROXY", "PATH", "SSL_CERT_DIR", "SSL_CERT_FILE",
    "TZ", "http_proxy", "https_proxy", "no_proxy",
)


def start(source, destination, environ):
    jit = environ.get("UECB_JIT_CONFIG")
    version = environ.get("RUNNER_VERSION")
    if not jit or not version:
        raise ValueError("Lambda Tiny requires a JIT envelope and runner version")

    root = prepare_immutable_runner(source, destination, version)
    run_script = root / "run.sh"
    if not os.access(run_script, os.X_OK) or not os.access(root / "bin" / "Runner.Listener", os.X_OK):
        raise ValueError("Pinned runner is not executable")
    transient = root / "tmp"
    transient.mkdir(mode=0o700)
    child_env = {name: environ[name] for name in _ACCEPTED_ENV if environ.get(name)}
    child_env.update({
        "ACTIONS_RUNNER_INPUT_JITCONFIG": jit,
        "HOME": str(root),
        "TMPDIR": str(transient),
        "UECB_PROVIDER": "lambda-tiny",
    })
    os.chdir(root)
    os.execve(str(run_script), [str(run_script)], child_env)


if __name__ == "__main__":
    start(_IMAGE_RUNNER, Path(os.environ["RUNNER_ROOT"]), os.environ)
