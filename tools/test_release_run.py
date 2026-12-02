import json
import pathlib
import tempfile
import unittest
from release_run import generate


class ReleaseRunTests(unittest.TestCase):
    def test_missing_inventory_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ValueError):
                generate(tmp, "a" * 40, "run")

    def test_wrong_subject_fails_before_packaging(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            (root / "subjects").mkdir()
            for name in ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "downloader"):
                for variant in ("standard", "fips"):
                    name_variant = name + "-" + variant
                    (root / "subjects" / (name_variant + ".json")).write_text(json.dumps({"name": name_variant, "image": "test", "digest": "sha256:" + "a" * 64}))
                    d = root / "materials" / ("materials-" + name_variant)
                    d.mkdir(parents=True)
                    (d / "image.txt").write_text("wrong-subject")
            with self.assertRaisesRegex(ValueError, "subject mismatch"):
                generate(root, "a" * 40, "run")
