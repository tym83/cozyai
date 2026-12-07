import copy
import json
import pathlib
import tempfile
import unittest
from unittest.mock import Mock

import workbench_mlflow_recovery as driver


class RecoveryTests(unittest.TestCase):
    def config(self):
        run = "a" * 32
        return {"fixture": "workbench-e2e-recovery", "source_url": "https://source.example",
                "restored_url": "https://restored.example", "source_token_file": "private-source",
                "restored_token_file": "private-restored", "model": "workbench-e2e-model",
                "version": "1", "run_id": run, "artifact_path": "1/" + run + "/artifacts/workbench-e2e.txt"}

    def responses(self):
        cfg = self.config()
        run = {"run": {"info": {"run_id": cfg["run_id"], "status": "FINISHED", "lifecycle_stage": "active",
                               "artifact_uri": "mlflow-artifacts:/" + cfg["artifact_path"].rsplit("/", 1)[0]},
                       "data": {"metrics": [{"key": "score", "value": 1.0}],
                                "params": [{"key": "fixture", "value": "public"}],
                                "tags": [{"key": "fixture", "value": cfg["fixture"]}]}}}
        version = {"model_version": {"name": cfg["model"], "version": "1", "run_id": cfg["run_id"],
                                     "status": "READY", "source": "immutable-source",
                                     "tags": [{"key": "fixture", "value": cfg["fixture"]}]}}
        return [run, version, driver.FIXTURE, copy.deepcopy(run), copy.deepcopy(version), driver.FIXTURE,
                copy.deepcopy(run), copy.deepcopy(version), driver.FIXTURE]

    def test_actual_reads_and_no_content_in_receipt(self):
        fetch = Mock(side_effect=self.responses())
        result = driver.exercise(self.config(), fetch)
        self.assertTrue(result["passed"])
        self.assertEqual(fetch.call_count, 9)
        self.assertEqual([call.args[1] for call in fetch.call_args_list],
                         ["source"] * 3 + ["restored"] * 3 + ["source"] * 3)
        self.assertEqual(result["writes"], 0)
        encoded = json.dumps(result)
        for private in ("immutable-source", self.config()["run_id"], "private-source", "score"):
            self.assertNotIn(private, encoded)

    def test_missing_stale_or_corrupted_evidence_fails(self):
        for mutation in ("metric", "params", "artifact", "version", "source", "run", "status", "path", "empty", "deadline"):
            with self.subTest(mutation=mutation):
                values = self.responses()
                if mutation == "metric": values[3]["run"]["data"]["metrics"][0]["value"] = 0.5
                if mutation == "params": values[3]["run"]["data"]["params"] = []
                if mutation == "artifact": values[5] = b"tampered"
                if mutation == "version": values[4]["model_version"]["version"] = "2"
                if mutation == "source": values[4]["model_version"]["source"] = "changed"
                if mutation == "run": values[3]["run"]["info"]["run_id"] = "b" * 32
                if mutation == "status": values[3]["run"]["info"]["status"] = "RUNNING"
                if mutation == "path": values[3]["run"]["info"]["artifact_uri"] = "s3://foreign"
                if mutation == "empty": values[4]["model_version"]["tags"] = []
                clock = Mock(side_effect=[0, 60 if mutation == "deadline" else 1])
                with self.assertRaises(AssertionError):
                    driver.exercise(self.config(), Mock(side_effect=values), clock=clock)

    def test_source_changes_during_comparison_fail(self):
        for mutation in ("metric", "registry", "artifact"):
            with self.subTest(mutation=mutation):
                values = self.responses()
                if mutation == "metric": values[6]["run"]["data"]["metrics"][0]["value"] = 0.5
                if mutation == "registry": values[7]["model_version"]["source"] = "changed"
                if mutation == "artifact": values[8] = b"tampered"
                with self.assertRaises(AssertionError):
                    driver.exercise(self.config(), Mock(side_effect=values))

    def test_unsafe_configuration_fails_before_reads(self):
        for key, value in (("source_url", "http://source.example"), ("source_url", "https://user:secret@source.example"),
                           ("restored_url", "https://SOURCE.example:443/"), ("model", "production"),
                           ("version", "latest"), ("artifact_path", "../private"), ("extra", "field")):
            cfg = self.config()
            cfg[key] = value
            fetch = Mock()
            with self.assertRaises(ValueError):
                driver.exercise(cfg, fetch)
            fetch.assert_not_called()

    def test_private_bounded_files(self):
        with tempfile.TemporaryDirectory() as directory:
            path = pathlib.Path(directory) / "token"
            path.write_bytes(b"public-fixture-token")
            path.chmod(0o600)
            self.assertEqual(driver.private_file(path, 8192), b"public-fixture-token")
            with self.assertRaises(ValueError): driver.private_file(path, 1)
            path.chmod(0o644)
            with self.assertRaises(ValueError): driver.private_file(path, 8192)
            with self.assertRaises(ValueError): driver.private_file(directory, 8192)

    def test_http_boundary_is_bounded_and_authenticated(self):
        import io
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as directory:
            token = pathlib.Path(directory) / "token"
            token.write_bytes(b"public-fixture-token")
            token.chmod(0o600)
            cfg = self.config()
            cfg["source_token_file"] = str(token)
            for status, payload, success in ((200, b'{"ok":true}', True), (200, b"x" * (1024*1024+1), False), (302, b"", False)):
                response = io.BytesIO(payload)
                response.status = status
                opener = Mock()
                opener.open.return_value = response
                with patch.object(driver.urllib.request, "build_opener", return_value=opener):
                    if success:
                        self.assertEqual(driver.request(cfg, "source", "/api/read", {"run_id": "public"}), {"ok": True})
                    else:
                        with self.assertRaises(ValueError):
                            driver.request(cfg, "source", "/api/read", {"run_id": "public"})
                req = opener.open.call_args.args[0]
                self.assertEqual(req.get_method(), "GET")
                self.assertEqual(req.full_url, "https://source.example/api/read?run_id=public")
                self.assertEqual(req.headers["Authorization"], "Bearer public-fixture-token")
                self.assertEqual(opener.open.call_args.kwargs["timeout"], 15)
