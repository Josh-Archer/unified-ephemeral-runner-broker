"""The launcher entrypoint starts a runner from a JIT config and nothing else."""

import os
import subprocess
import tempfile
import unittest
from pathlib import Path


ENTRYPOINT = Path(__file__).with_name("entrypoint.sh")
JIT = "ZmFrZS1qaXQtY29uZmlnLWZvci10ZXN0cy1vbmx5"


class EntrypointTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.dump = self.root / "runner.env"
        listener = self.root / "bin" / "Runner.Listener"
        listener.parent.mkdir()
        listener.write_text("#!/bin/sh\n", encoding="utf-8")
        listener.chmod(0o755)
        run = self.root / "run.sh"
        run.write_text(f'#!/bin/sh\necho "args=$*" > "{self.dump}.args"\nenv -0 > "{self.dump}"\n', encoding="utf-8")
        run.chmod(0o755)

    def _run(self, **extra):
        env = {"PATH": os.environ["PATH"], "RUNNER_ROOT": str(self.root), **extra}
        return subprocess.run(
            ["bash", str(ENTRYPOINT)], env=env, capture_output=True, text=True, timeout=30, check=False
        )

    def _runner_environment(self):
        entries = self.dump.read_bytes().split(b"\0")
        return dict(entry.decode().split("=", 1) for entry in entries if entry)

    def test_hands_jit_config_to_the_runner_without_logging_it(self):
        for name in ("UECB_JIT_CONFIG", "ACTIONS_RUNNER_INPUT_JITCONFIG"):
            with self.subTest(source=name):
                completed = self._run(**{name: JIT})

                self.assertEqual(completed.returncode, 0, completed.stderr)
                env = self._runner_environment()
                self.assertEqual(env["ACTIONS_RUNNER_INPUT_JITCONFIG"], JIT)
                self.assertNotIn("UECB_JIT_CONFIG", env)
                self.assertNotIn("jit_config", env)
                self.assertNotIn(JIT, completed.stdout + completed.stderr)
                self.assertNotIn(JIT, Path(f"{self.dump}.args").read_text(encoding="utf-8"))

    def test_refuses_to_start_when_a_credential_would_reach_jobs(self):
        for name in (
            "GITHUB_TOKEN",
            "GITHUB_PAT",
            "GH_TOKEN",
            "GH_ENTERPRISE_TOKEN",
            "UECB_GITHUB_PAT",
            "GITHUB_APP_PRIVATE_KEY",
            "RUNNER_GITHUB_APP_SECRET_ARN",
            "RUNNER_PAT_SECRET_ARN",
        ):
            with self.subTest(variable=name):
                completed = self._run(UECB_JIT_CONFIG=JIT, **{name: "credential-value"})

                self.assertNotEqual(completed.returncode, 0)
                self.assertIn(name, completed.stderr)
                self.assertNotIn("credential-value", completed.stderr)
                self.assertFalse(self.dump.exists())

    def test_rejects_partial_mixed_and_unsupported_bound_registration(self):
        correct = "04b4df55-e6b5-57e2-9d48-c1a2faa34219"
        for values in (
            {"UECB_BOUND_JIT_CONFIG": JIT},
            {"UECB_EXPECTED_JOB_ID": correct},
            {"UECB_EXPECTED_JOB_ID": "invalid", "UECB_BOUND_JIT_CONFIG": JIT},
            {"UECB_EXPECTED_JOB_ID": correct, "UECB_BOUND_JIT_CONFIG": JIT, "UECB_JIT_CONFIG": JIT},
            {"UECB_EXPECTED_JOB_ID": correct, "UECB_BOUND_JIT_CONFIG": JIT, "RUNNER_VERSION": "old"},
        ):
            with self.subTest(keys=sorted(values)):
                completed = self._run(**values)
                self.assertNotEqual(completed.returncode, 0)
                self.assertFalse(self.dump.exists())
                self.assertNotIn(JIT, completed.stdout + completed.stderr)

    def test_provider_execution_identifiers_reach_listener(self):
        markers = {"CLOUD_RUN_JOB": "example", "CLOUD_RUN_EXECUTION": "example-001", "UECB_PROVIDER": "cloud-run"}
        completed = self._run(UECB_JIT_CONFIG=JIT, **markers)
        self.assertEqual(completed.returncode, 0)
        actual = self._runner_environment()
        self.assertEqual({key: actual[key] for key in markers}, markers)

    def test_cloud_run_temp_lives_on_the_runner_workspace_filesystem(self):
        completed = self._run(UECB_JIT_CONFIG=JIT, UECB_PROVIDER="cloud-run")

        self.assertEqual(completed.returncode, 0, completed.stderr)
        env = self._runner_environment()
        expected = str(self.root / "tmp")
        self.assertEqual(env["TMPDIR"], expected)
        self.assertEqual(env["RUNNER_TEMP"], expected)
        self.assertTrue(Path(expected).is_dir())

    def test_non_cloud_run_providers_leave_temp_unset(self):
        completed = self._run(UECB_JIT_CONFIG=JIT, UECB_PROVIDER="lambda")

        self.assertEqual(completed.returncode, 0, completed.stderr)
        env = self._runner_environment()
        self.assertNotIn("TMPDIR", env)
        self.assertNotIn("RUNNER_TEMP", env)

    def test_requires_a_jit_config(self):
        completed = self._run()

        self.assertNotEqual(completed.returncode, 0)
        self.assertIn("UECB_JIT_CONFIG", completed.stderr)
        self.assertFalse(self.dump.exists())

    def test_never_asks_github_for_a_token(self):
        source = ENTRYPOINT.read_text(encoding="utf-8")
        for forbidden in ("api.github.com", "registration-token", "remove-token", "config.sh", "Authorization"):
            self.assertNotIn(forbidden, source)


if __name__ == "__main__":
    unittest.main()
