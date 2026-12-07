import copy
import json
import unittest
from unittest.mock import Mock, patch, MagicMock

import workbench_qdrant_recovery as driver


class QdrantRecoveryTests(unittest.TestCase):
    def config(self):
        config = {"fixture": "workbench-e2e-recovery", "tenant": "tenant-bank",
                  "knowledge_base": "workbench-e2e-kb", "collection": "kb_fixture",
                  "points": 1, "dimensions": 2}
        for side in ("source", "restored"):
            config[side + "_url"] = "https://" + side + ".example"
            for suffix in ("_key_file", "_cert_file", "_client_key_file"):
                config[side + suffix] = side + suffix
        return config

    def responses(self):
        config = self.config()
        info = {"status": "green", "config": {"params": {
            "vectors": {"size": 2, "distance": "Cosine", "on_disk": True},
            "replication_factor": 3, "write_consistency_factor": 2, "on_disk_payload": True}},
            "payload_schema": {name: {"data_type": kind} for name, kind in driver.INDEXES.items()}}
        point = {"id": "00000000-0000-4000-8000-000000000001", "vector": [0.25, 0.75],
                 "payload": {"tenant": config["tenant"], "knowledge_base": config["knowledge_base"],
                             "document": "a" * 64, "groups": ["/bank/risk"], "acl_checked_at": 1000,
                             "text": driver.FIXTURE_TEXT}}
        snapshot = [info, {"count": 1}, {"points": [point], "next_page_offset": None}]
        return copy.deepcopy(snapshot) + copy.deepcopy(snapshot) + copy.deepcopy(snapshot)

    def test_real_read_contract_and_private_receipt(self):
        fetch = Mock(side_effect=self.responses())
        receipt = driver.exercise(self.config(), fetch)
        self.assertTrue(receipt["passed"])
        self.assertEqual(fetch.call_count, 9)
        self.assertEqual(receipt["writes"], 0)
        for call in fetch.call_args_list:
            if "scroll" in call.args[2]:
                self.assertTrue(call.args[3]["with_vector"])
                self.assertIn("consistency=all", call.args[2])
        encoded = json.dumps(receipt)
        for private in (driver.FIXTURE_TEXT, "/bank/risk", "tenant-bank", "source_key_file"):
            self.assertNotIn(private, encoded)

    def test_corrupt_or_incomplete_restore_fails(self):
        for mode in ("vector", "vector-order", "nan", "acl", "timestamp", "text", "foreign", "schema",
                     "count", "empty", "replicas", "status", "next-page", "source-changing", "deadline"):
            with self.subTest(mode=mode):
                values = self.responses()
                info, count, page = values[3:6]
                point = page["points"][0]
                if mode == "vector": point["vector"][0] = 0.5
                if mode == "vector-order": point["vector"].reverse()
                if mode == "nan": point["vector"][0] = float("nan")
                if mode == "acl": point["payload"]["groups"] = ["/bank/other"]
                if mode == "timestamp": point["payload"]["acl_checked_at"] += 1
                if mode == "text": point["payload"]["text"] = "private data"
                if mode == "foreign": point["payload"]["tenant"] = "other"
                if mode == "schema": del info["payload_schema"]["groups"]
                if mode == "count": count["count"] = 2
                if mode == "empty": page["points"] = []
                if mode == "replicas": info["config"]["params"]["replication_factor"] = 1
                if mode == "status": info["status"] = "yellow"
                if mode == "next-page": page["next_page_offset"] = "more"
                if mode == "source-changing": values[8]["points"][0]["payload"]["acl_checked_at"] += 1
                clock = Mock(side_effect=[0, 60 if mode == "deadline" else 1])
                with self.assertRaises((AssertionError, ValueError)):
                    driver.exercise(self.config(), Mock(side_effect=values), clock)

    def test_transport_uses_side_credentials_and_bounded_read(self):
        response = MagicMock()
        response.__enter__.return_value = response
        response.status = 200
        response.read.return_value = b'{"status":"ok","result":{"count":1}}'
        opener = Mock()
        opener.open.return_value = response
        context = Mock()
        with patch.object(driver, "private_file", side_effect=[b"private-api-key", b"private-client-key"]), \
                patch.object(driver.ssl, "create_default_context", return_value=context), \
                patch.object(driver.urllib.request, "build_opener", return_value=opener):
            result = driver.request(self.config(), "restored", "/points/count?consistency=all", {"exact": True})
        self.assertEqual(result, {"count": 1})
        request = opener.open.call_args.args[0]
        self.assertEqual(request.full_url, "https://restored.example/collections/kb_fixture/points/count?consistency=all")
        self.assertEqual(request.get_method(), "POST")
        self.assertEqual(request.get_header("Api-key"), "private-api-key")
        self.assertIsNone(request.get_header("Authorization"))
        self.assertEqual(json.loads(request.data), {"exact": True})
        self.assertEqual(opener.open.call_args.kwargs["timeout"], 15)
        response.read.assert_called_once_with(8 * 1024 * 1024 + 1)
        context.load_cert_chain.assert_called_once_with("restored_cert_file", "restored_client_key_file")

    def test_configuration_cannot_escape_collection_or_accept_empty_fixture(self):
        for key, value in (("collection", "../other"), ("points", 0), ("points", True),
                           ("points", 101), ("dimensions", 0), ("knowledge_base", "production"),
                           ("source_url", "http://source.example"),
                           ("restored_url", "https://source.example/"), ("extra", "unknown")):
            with self.subTest(key=key, value=value):
                config = self.config()
                config[key] = value
                fetch = Mock()
                with self.assertRaises(ValueError):
                    driver.exercise(config, fetch)
                fetch.assert_not_called()


if __name__ == "__main__":
    unittest.main()
