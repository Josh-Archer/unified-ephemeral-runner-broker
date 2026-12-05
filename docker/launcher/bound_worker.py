#!/usr/bin/env python3
"""Gate the pinned Linux Actions worker before it receives any job-controlled data."""
import json
import os
from pathlib import Path
import struct
import sys
import uuid


def read_exact(stream, size):
    data = stream.read(size)
    if len(data) != size:
        raise ValueError("incomplete listener message")
    return data


def read_job_frame(stream, expected):
    # actions/runner v2.338.2 ProcessChannel.NewJobRequest and StreamString.
    # The worker carries job tokens in this frame. Keep it in memory only.
    if str(uuid.UUID(expected)) != expected or uuid.UUID(expected).int == 0:
        raise ValueError("invalid expected job")
    header = read_exact(stream, 8)
    kind, size = struct.unpack("<ii", header)
    if kind != 1 or not 0 < size <= 50_000_000 or size % 2:
        raise ValueError("unexpected listener frame")
    body = read_exact(stream, size)
    message = body.decode("utf-16-le")
    if not message.lstrip().startswith("{"):
        raise ValueError("unexpected job envelope")
    # Keep all top-level key occurrences. The .NET deserializer accepts
    # case-insensitive field names; duplicate identities are ambiguous.
    fields = json.loads(message, object_pairs_hook=list)
    ids = [value for key, value in fields if key.lower() == "jobid"]
    if ids != [expected]:
        raise ValueError("listener assignment differs from admitted job")
    return header, body


def main():
    if len(sys.argv) != 4 or sys.argv[1] != "spawnclient":
        raise ValueError("unexpected worker invocation")
    in_fd, out_fd = map(int, sys.argv[2:])
    if min(in_fd, out_fd) < 3 or in_fd == out_fd:
        raise ValueError("invalid worker pipes")
    os.environ.pop("UECB_VERIFIED_JOB_ID", None)
    expected = os.environ.pop("UECB_EXPECTED_JOB_ID")
    # The buffered reader can absorb bytes from the next (e.g. cancel)
    # message. Use the same reader for the entire session.
    incoming = os.fdopen(in_fd, "rb")
    header, body = read_job_frame(incoming, expected)
    reader, writer = os.pipe()
    if os.fork() == 0:
        try:
            # The relay must not hold the worker log pipes open after exit.
            for fd in (0, 1, 2, reader, out_fd):
                os.close(fd)
            with os.fdopen(writer, "wb") as outgoing:
                outgoing.write(header)
                outgoing.write(body)
                outgoing.flush()
                while chunk := incoming.read1(65536):
                    outgoing.write(chunk)
                    outgoing.flush()
        except (BrokenPipeError, OSError):
            pass
        os._exit(0)
    os.close(writer)
    incoming.close()
    os.dup2(reader, in_fd, inheritable=True)
    os.close(reader)
    os.set_inheritable(out_fd, True)
    worker = str(Path(sys.argv[0]).with_name("Runner.Worker.stock"))
    os.environ["UECB_VERIFIED_JOB_ID"] = expected
    print("Verified Actions worker assignment " + expected, file=sys.stderr, flush=True)
    os.execv(worker, [worker, *sys.argv[1:]])


if __name__ == "__main__":
    try:
        main()
    except Exception:
        # Parser errors can contain job data. Never include exception text.
        sys.exit("Rejected Actions worker assignment")
