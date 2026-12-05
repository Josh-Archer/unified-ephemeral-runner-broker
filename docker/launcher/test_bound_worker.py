import io
import json
import os
import select
import shutil
import struct
import subprocess
import tempfile
import unittest
from pathlib import Path

from bound_worker import read_job_frame


JOB = "12061722-69f3-5b97-8cc6-a15762b2c859"
OTHER_JOB = "9f0ae760-ad86-5d46-9b72-a6fac97fb5f8"
GUARD = Path(__file__).with_name("bound_worker.py")


def frame(body, kind=1):
    wire = body.encode("utf-16-le")
    return struct.pack("<ii", kind, len(wire)) + wire


class BoundWorkerTests(unittest.TestCase):
    def test_malformed_and_unrelated_frames_are_denied(self):
        good = frame(json.dumps({"jobId": JOB}))
        for wire in (
            frame(json.dumps({"jobId": OTHER_JOB})),
            frame(json.dumps({"jobId": JOB, "JobId": OTHER_JOB})),
            frame(json.dumps({"jobId": None})), frame("[]"),
            frame(json.dumps({"jobId": JOB}), 2), good[:-1], good[:5],
            struct.pack("<ii", 1, 50_000_002), struct.pack("<ii", 1, -2),
        ):
            with self.subTest(wire=wire[:12]), self.assertRaises(ValueError):
                read_job_frame(io.BytesIO(wire), JOB)
        for expected in ("", "anything", "00000000-0000-0000-0000-000000000000"):
            with self.subTest(expected=expected), self.assertRaises(ValueError):
                read_job_frame(io.BytesIO(good), expected)

    def test_stock_worker_sees_the_job_and_later_controls_before_pipe_eof(self):
        # Real, inherited anonymous pipes as used by the Actions Linux listener.
        # Only the stock worker is substituted; it echoes raw frames unchanged.
        with tempfile.TemporaryDirectory() as root:
            worker = Path(root, "Runner.Worker")
            shutil.copy(GUARD, worker)
            worker.chmod(0o755)
            stock = Path(root, "Runner.Worker.stock")
            stock.write_text('''#!/usr/bin/env python3
import os, struct, sys
assert os.environ["UECB_VERIFIED_JOB_ID"] == "12061722-69f3-5b97-8cc6-a15762b2c859"
assert "UECB_EXPECTED_JOB_ID" not in os.environ
with os.fdopen(int(sys.argv[2]), "rb") as reader, os.fdopen(int(sys.argv[3]), "wb", buffering=0) as writer:
    for _ in range(2):
        header = reader.read(8)
        kind, size = struct.unpack("<ii", header)
        writer.write(header + reader.read(size))
''')
            stock.chmod(0o755)
            source, write_fd = os.pipe()
            read_fd, result = os.pipe()
            with os.fdopen(write_fd, "wb", buffering=0) as send, os.fdopen(read_fd, "rb", buffering=0) as recv:
                proc = subprocess.Popen(
                    [worker, "spawnclient", str(source), str(result)], pass_fds=(source, result),
                    env={**os.environ, "UECB_EXPECTED_JOB_ID": JOB, "UECB_VERIFIED_JOB_ID": OTHER_JOB}, stderr=subprocess.PIPE,
                )
                os.close(source)
                os.close(result)
                try:
                    first = frame(json.dumps({"jobId": JOB, "steps": ["unit-🪐"]}))
                    cancel = frame('{"reason":"cancel"}', 2)
                    for packet in (first, cancel):
                        send.write(packet[:3])
                        send.write(packet[3:])
                        self.assertTrue(select.select([recv], [], [], 5)[0], "worker stalled before EOF")
                        self.assertEqual(recv.read(len(packet)), packet)
                    self.assertEqual(proc.wait(timeout=5), 0)
                    self.assertIn(JOB.encode(), proc.stderr.read())
                finally:
                    proc.kill()
                    proc.wait()
                    proc.stderr.close()

    def test_rejected_job_never_executes_stock_worker_or_discloses_body(self):
        with tempfile.TemporaryDirectory() as root:
            worker = Path(root, "Runner.Worker")
            shutil.copy(GUARD, worker)
            worker.chmod(0o755)
            stock = Path(root, "Runner.Worker.stock")
            stock.write_text("#!/bin/sh\ntouch \"$0.ran\"\n")
            stock.chmod(0o755)
            source, write_fd = os.pipe()
            read_fd, result = os.pipe()
            try:
                os.write(write_fd, frame(json.dumps({"jobId": OTHER_JOB, "token": "private-fixture-value"})))
                completed = subprocess.run(
                    [worker, "spawnclient", str(source), str(result)], pass_fds=(source, result),
                    env={**os.environ, "UECB_EXPECTED_JOB_ID": JOB}, capture_output=True, timeout=5,
                )
                self.assertNotEqual(completed.returncode, 0)
                self.assertFalse(Path(root, "Runner.Worker.stock.ran").exists())
                self.assertNotIn(b"private-fixture-value", completed.stdout + completed.stderr)
            finally:
                for fd in (source, write_fd, read_fd, result):
                    os.close(fd)
