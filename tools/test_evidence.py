import json
import pathlib
import tempfile
import unittest
import evidence


class EvidenceTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = pathlib.Path(self.tmp.name)
        (self.root / "result.json").write_text('{"passed":true}')
        self.run = {"schema": "cozyai.evidence/v1", "commit": "a" * 40,
                    "runID": "test-1", "environment": "unit-test", "startedAt": "2026-12-02T00:00:00Z",
                    "scenarios": [{"id": k, "status": "passed", "artifacts": ["result.json"]}
                                  for k in evidence.CONTROLS]}
        self.write()

    def write(self):
        (self.root / "run.json").write_text(json.dumps(self.run))

    def test_deterministic(self):
        a = evidence.pack(self.root, self.root / "a.tgz", self.root / "result.json")
        b = evidence.pack(self.root, self.root / "b.tgz", self.root / "result.json")
        self.assertEqual(a.read_bytes(), b.read_bytes())

    def test_reject_missing_failed_duplicate(self):
        for change in (lambda: self.run["scenarios"].pop(),
                       lambda: self.run["scenarios"][0].update(status="skipped"),
                       lambda: self.run["scenarios"].append(self.run["scenarios"][0])):
            saved = json.loads(json.dumps(self.run))
            change()
            self.write()
            with self.assertRaises(ValueError):
                evidence.load_run(self.root)
            self.run = saved

    def test_reject_escape_and_symlink(self):
        (self.root / "link").symlink_to(self.root / "result.json")
        for name in ("../result.json", "/etc/passwd", "link"):
            self.run["scenarios"][0]["artifacts"] = [name]
            self.write()
            with self.assertRaises(ValueError):
                evidence.load_run(self.root)

    def test_missing_artifact(self):
        (self.root / "result.json").unlink()
        with self.assertRaises(FileNotFoundError):
            evidence.load_run(self.root)


if __name__ == "__main__":
    unittest.main()
