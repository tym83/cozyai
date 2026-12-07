import hashlib
import io
import os
from pathlib import Path
import tempfile
import unittest

import transfer


class TransferTests(unittest.TestCase):
    def test_atomic_staging_and_digest(self):
        with tempfile.TemporaryDirectory() as root:
            body = "public fixture русский қазақша".encode()
            digest = hashlib.sha256(body).hexdigest()
            transfer.stage(io.BytesIO(body), root, "md", digest)
            target = Path(root) / "source.md"
            self.assertEqual(target.read_bytes(), body)
            self.assertEqual(target.stat().st_mode & 0o777, 0o600)
            self.assertEqual(target.stat().st_nlink, 1)
            with self.assertRaises(FileExistsError):
                transfer.stage(io.BytesIO(body), root, "md", digest)
            self.assertEqual(target.read_bytes(), body)
            self.assertEqual([p.name for p in Path(root).iterdir()], ["source.md"])

    def test_failed_input_is_not_published(self):
        for body, name, digest in [(b"private bytes", "md", "0" * 64), (b"", "md", hashlib.sha256(b"").hexdigest()), (b"x", "../escape", "0" * 64), (b"x" * (transfer.MAX_INPUT + 1), "md", "0" * 64)]:
            with self.subTest(name=name, size=len(body)), tempfile.TemporaryDirectory() as root:
                with self.assertRaises(ValueError):
                    transfer.stage(io.BytesIO(body), root, name, digest)
                self.assertEqual(list(Path(root).iterdir()), [])

    def test_output_boundaries(self):
        with tempfile.TemporaryDirectory() as root:
            result = Path(root) / "result.json"
            result.write_bytes(b'{"text":"private document"}')
            output = io.BytesIO()
            transfer.read_result(output, root)
            self.assertEqual(output.getvalue(), result.read_bytes())
            os.link(result, Path(root) / "alias")
            with self.assertRaises(ValueError):
                transfer.read_result(io.BytesIO(), root)
            (Path(root) / "alias").unlink()
            result.unlink()
            os.symlink("/etc/passwd", result)
            with self.assertRaises(OSError):
                transfer.read_result(io.BytesIO(), root)
            result.unlink()
            os.mkfifo(result)
            with self.assertRaises(ValueError):
                transfer.read_result(io.BytesIO(), root)


if __name__ == "__main__":
    unittest.main()
