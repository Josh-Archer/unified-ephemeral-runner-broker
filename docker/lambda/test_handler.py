import importlib.util
import json
import sys
import tempfile
import traceback
import types
import unittest
from pathlib import Path
from unittest.mock import patch


HANDLER_PATH = Path(__file__).with_name("handler.py")
# The handler may only use DynamoDB: the stub has no boto3.client, so building a
# Secrets Manager (or any other) client fails the import.
boto3_stub = types.ModuleType("boto3")
boto3_stub.resource = lambda *_args, **_kwargs: None
with patch.dict(sys.modules, {"boto3": boto3_stub}):
    spec = importlib.util.spec_from_file_location("lambda_handler_under_test", HANDLER_PATH)
    handler = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(handler)


JIT = "ZmFrZS1qaXQtY29uZmlnLWZvci10ZXN0cy1vbmx5LW5vdC1hLXJlYWwtcnVubmVy"
FUNCTION_ENVIRONMENT = {
    "AWS_ACCESS_KEY_ID": "role-access-key",
    "AWS_SECRET_ACCESS_KEY": "role-secret-key",
    "AWS_SESSION_TOKEN": "role-session-token",
    "AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://127.0.0.1/creds",
    "AWS_CONTAINER_AUTHORIZATION_TOKEN": "container-token",
    "AWS_LAMBDA_RUNTIME_API": "127.0.0.1:9001",
    "AWS_REGION": "us-test-1",
    "GITHUB_TOKEN": "long-lived-token",
    "GITHUB_PAT": "long-lived-pat",
    "RUNNER_PAT_SECRET_ARN": "pat-secret-reference",
    "RUNNER_GITHUB_APP_SECRET_ARN": "app-secret-reference",
    "STATUS_TABLE": "status-table",
}


class FakeTable:
    def __init__(self):
        self.items = {}
        self.writes = []

    def get_item(self, Key):
        item = self.items.get(Key["execution_id"])
        return {"Item": dict(item)} if item else {}

    def put_item(self, Item):
        self.items[Item["execution_id"]] = dict(Item)
        self.writes.append(dict(Item))


class LambdaHandlerTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.scratch = Path(scratch.name)
        self.dump = self.scratch / "runner.env"
        self.table = FakeTable()

    def _invoke(self, script, event=None):
        entrypoint = self.scratch / "entrypoint.sh"
        entrypoint.write_text(script, encoding="utf-8")
        event = {"execution_id": f"test-{self.scratch.name}", "jit_config": JIT} if event is None else event
        with (
            patch.dict(handler.os.environ, FUNCTION_ENVIRONMENT),
            patch.object(handler, "RUNNER_ENTRYPOINT", str(entrypoint)),
            patch.object(handler, "_table", return_value=self.table),
        ):
            return handler.lambda_handler(event, None)

    def _runner_environment(self):
        entries = self.dump.read_bytes().split(b"\0")
        return dict(entry.decode().split("=", 1) for entry in entries if entry)

    def test_runner_environment_has_no_credential_or_secret_reference(self):
        result = self._invoke(f'env -0 > "{self.dump}"\n')

        self.assertTrue(result["ok"])
        env = self._runner_environment()
        self.assertEqual(env["UECB_JIT_CONFIG"], JIT)
        self.assertEqual(env["AWS_REGION"], "us-test-1")
        for name, value in FUNCTION_ENVIRONMENT.items():
            if name == "AWS_REGION":
                continue
            self.assertNotIn(name, env)
            self.assertNotIn(value, env.values())

    def test_unknown_function_variables_are_not_inherited(self):
        with patch.dict(handler.os.environ, {"SOME_FUTURE_SECRET": "value"}):
            self._invoke(f'env -0 > "{self.dump}"\n')

        self.assertNotIn("SOME_FUTURE_SECRET", self._runner_environment())

    def test_requires_jit_config(self):
        with self.assertRaisesRegex(ValueError, "jit_config is required"):
            self._invoke(f'env -0 > "{self.dump}"\n', event={"execution_id": "no-jit"})
        self.assertFalse(self.dump.exists())

    def test_failure_output_redacts_jit_config_and_removes_work_root(self):
        with self.assertRaises(RuntimeError) as raised:
            self._invoke('echo "boom $UECB_JIT_CONFIG"; exit 3\n')

        self.assertNotIn(JIT, str(raised.exception))
        self.assertIn("boom ***", self.table.writes[-1]["error"]["message"])
        self.assertNotIn(JIT, repr(self.table.writes))
        self.assertEqual(self.table.writes[-1]["status"], "FAILED")
        self.assertFalse(Path(f"/tmp/uecb-lambda-test-{self.scratch.name}").exists())

    def test_status_logs_and_lambda_traceback_omit_runner_configuration(self):
        github = {
            "scope_type": "private-scope",
            "target_url": "https://github.example/private-target",
            "organization": "private-org",
            "owner": "private-owner",
            "repository": "private-repo",
        }
        event = {
            "execution_id": f"test-{self.scratch.name}",
            "jit_config": JIT,
            "github": github,
            "runner_labels": "private-label",
            "details_url": "https://broker.example/private-details",
        }
        runner_output = " ".join(["private-runner-env", *github.values(), event["runner_labels"]])
        for returncode, status in ((0, "SUCCEEDED"), (3, "FAILED")):
            with self.subTest(status=status), self.assertLogs(handler.logger) as logs:
                script = f'echo "{runner_output} $UECB_JIT_CONFIG"; exit {returncode}\n'
                runtime_log = ""
                if returncode == 0:
                    self.assertTrue(self._invoke(script, event)["ok"])
                else:
                    with self.assertRaisesRegex(RuntimeError, "^Runner execution failed$"):
                        try:
                            self._invoke(script, event)
                        except RuntimeError:
                            runtime_log = traceback.format_exc()
                            raise
                    self.assertIn(runner_output, self.table.writes[-1]["error"]["message"])

                self.assertEqual(
                    [json.loads(record.getMessage()) for record in logs.records],
                    [
                        {"event": "runner_status_updated", "status": "IN_PROGRESS"},
                        {"event": "runner_status_updated", "status": status},
                    ],
                )
                combined_logs = "\n".join([*logs.output, runtime_log])
                for sensitive in (
                    *github, *github.values(), JIT, event["runner_labels"],
                    event["details_url"], "private-runner-env",
                ):
                    self.assertNotIn(sensitive, combined_logs)

    def test_failed_status_write_omits_error_details_from_lambda_traceback(self):
        sensitive = "private-status-write-details"
        with (
            patch.object(self.table, "put_item", side_effect=[None, RuntimeError(sensitive)]),
            self.assertRaisesRegex(RuntimeError, "^Could not write failed runner status$"),
        ):
            try:
                self._invoke("exit 3\n")
            except RuntimeError:
                self.assertNotIn(sensitive, traceback.format_exc())
                raise

    def test_processes_left_by_a_job_do_not_outlive_it(self):
        marker = self.scratch / "survivor"
        self._invoke(f'( sleep 1; touch "{marker}" ) >/dev/null 2>&1 &\n')

        handler.time.sleep(1.5)
        self.assertFalse(marker.exists())


if __name__ == "__main__":
    unittest.main()
