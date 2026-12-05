"""Exercise the actual image and handler without AWS, GitHub or credentials."""
import os
import shutil
import subprocess
import sys
import tempfile
import types
from pathlib import Path

sys.path.insert(0, "/var/task")
sys.path.insert(0, "/opt/uecb")
sys.modules["boto3"] = types.SimpleNamespace(resource=lambda _: None)

import handler  # noqa: E402
from tiny_immutable_layout import prepare_immutable_runner  # noqa: E402

BASELINE = 512_000_000
CHUNK_SIZE = 64 * 1024 * 1024
SOURCE = Path("/opt/uecb/immutable-runner")


def verify_listener_and_workspace():
    assert shutil.disk_usage("/tmp").total == BASELINE
    for _ in range(2):
        with tempfile.TemporaryDirectory(dir="/tmp") as work:
            root = prepare_immutable_runner(SOURCE, Path(work) / "runner", "2.338.2")
            output = subprocess.check_output(
                ["./bin/Runner.Listener", "--version"],
                cwd=root,
                env={"HOME": str(root), "PATH": "/usr/bin:/bin"},
                timeout=20,
                text=True,
            )
            assert output.strip() == "2.338.2", output
            assert (root / "_diag").is_dir()
            assert not (SOURCE / "_diag").exists()
            workdir = root / "_work"
            command = ["dd", "if=/dev/zero", "of=input.dat", "bs=1M", "count=64", "status=none"]
            subprocess.run(command, cwd=workdir, check=True, timeout=20)
            shutil.copyfile(workdir / "input.dat", workdir / "output.dat")
            assert (workdir / "output.dat").stat().st_size == CHUNK_SIZE
            used = shutil.disk_usage("/tmp").used
            print(f"immutable layout with synthetic workspace: {used} scratch bytes")
            assert used < 250_000_000
        assert shutil.disk_usage("/tmp").used == 0


def verify_actual_handler_uses_dedicated_bootstrap():
    updates = []
    handler._merge_status = lambda _execution_id, **kwargs: updates.append(kwargs)
    # Force a benign bootstrap failure before any runner connects. This goes
    # through handler._run_runner, the installed Tiny shim, and its own Python
    # entrypoint. The legacy launcher does not emit the expected failure.
    os.environ["RUNNER_VERSION"] = "fixture-wrong-version"
    try:
        handler.lambda_handler({"execution_id": "tiny-layout-fixture", "jit_config": "inert-fixture"}, None)
    except RuntimeError as error:
        assert str(error) == "Runner execution failed", error
    else:
        raise AssertionError("Unexpected successful invocation")
    assert [update["status"] for update in updates] == ["IN_PROGRESS", "FAILED"]
    error = updates[-1]["error"]["message"]
    assert "Immutable runner version mismatch" in error, error
    assert "inert-fixture" not in error
    assert not Path("/tmp/uecb-lambda-tiny-layout-fixture").exists()
    assert shutil.disk_usage("/tmp").used == 0


if __name__ == "__main__":
    verify_listener_and_workspace()
    verify_actual_handler_uses_dedicated_bootstrap()
