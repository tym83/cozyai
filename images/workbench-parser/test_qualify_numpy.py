import hashlib
import pathlib
import tempfile
import types
import unittest
from unittest.mock import patch

import qualify_numpy


class NumPyDistributionTests(unittest.TestCase):
    def test_hash_drift_preserves_file_and_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            path = pathlib.Path(directory) / "dataset.csv"
            path.write_bytes(b"changed upstream data")
            with self.assertRaises(ValueError):
                qualify_numpy.exclude_dataset(path, "0" * 64)
            self.assertTrue(path.exists())

    def test_symlink_is_not_followed(self):
        with tempfile.TemporaryDirectory() as directory:
            original = pathlib.Path(directory) / "keep"
            original.write_bytes(b"keep")
            link = pathlib.Path(directory) / "dataset.csv"
            link.symlink_to(original)
            with self.assertRaises(ValueError):
                qualify_numpy.exclude_dataset(link, hashlib.sha256(b"keep").hexdigest())
            self.assertTrue(original.exists())

    def test_exact_exclusion_keeps_runtime_and_notice(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            dataset = root / qualify_numpy.DATASET
            dataset.parent.mkdir(parents=True)
            dataset.write_bytes(b"public test fixture")
            runtime, notice = root / "runtime.so", root / "LICENSE"
            runtime.write_bytes(b"runtime fixture")
            notice.write_bytes(b"license fixture")
            distribution = types.SimpleNamespace(version=qualify_numpy.VERSION,
                                                 locate_file=lambda name: root / name)
            receipt = root / "receipt.json"
            with patch.object(qualify_numpy, "SHA256", hashlib.sha256(dataset.read_bytes()).hexdigest()):
                qualify_numpy.qualify(distribution, receipt)
            self.assertFalse(dataset.exists())
            self.assertEqual(runtime.read_bytes(), b"runtime fixture")
            self.assertEqual(notice.read_bytes(), b"license fixture")
            self.assertIn('"full_image_qualification": "not_asserted"', receipt.read_text())

    def test_new_version_does_not_remove_anything(self):
        distribution = types.SimpleNamespace(version="unreviewed")
        with self.assertRaises(ValueError):
            qualify_numpy.qualify(distribution, "unused-receipt.json")


if __name__ == "__main__":
    unittest.main()
