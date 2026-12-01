import json
import logging
import os
import shutil
import signal
import subprocess
import time
import traceback
from pathlib import Path

import boto3


logger = logging.getLogger(__name__)
dynamodb = boto3.resource("dynamodb")
RUNNER_ENTRYPOINT = "/opt/uecb/runner-entrypoint.sh"


def _table():
    return dynamodb.Table(os.environ["STATUS_TABLE"])


def _merge_status(execution_id, **changes):
    table = _table()
    existing = table.get_item(Key={"execution_id": execution_id}).get("Item", {"execution_id": execution_id})
    existing.update(changes)
    existing["ttl"] = int(time.time()) + 86400
    table.put_item(Item=existing)
    # Allowlist the handler's status value. The record can contain runner output
    # and configuration, including fields carried over from previous writes.
    logger.info(json.dumps({"event": "runner_status_updated", "status": changes["status"]}))


# Everything the runner gets from the function's environment. Job steps inherit
# the runner's environment, so the execution role's credentials, the Lambda
# runtime variables and any configured secret references stay out of it.
RUNNER_ENV_ALLOWLIST = (
    "AWS_DEFAULT_REGION",
    "AWS_REGION",
    "DEBIAN_FRONTEND",
    "HOME",
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "LANG",
    "LC_ALL",
    "NO_PROXY",
    "NODE_MAJOR",
    "PATH",
    "SSL_CERT_DIR",
    "SSL_CERT_FILE",
    "TZ",
    "http_proxy",
    "https_proxy",
    "no_proxy",
)


def _runner_environment(jit_config, work_root):
    env = {name: os.environ[name] for name in RUNNER_ENV_ALLOWLIST if os.environ.get(name)}
    env.update(
        {
            "UECB_JIT_CONFIG": jit_config,
            "RUNNER_ROOT": str(work_root / "runner"),
            "RUNNER_VERSION": os.environ.get("RUNNER_VERSION", "2.333.1"),
            "RUNNER_ALLOW_RUNASROOT": "1",
            "UECB_PROVIDER": "lambda",
        }
    )
    return env


def _run_runner(env, work_root, log_file):
    """Run the entrypoint in its own process group and leave nothing behind.

    A warm sandbox serves later invocations, so processes a job left running
    must not outlive it.
    """
    process = subprocess.Popen(
        ["bash", RUNNER_ENTRYPOINT],
        cwd=str(work_root),
        env=env,
        stdout=log_file,
        stderr=subprocess.STDOUT,
        start_new_session=True,
    )
    try:
        return process.wait()
    finally:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass


def _tail(path, limit=120):
    if not path.exists():
        return ""
    lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
    return "\n".join(lines[-limit:])


def lambda_handler(event, _context):
    execution_id = str(event.get("execution_id") or "").strip()
    if not execution_id:
        raise ValueError("execution_id is required")

    jit_config = str(event.get("jit_config") or "").strip()
    if not jit_config:
        raise ValueError("jit_config is required; set registration: jit on the broker backend")

    details_url = str(event.get("details_url") or "").strip()
    work_root = Path(f"/tmp/uecb-lambda-{execution_id}")
    log_path = work_root / "runner.log"
    shutil.rmtree(work_root, ignore_errors=True)
    work_root.mkdir(parents=True, exist_ok=True)

    def log_tail():
        return _tail(log_path).replace(jit_config, "***")

    try:
        _merge_status(
            execution_id,
            provider="lambda",
            status="IN_PROGRESS",
            complete=False,
            details_url=details_url,
            metadata={
                "function_name": os.environ.get("AWS_LAMBDA_FUNCTION_NAME", ""),
                "region": os.environ.get("AWS_REGION", ""),
            },
            started_at=int(time.time()),
        )

        env = _runner_environment(jit_config, work_root)
        with log_path.open("w", encoding="utf-8") as log_file:
            returncode = _run_runner(env, work_root, log_file)

        if returncode != 0:
            raise RuntimeError(log_tail() or f"runner exited with status {returncode}")

        _merge_status(
            execution_id,
            status="SUCCEEDED",
            complete=True,
            success=True,
            finished_at=int(time.time()),
        )
        return {"ok": True, "execution_id": execution_id}
    except Exception as exc:
        message = log_tail() or "".join(traceback.format_exception_only(type(exc), exc)).strip()
        try:
            _merge_status(
                execution_id,
                status="FAILED",
                complete=True,
                success=False,
                error={"message": message},
                finished_at=int(time.time()),
            )
        except Exception:
            raise RuntimeError("Could not write failed runner status") from None
        # The Lambda runtime logs uncaught exceptions. Keep runner diagnostics
        # in the status record and suppress the original exception in logs.
        raise RuntimeError("Runner execution failed") from None
    finally:
        shutil.rmtree(work_root, ignore_errors=True)
