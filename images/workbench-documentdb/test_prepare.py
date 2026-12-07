import hashlib
import io
import json
import os
import pathlib
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import prepare


class PreparationTests(unittest.TestCase):
    def source(self, root):
        values = {name: b"reviewed SQL fixture\n" for name in prepare.HASHES}
        values["LICENSE"] = b"retained license fixture\n"
        values[prepare.CONTROL] = (prepare.REQUIRES + "\n").encode()
        values[prepare.GATEWAY] = ("retained before\n" + prepare.GATEWAY_START + "\nretained after\n").encode()
        for name, data in values.items():
            path = root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(data)
        return {name: hashlib.sha256(data).hexdigest() for name, data in values.items()}

    def test_narrow_edit_preserves_license_and_requires_other_extensions(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            hashes = self.source(root)
            license_before = (root / "LICENSE").read_bytes()
            gateway_before = (root / prepare.GATEWAY).read_text()
            with patch.object(prepare, "HASHES", hashes): prepare.patch_source(root)
            self.assertEqual((root / "LICENSE").read_bytes(), license_before)
            self.assertEqual((root / prepare.GATEWAY).read_text(), gateway_before.replace("ConsistentState", "RecoveryFinished"))
            self.assertEqual((root / prepare.CONTROL).read_text(), prepare.REQUIRES.replace(", postgis", "") + "\n")
            for name in hashes:
                if name.startswith(prepare.SQL): self.assertEqual((root / name).read_bytes(), prepare.EXCLUDED)
            receipt = json.loads((root / "cozyai-source-receipt.json").read_text())
            self.assertEqual(receipt["runtime_and_image_qualification"], "required")
            self.assertEqual(receipt["gateway_worker_start"], "RecoveryFinished")

    def test_gateway_startup_must_have_exactly_one_reviewed_declaration(self):
        for content in (b"no startup declaration", (prepare.GATEWAY_START * 2).encode()):
            with self.subTest(content=content), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                hashes = self.source(root)
                (root / prepare.GATEWAY).write_bytes(content)
                hashes[prepare.GATEWAY] = hashlib.sha256(content).hexdigest()
                control = (root / prepare.CONTROL).read_bytes()
                with patch.object(prepare, "HASHES", hashes), self.assertRaisesRegex(ValueError, "startup declaration"):
                    prepare.patch_source(root)
                self.assertEqual((root / prepare.CONTROL).read_bytes(), control)
                self.assertEqual((root / prepare.GATEWAY).read_bytes(), content)

    def test_drift_or_symlink_changes_nothing(self):
        for mode in ("drift", "symlink", "missing", "fifo"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as directory:
                root = pathlib.Path(directory)
                hashes = self.source(root)
                target = root / list(hashes)[-1]
                target.unlink()
                if mode == "drift": target.write_bytes(b"unreviewed")
                if mode == "symlink": target.symlink_to(root / "LICENSE")
                if mode == "fifo": os.mkfifo(target)
                control = (root / prepare.CONTROL).read_bytes()
                with patch.object(prepare, "HASHES", hashes), self.assertRaises((ValueError, OSError)):
                    prepare.patch_source(root)
                self.assertEqual((root / prepare.CONTROL).read_bytes(), control)
                self.assertFalse((root / "cozyai-source-receipt.json").exists())

    def test_archive_validation_precedes_extraction_and_never_overwrites(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            archive = root / "source.tar.gz"
            archive.write_bytes(b"unreviewed archive")
            target = root / "prepared"
            with self.assertRaisesRegex(ValueError, "digest mismatch"): prepare.prepare(archive, target)
            self.assertFalse(target.exists())
            target.mkdir()
            with self.assertRaisesRegex(ValueError, "must not exist"): prepare.prepare(archive, target)

    def test_exact_archive_is_prepared_and_staging_is_removed(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            source = root / "input"
            hashes = self.source(source)
            archive = root / "source.tar.gz"
            with tarfile.open(archive, "w:gz") as output: output.add(source, arcname="documentdb-source")
            digest = hashlib.sha256(archive.read_bytes()).hexdigest()
            with patch.object(prepare, "HASHES", hashes), patch.object(prepare, "ARCHIVE_SHA256", digest):
                prepare.prepare(archive, root / "prepared")
            self.assertTrue((root / "prepared/cozyai-source-receipt.json").exists())
            self.assertEqual(list(root.glob(".documentdb-prepare-*")), [])

    def test_archive_cannot_escape_staging(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            archive = root / "source.tar.gz"
            with tarfile.open(archive, "w:gz") as output:
                info = tarfile.TarInfo("../escape")
                info.size = 1
                output.addfile(info, io.BytesIO(b"x"))
            digest = hashlib.sha256(archive.read_bytes()).hexdigest()
            with patch.object(prepare, "ARCHIVE_SHA256", digest), self.assertRaises(tarfile.OutsideDestinationError):
                prepare.prepare(archive, root / "prepared")
            self.assertFalse((root / "escape").exists())
            self.assertFalse((root / "prepared").exists())
