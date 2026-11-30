"""Job steps must not see or be able to read the Functions host's secrets."""

from __future__ import annotations

import json
import pathlib
import sys
import tempfile
import types
import unittest
from unittest.mock import patch

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
from test_capacity_classify import _load_function_app_helpers  # noqa: E402

app = _load_function_app_helpers()

JIT = "ZmFrZS1qaXQtY29uZmlnLWZvci10ZXN0cy1vbmx5"
HOST_ENVIRONMENT = {
    "AzureWebJobsStorage": "storage-connection-string",
    "UECB_DISPATCH_TOKEN": "dispatch-bearer",
    "UECB_GITHUB_PAT": "long-lived-pat",
    "GITHUB_TOKEN": "long-lived-token",
    "IDENTITY_ENDPOINT": "http://identity.invalid",
    "IDENTITY_HEADER": "identity-header",
}
ACCOUNT = types.SimpleNamespace(pw_uid=10001, pw_gid=10001)


class FakeProcess:
    pid = 424242
    returncode = 0

    def poll(self):
        return 0


class Message:
    def __init__(self, payload):
        self.payload = payload

    def get_body(self):
        return json.dumps(self.payload).encode("utf-8")


class RunnerBoundaryTests(unittest.TestCase):
    def _run(self, payload, euid=0, account=ACCOUNT):
        statuses = []
        started = []

        def popen(args, **kwargs):
            started.append((args, kwargs))
            return FakeProcess()

        def getpwnam(_name):
            if account is None:
                raise KeyError(_name)
            return account

        with (
            patch.dict(app.os.environ, HOST_ENVIRONMENT),
            patch.object(app.os, "geteuid", return_value=euid),
            patch.object(app.os, "chown") as chown,
            patch.object(app.os, "killpg") as killpg,
            patch.object(app.pwd, "getpwnam", side_effect=getpwnam),
            patch.object(app.subprocess, "Popen", side_effect=popen),
            patch.object(app, "write_status", side_effect=lambda _id, **changes: statuses.append(changes)),
        ):
            app.run_runner(Message(payload))
        return started, statuses, chown, killpg

    def test_runner_starts_as_a_separate_user_with_an_allowlisted_environment(self):
        started, statuses, chown, killpg = self._run({"execution_id": "azf-1", "jit_config": JIT})

        self.assertEqual(len(started), 1)
        kwargs = started[0][1]
        self.assertEqual((kwargs["user"], kwargs["group"], kwargs["extra_groups"]), (10001, 10001, []))
        env = kwargs["env"]
        self.assertEqual(env["UECB_JIT_CONFIG"], JIT)
        for name, value in HOST_ENVIRONMENT.items():
            self.assertNotIn(name, env)
            self.assertNotIn(value, env.values())
        chown.assert_called_once_with(env["HOME"], 10001, 10001)
        killpg.assert_called_with(FakeProcess.pid, app.signal.SIGKILL)
        self.assertEqual(statuses[-1]["state"], "completed")

    def test_does_not_start_a_runner_that_would_share_the_host_user(self):
        cases = {
            "host not root": {"euid": 1000},
            "account missing": {"account": None},
            "account is root": {"account": types.SimpleNamespace(pw_uid=0, pw_gid=0)},
        }
        for name, options in cases.items():
            with self.subTest(name):
                started, statuses, _, _ = self._run({"execution_id": "azf-2", "jit_config": JIT}, **options)

                self.assertEqual(started, [])
                self.assertEqual(statuses[-1]["state"], "failed")

    def test_message_without_jit_config_fails_without_starting(self):
        started, statuses, _, _ = self._run({"execution_id": "azf-3"})

        self.assertEqual(started, [])
        self.assertIn("jit_config is required", statuses[-1]["last_error"])

    def test_dispatch_without_jit_config_is_rejected_before_queueing(self):
        request = types.SimpleNamespace(
            get_json=lambda: {"action": "dispatch", "allocation_id": "a"}, params={}, headers={}
        )
        with (
            patch.object(app, "json_response", side_effect=lambda payload, status_code=200: (status_code, payload)),
            patch.object(app, "queue_client", side_effect=AssertionError("must not queue")),
        ):
            status, payload = app.dispatch(request)

        self.assertEqual(status, 400)
        self.assertIn("jit_config is required", payload["error"])

    def test_log_tail_redacts_jit_config(self):
        with tempfile.NamedTemporaryFile("w", encoding="utf-8") as log:
            log.write(f"configured with {JIT}\n")
            log.flush()

            self.assertEqual(app.redacted_log(log.name, {"jit_config": JIT}), "configured with ***")

    def test_runner_log_stays_outside_the_runner_home(self):
        with tempfile.TemporaryDirectory() as work_root, patch.object(app.os, "chown"):
            home = pathlib.Path(app.prepare_work_dirs(work_root, 10001, 10001))

            self.assertEqual(home.parent, pathlib.Path(work_root))
            self.assertEqual(pathlib.Path(work_root).stat().st_mode & 0o777, 0o711)

    def test_image_creates_the_runner_account(self):
        dockerfile = pathlib.Path(__file__).resolve().parents[2] / "Dockerfile.azure-functions"

        self.assertRegex(dockerfile.read_text(encoding="utf-8"), rf"useradd [^\n]*{app.RUNNER_ACCOUNT}")


if __name__ == "__main__":
    unittest.main()
