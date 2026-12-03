import tempfile
import unittest
from unittest.mock import patch
from pathlib import Path

from tiny_immutable_layout import prepare_immutable_runner
from tiny_immutable_entrypoint import start


class TinyImmutableLayoutTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.parent = Path(self.directory.name)
        self.source = (self.parent / "source").resolve()
        (self.source / "bin").mkdir(parents=True)
        (self.source / "externals").mkdir()
        for name in (
            "config.sh", "env.sh", "run.sh", "run-helper.sh.template",
            "bin/Runner.Listener", "bin/Runner.Listener.dll",
            "bin/Runner.Worker", "bin/Runner.Worker.dll",
            "bin/Runner.Listener.deps.json", "bin/HostDependency.dll",
        ):
            (self.source / name).write_text(name, encoding="ascii")
            (self.source / name).chmod(0o555)
        (self.source / ".uecb-runner-version").write_text("2.338.2\n", encoding="ascii")
        self.dest = self.parent / "invocation"

    def test_coupled_files_are_real_and_dependency_does_not_duplicate(self):
        self.assertEqual(prepare_immutable_runner(self.source, self.dest, "2.338.2"), self.dest)
        for name in ("Runner.Listener", "Runner.Listener.dll", "Runner.Worker.dll", "Runner.Listener.deps.json"):
            copy = self.dest / "bin" / name
            self.assertEqual(copy.read_bytes(), (self.source / "bin" / name).read_bytes())
            self.assertFalse(copy.is_symlink())
        self.assertEqual((self.dest / "bin" / "HostDependency.dll").resolve(), self.source / "bin" / "HostDependency.dll")
        self.assertEqual((self.dest / "externals").resolve(), self.source / "externals")
        self.assertTrue((self.dest / "_work").is_dir())
        self.assertFalse((self.source / "_work").exists())

    def test_bad_version_and_incomplete_package_fail_without_destination(self):
        with self.assertRaisesRegex(ValueError, "version"):
            prepare_immutable_runner(self.source, self.dest, "2.338.1")
        (self.source / "bin" / "Runner.Worker").unlink()
        with self.assertRaisesRegex(ValueError, "Runner.Worker"):
            prepare_immutable_runner(self.source, self.dest, "2.338.2")
        self.assertFalse(self.dest.exists())

    def test_escaping_dependency_fails_and_removes_partial_copy(self):
        outside = self.parent / "outside"
        outside.write_text("fixture", encoding="ascii")
        (self.source / "bin" / "Escaping.dll").symlink_to(outside)
        with self.assertRaisesRegex(ValueError, "outside"):
            prepare_immutable_runner(self.source, self.dest, "2.338.2")
        self.assertFalse(self.dest.exists())

    def test_second_invocation_cannot_reuse_stale_state(self):
        prepare_immutable_runner(self.source, self.dest, "2.338.2")
        with self.assertRaisesRegex(ValueError, "fresh separate"):
            prepare_immutable_runner(self.source, self.dest, "2.338.2")
        second = self.parent / "invocation-2"
        prepare_immutable_runner(self.source, second, "2.338.2")
        self.assertTrue((second / "_work").is_dir())

    def test_rejects_destination_inside_package(self):
        with self.assertRaisesRegex(ValueError, "fresh separate"):
            prepare_immutable_runner(self.source, self.source / "work", "2.338.2")

    def test_image_entrypoint_passes_jit_without_secrets_or_runner_download(self):
        inputs = {
            "RUNNER_VERSION": "2.338.2",
            "UECB_JIT_CONFIG": "fake-opaque-test-config",
            "PATH": "/usr/bin",
            "AWS_SECRET_ACCESS_KEY": "fixture",
            "RUNNER_PAT_SECRET_ARN": "fixture",
            "HOME": "/outside",
        }
        with patch("tiny_immutable_entrypoint.os.chdir"), patch("tiny_immutable_entrypoint.os.execve") as execute:
            start(self.source, self.dest, inputs)
        command, args, env = execute.call_args.args
        self.assertEqual(command, str(self.dest / "run.sh"))
        self.assertEqual(args, [command])
        self.assertEqual(env["ACTIONS_RUNNER_INPUT_JITCONFIG"], "fake-opaque-test-config")
        self.assertEqual(env["HOME"], str(self.dest))
        self.assertEqual(env["TMPDIR"], str(self.dest / "tmp"))
        self.assertNotIn("UECB_JIT_CONFIG", env)
        self.assertNotIn("AWS_SECRET_ACCESS_KEY", env)
        self.assertNotIn("RUNNER_PAT_SECRET_ARN", env)

    def test_entrypoint_missing_jit_cannot_stage_or_fall_back(self):
        with self.assertRaisesRegex(ValueError, "JIT"):
            start(self.source, self.dest, {"RUNNER_VERSION": "2.338.2"})
        self.assertFalse(self.dest.exists())


if __name__ == "__main__":
    unittest.main()
