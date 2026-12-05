import importlib.util
import json
import subprocess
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


SECRET_SENTINEL = "super-secret-material-266"
SCHEMA_WORDS = ("app_id", "installation_id", "private_key")


def _openssl_private_key(*args):
    completed = subprocess.run(
        ["openssl", "genpkey", *args],
        capture_output=True,
        check=True,
    )
    return completed.stdout.decode()


class GitHubAppSecretTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.pkcs8 = _openssl_private_key("-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048")
        traditional = subprocess.run(
            ["openssl", "pkey", "-traditional"],
            input=cls.pkcs8.encode(),
            capture_output=True,
            check=True,
        )
        cls.pkcs1 = traditional.stdout.decode()
        cls.ec = _openssl_private_key("-algorithm", "EC", "-pkeyopt", "ec_paramgen_curve:P-256")

    def _document(self, **overrides):
        fields = {
            "app_id": "12345",
            "installation_id": "67890",
            "private_key": self.pkcs8,
            "note": SECRET_SENTINEL,
        }
        for key, value in overrides.items():
            if value is None:
                fields.pop(key, None)
            else:
                fields[key] = value
        return json.dumps(fields)

    def _assert_rejected(self, payload, *forbidden):
        with self.assertLogs(handler.logger, level="INFO") as logs:
            with self.assertRaises(RuntimeError) as raised:
                handler._github_app_credentials(payload)

        rendered = "\n".join(
            (str(raised.exception), repr(raised.exception), traceback.format_exc(), *logs.output)
        )
        self.assertEqual(str(raised.exception), handler._GITHUB_APP_SECRET_ERROR)
        self.assertIsNone(raised.exception.__cause__)
        self.assertIsNone(raised.exception.__context__)
        for secret in (SECRET_SENTINEL, *forbidden, *SCHEMA_WORDS):
            self.assertNotIn(secret, rendered)
        self.assertEqual(
            [json.loads(record.getMessage()) for record in logs.records],
            [{"event": "github_app_secret_rejected"}],
        )
        frame = raised.exception.__traceback__
        while frame is not None:
            if frame.tb_frame.f_code.co_filename == str(HANDLER_PATH):
                for value in frame.tb_frame.f_locals.values():
                    self.assertNotIn(SECRET_SENTINEL, repr(value))
                    for secret in forbidden:
                        self.assertNotIn(secret, repr(value))
            frame = frame.tb_next

    def test_valid_secrets_return_credentials_without_logging(self):
        cases = {
            "pkcs8": (self.pkcs8, self.pkcs8.strip()),
            "pkcs1": (self.pkcs1, self.pkcs1.strip()),
            "surrounding whitespace": (f"\n{self.pkcs8.strip()}\n", self.pkcs8.strip()),
            "windows newlines": (
                self.pkcs8.strip().replace("\n", "\r\n") + "\r\n",
                self.pkcs8.strip(),
            ),
        }
        for name, (private_key, expected) in cases.items():
            with self.subTest(name=name):
                payload = json.dumps(
                    {
                        "app_id": 12345,
                        "installation_id": " 67890 ",
                        "private_key": private_key,
                        "ignored": SECRET_SENTINEL,
                    }
                )
                with self.assertNoLogs(handler.logger, level="DEBUG"):
                    app_id, installation_id, key = handler._github_app_credentials(payload)

                self.assertEqual((app_id, installation_id), ("12345", "67890"))
                self.assertEqual(key, expected)
                self.assertNotIn(SECRET_SENTINEL, key)

    def test_missing_fields_are_rejected_without_disclosure(self):
        cases = (
            ("empty object", {"app_id": None, "installation_id": None, "private_key": None}),
            ("missing app id", {"app_id": None}),
            ("missing installation id", {"installation_id": None}),
            ("missing private key", {"private_key": None}),
            ("blank ids", {"app_id": " ", "installation_id": "\t"}),
            ("blank private key", {"private_key": " \n "}),
        )
        for name, overrides in cases:
            with self.subTest(name=name):
                self._assert_rejected(self._document(**overrides))

    def test_malformed_secrets_are_rejected_without_disclosure(self):
        marker = self.pkcs8.splitlines()[2]
        corrupted_lines = self.pkcs8.strip().splitlines()
        corrupted_lines[2] = "****" + SECRET_SENTINEL
        payloads = (
            ("not json", "{not-json " + SECRET_SENTINEL, ()),
            ("json array", json.dumps([SECRET_SENTINEL]), ()),
            ("non-numeric app id", self._document(app_id="app-" + SECRET_SENTINEL), ()),
            ("boolean id", self._document(installation_id=True), ()),
            ("zero app id", self._document(app_id=0), ()),
            ("leading zero", self._document(installation_id="067890"), ()),
            ("float app id", self._document(app_id=12345.0), ()),
            ("private key object", self._document(private_key={"pem": SECRET_SENTINEL}), ()),
            ("truncated document", '{"private_key":"' + SECRET_SENTINEL, ()),
            ("altered pem", self._document(private_key="\n".join(corrupted_lines) + "\n"), (marker,)),
            ("ec key", self._document(private_key=self.ec), (self.ec.splitlines()[2],)),
            (
                "certificate label",
                self._document(private_key=self.pkcs8.replace("PRIVATE KEY", "CERTIFICATE")),
                (marker,),
            ),
            (
                "encrypted label",
                self._document(
                    private_key=self.pkcs8.replace(
                        "BEGIN PRIVATE KEY", "BEGIN ENCRYPTED PRIVATE KEY"
                    ).replace("END PRIVATE KEY", "END ENCRYPTED PRIVATE KEY")
                ),
                (marker,),
            ),
        )
        for name, payload, forbidden in payloads:
            with self.subTest(name=name):
                self._assert_rejected(payload, *forbidden)


if __name__ == "__main__":
    unittest.main()
