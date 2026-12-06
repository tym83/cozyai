import hashlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
import zipfile

import worker


class WorkerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "source.md"
        self.source.write_bytes(b"# Public fixture")
        self.digest = hashlib.sha256(self.source.read_bytes()).hexdigest()

    def parse(self, converter=lambda data, kind: "Public fixture", digest=None):
        worker.process(self.source, self.root, digest or self.digest, "attempt-1", "md", converter)

    def test_text_and_correlation_without_acl(self):
        self.parse()
        result = json.loads((self.root / "result.json").read_text())
        self.assertEqual(set(result), {"schema", "attempt", "input_sha256", "text"})
        self.assertEqual(result["input_sha256"], self.digest)
        self.assertEqual(result["attempt"], "attempt-1")
        self.assertEqual((self.root / "result.json").stat().st_mode & 0o777, 0o600)

    def test_digest_change_prevents_conversion(self):
        def forbidden(*args):
            self.fail("unverified input reached converter")
        with self.assertRaises(ValueError):
            self.parse(forbidden, "0" * 64)
        self.assertFalse((self.root / "result.json").exists())

    def test_symlink_hardlink_and_fifo_inputs_are_rejected(self):
        for kind in ("symlink", "hardlink", "fifo"):
            with self.subTest(kind=kind):
                path = self.root / kind
                if kind == "symlink":
                    path.symlink_to(self.source)
                elif kind == "hardlink":
                    os.link(self.source, path)
                else:
                    os.mkfifo(path)
                with self.assertRaises((ValueError, OSError)):
                    worker.read_input(path, self.digest)
                path.unlink()

    def test_bad_output_is_not_published(self):
        for text in ("", "  ", "a\x00b", "a" * (worker.MAX_TEXT + 1), None):
            with self.subTest(size=len(text) if text is not None else None):
                with self.assertRaises(ValueError):
                    self.parse(lambda data, kind: text)
                self.assertFalse((self.root / "result.json").exists())

    def test_existing_output_cannot_be_replaced(self):
        self.parse()
        original = (self.root / "result.json").read_bytes()
        with self.assertRaises(FileExistsError):
            self.parse(lambda *args: "changed")
        self.assertEqual((self.root / "result.json").read_bytes(), original)
        self.assertFalse(list(self.root.glob(".parse-*")))

    def test_archive_bombs_traversal_and_macros_rejected(self):
        for filename, payload in (("../escaped", b"x"), ("word/vbaProject.bin", b"x"),
                                  ("word/bomb", b"0" * 100000)):
            data = io.BytesIO()
            with zipfile.ZipFile(data, "w", zipfile.ZIP_DEFLATED) as z:
                z.writestr("[Content_Types].xml", "fixture")
                z.writestr("word/document.xml", "fixture")
                z.writestr(filename, payload)
            with self.assertRaises(ValueError):
                worker.inspect_docx(data.getvalue())

    def test_invalid_attempt_rejected_before_reading_file(self):
        for attempt in ("ends-with-", "-starts", "A", "a" * 64):
            with self.subTest(attempt=attempt), self.assertRaises(ValueError):
                worker.process("/nonexistent", self.root, self.digest, attempt, "md")

    def test_docx_preflight_accepts_bounded_package(self):
        data = io.BytesIO()
        with zipfile.ZipFile(data, "w") as z:
            z.writestr("[Content_Types].xml", "fixture")
            z.writestr("word/document.xml", "fixture")
        worker.inspect_docx(data.getvalue())


if __name__ == "__main__":
    unittest.main()
