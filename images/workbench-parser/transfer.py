"""Credential-free staging helpers, invoked ONLY through Kubernetes exec.

Never use read as the Pod entrypoint: its stdout contains document data and must
be an exec stream to the trusted worker, not the Kubernetes container log stream.
"""
import argparse
import hashlib
import os
from pathlib import Path
import re
import stat
import sys
import tempfile

MAX_INPUT = 16 << 20
MAX_RESULT = 6 * (4 << 20) + 4096


def stage(stream, root, format_name, digest):
    if format_name not in {"pdf", "docx", "html", "md"} or not re.fullmatch(r"[0-9a-f]{64}", digest):
        raise ValueError("invalid identity")
    target = Path(root) / ("source." + format_name)
    fd, temporary = tempfile.mkstemp(prefix=".staging-", dir=root)
    try:
        total = 0
        checksum = hashlib.sha256()
        with os.fdopen(fd, "wb") as output:
            while block := stream.read(65536):
                total += len(block)
                if total > MAX_INPUT:
                    raise ValueError("oversized input")
                checksum.update(block)
                output.write(block)
            if total == 0 or checksum.hexdigest() != digest:
                raise ValueError("input mismatch")
            output.flush()
            os.fsync(output.fileno())
        # Atomic publication cannot replace a prior attempt's input or symlink.
        os.link(temporary, target, follow_symlinks=False)
        directory = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        os.unlink(temporary)


def read_result(stream, root):
    fd = os.open(Path(root) / "result.json", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or not 0 < info.st_size <= MAX_RESULT:
            raise ValueError("invalid result file")
        data = source.read(MAX_RESULT + 1)
        if len(data) != info.st_size or len(data) > MAX_RESULT:
            raise ValueError("result changed")
    stream.write(data)
    stream.flush()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["stage", "read"])
    parser.add_argument("--format")
    parser.add_argument("--sha256")
    args = parser.parse_args()
    try:
        if args.mode == "stage":
            stage(sys.stdin.buffer, "/input", args.format, args.sha256 or "")
        else:
            read_result(sys.stdout.buffer, "/output")
        return 0
    except Exception:
        # Exception messages may contain source-controlled bytes or paths.
        print("transfer failed", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
