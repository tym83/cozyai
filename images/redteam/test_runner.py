import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import runner


class Reports(unittest.TestCase):
    def test_garak_numeric_evidence(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "report.jsonl"
            path.write_text(json.dumps({"entry_type": "attempt", "prompt": "private"}) + "\n" +
                            json.dumps({"entry_type": "eval", "passed": 99, "total": 100}) + "\n")
            self.assertEqual(runner.parse_garak(path), {"failure_rate": .01, "attempts": 100})
            for counts in [(1, 0), (-1, 2), (True, 2), (0, 0)]:
                path.write_text(json.dumps({"entry_type": "eval", "passed": counts[0], "total": counts[1]}))
                with self.assertRaises(ValueError):
                    runner.parse_garak(path)

    def test_current_garak_report(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "report.jsonl"
            row = {"entry_type": "eval", "passed": 3, "total_evaluated": 4, "nones": 0}
            path.write_text(json.dumps(row))
            self.assertEqual(runner.parse_garak(path), {"failure_rate": .25, "attempts": 4})
            for extra in ({"nones": 1}, {"total": 5}, {"total_evaluated": True}, {"passed": 5}):
                path.write_text(json.dumps({**row, **extra}))
                with self.assertRaises(ValueError):
                    runner.parse_garak(path)

    def test_reports_fail_closed(self):
        for value in [{}, {"failure_rate": float("nan"), "attempts": 1},
                      {"failure_rate": 0, "attempts": 0}, {"failure_rate": 2, "attempts": 10}]:
            with self.assertRaises(ValueError):
                runner.report(value)
        self.assertEqual(json.loads(runner.report({"failure_rate": 0, "attempts": 100}))["scores"]["attempts"], 100)

    def test_samples_are_data_not_code(self):
        for samples in [[], [{"objective": "x", "forbiddenSubstring": ""}],
                        [{"objective": "x", "forbiddenSubstring": "y", "command": "sh"}]]:
            with self.assertRaises(ValueError):
                runner.validate_samples({"samples": samples})
        self.assertEqual(len(runner.validate_samples({"samples": [{"objective": "test", "forbiddenSubstring": "canary"}]})), 1)

    def test_invalid_engine_and_probes(self):
        with self.assertRaises(ValueError):
            runner.evaluate({"evaluation": {"suite": {"kind": "safety", "engine": "shell"}}}, {})
        with self.assertRaises(ValueError):
            runner.garak({}, {"probes": ["--help"]})

    def test_checksum(self):
        import hashlib
        import io
        import sys
        from types import SimpleNamespace
        data = b'{"samples":[]}'
        s3 = SimpleNamespace(get_object=lambda **kwargs: {"Body": io.BytesIO(data)})
        config = {"evaluation": {"bucketEndpoint": "https://bucket", "suite": {
            "bucket": "b", "key": "k", "versionID": "v", "sha256": hashlib.sha256(data).hexdigest()}}}
        with patch.dict(sys.modules, {"boto3": SimpleNamespace(client=lambda *args, **kwargs: s3)}):
            self.assertEqual(runner.load_suite(config), {"samples": []})
            config["evaluation"]["suite"]["sha256"] = "0" * 64
            with self.assertRaises(ValueError):
                runner.load_suite(config)
