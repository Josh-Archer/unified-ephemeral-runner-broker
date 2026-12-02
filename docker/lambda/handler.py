import base64
import json
import logging
import os
import re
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

# Fixed text only. Parser errors and the document itself can quote secret values
# and field names, so neither may appear in a raised error or a log line.
_GITHUB_APP_SECRET_ERROR = "GitHub App secret is invalid"
_PEM_RE = re.compile(
    r"-----BEGIN (?P<label>RSA PRIVATE KEY|PRIVATE KEY)-----\n"
    r"(?P<body>[A-Za-z0-9+/=\n]+)\n"
    r"-----END (?P=label)-----\Z"
)
# DER OID for rsaEncryption (1.2.840.113549.1.1.1), used to recognize a PKCS#8 key.
_RSA_ENCRYPTION_OID = bytes((0x06, 0x09, 0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x01, 0x01))


def _reject_github_app_secret():
    logger.info(json.dumps({"event": "github_app_secret_rejected"}))
    raise RuntimeError(_GITHUB_APP_SECRET_ERROR)


def _github_app_credentials(secret_payload):
    """Validate a GitHub App secret document before its fields are used.

    Returns the app id, installation id, and private key. A missing or
    malformed document fails with a fixed error. The document is dropped
    before that error is raised so the traceback cannot carry it.
    """
    credentials = _validated_github_app_secret(secret_payload)
    del secret_payload
    if credentials is None:
        _reject_github_app_secret()
    return credentials


def _validated_github_app_secret(secret_payload):
    try:
        parsed = json.loads(secret_payload)
        if not isinstance(parsed, dict):
            return None
        return (
            _numeric_id(parsed.get("app_id")),
            _numeric_id(parsed.get("installation_id")),
            _rsa_private_key_pem(parsed.get("private_key")),
        )
    except Exception:
        # Any failure here can quote the document. Drop it and fail closed.
        return None


def _numeric_id(value):
    if isinstance(value, bool) or not isinstance(value, (int, str)):
        raise ValueError
    text = str(value) if isinstance(value, int) else value.strip()
    if not text.isascii() or not text.isdecimal():
        raise ValueError
    number = int(text)
    if number <= 0 or str(number) != text:
        raise ValueError
    return text


def _der_contents(der):
    if len(der) < 2 or der[0] != 0x30:
        raise ValueError
    length_octets = der[1]
    if length_octets < 0x80:
        start = 2
        length = length_octets
    else:
        count = length_octets & 0x7F
        if count == 0 or count > 3 or len(der) < 2 + count:
            raise ValueError
        start = 2 + count
        length = int.from_bytes(der[2:start], "big")
    if length < 1 or length != len(der) - start:
        raise ValueError
    return der[start:]


def _rsa_private_key_pem(value):
    if not isinstance(value, str):
        raise ValueError
    text = value.strip().replace("\r\n", "\n").replace("\r", "\n")
    match = _PEM_RE.fullmatch(text)
    if match is None:
        raise ValueError
    der = base64.b64decode("".join(match.group("body").split()), validate=True)
    contents = _der_contents(der)
    if match.group("label") == "RSA PRIVATE KEY":
        if not contents.startswith(b"\x02\x01\x00"):
            raise ValueError
    elif _RSA_ENCRYPTION_OID not in contents:
        raise ValueError
    return text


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
