import io
import json
import ssl
import unittest
import urllib.error
from unittest.mock import MagicMock, Mock, patch

import workbench_qdrant_rotation as driver


class RotationTests(unittest.TestCase):
    def config(self):
        return {"fixture": "workbench-e2e-rotation", "tenant": "tenant-fixture",
                "knowledge_base": "workbench-e2e-kb", "collection": "kb_fixture",
                "dimensions": 2, "points": 1, "peers": ["https://peer1.example", "https://peer2.example", "https://peer3.example"],
                "old_key_file": "old-key", "new_key_file": "new-key", "cert_file": "client.crt", "client_key_file": "client.key"}

    def run_case(self, mode):
        config = self.config()
        state = {"ready": False, "time": 0, "round": 0}
        ready = Mock(side_effect=lambda _value: state.update(ready=True))

        def probe(peer, kind):
            identity = config["peers"].index(peer) + 1
            value = {"state": "allowed", "peer_id": identity, "members": {"1", "2", "3"}, "snapshot": {"fixture": "private-fixture"}}
            if not state["ready"]:
                if mode == "duplicate": value["peer_id"] = 1
                if mode == "initial-old-denied" and kind == "old": return {"state": "denied"}
                return value if kind == "old" or mode == "initial-new-allowed" else {"state": "denied"}
            if mode == "outage": raise urllib.error.URLError("private network diagnostic")
            if mode == "rolling-restart" and identity == 1 and state["round"] < 2:
                return {"state": "unavailable"}
            if mode == "restart-timeout" and identity == 1:
                return {"state": "unavailable"}
            if mode == "slow-restart" and identity == 1:
                state["time"] += 31
                return {"state": "unavailable"}
            if mode == "two-restarts" and identity in (1, 2):
                return {"state": "unavailable"}
            if mode == "both-denied": return {"state": "denied"}
            if mode == "changed-data": value["snapshot"] = {"changed": True}
            if mode == "changed-peer": value["peer_id"] = 99
            if mode == "pending" and state["round"] == 0:
                return value if kind == "old" else {"state": "partial"}
            if kind == "new": return value
            if mode == "old-still-allowed": return value
            if mode == "partial-denial": return {"state": "partial"}
            return {"state": "denied"}

        def pause(_seconds):
            state["round"] += 1
            state["time"] += 300 if mode in ("old-still-allowed", "partial-denial") else 5

        result = driver.exercise(config, probe, clock=lambda: state["time"], pause=pause, ready=ready)
        ready.assert_called_once()
        self.assertNotIn("private-fixture", json.dumps(result))
        self.assertNotIn("peer1", json.dumps(result))
        return result

    def test_rotation_requires_two_complete_rounds(self):
        for mode in ("success", "pending", "rolling-restart"):
            receipt = self.run_case(mode)
            self.assertTrue(receipt["passed"])
            self.assertEqual(receipt["consecutive_rounds"], 2)
            self.assertEqual(receipt["writes"], 0)
            if mode == "rolling-restart":
                self.assertEqual(receipt["longest_observed_restart_seconds"], 10)
                self.assertEqual(receipt["peer_restart_deadline_seconds"], 60)

    def test_outage_partial_denial_or_changed_data_cannot_pass(self):
        for mode in ("duplicate", "initial-old-denied", "initial-new-allowed", "outage", "both-denied",
                     "changed-data", "changed-peer", "old-still-allowed", "partial-denial", "restart-timeout", "two-restarts", "slow-restart"):
            with self.subTest(mode=mode), self.assertRaises((AssertionError, TimeoutError, urllib.error.URLError)):
                self.run_case(mode)

    def test_three_distinct_origins_and_fixture_required(self):
        for mutate in (lambda c: c.update(peers=c["peers"][:2]),
                       lambda c: c["peers"].__setitem__(1, c["peers"][0] + "/"),
                       lambda c: c["peers"].__setitem__(0, "http://peer.example"),
                       lambda c: c.update(collection="../foreign"),
                       lambda c: c.update(knowledge_base="production")):
            config = self.config()
            mutate(config)
            with self.assertRaises(ValueError): driver.validate(config)

    def test_only_explicit_auth_denials_count(self):
        probe = driver.Probe.__new__(driver.Probe)
        probe.config, probe.keys, probe.opener = self.config(), {"old": "retired-key"}, Mock()
        for status in (401, 403, 404, 429, 500, 503):
            body = io.BytesIO(b"private source error")
            probe.opener.open.side_effect = urllib.error.HTTPError("https://peer.example", status, "private", {}, body)
            if status in (401, 403): self.assertIsNone(probe.read(probe.config["peers"][0], "old", "/cluster", None))
            else:
                with self.assertRaises(ValueError): probe.read(probe.config["peers"][0], "old", "/cluster", None)
            self.assertTrue(body.closed)
        probe.opener.open.side_effect = urllib.error.URLError(ssl.SSLError("handshake failed"))
        with self.assertRaises(urllib.error.URLError): probe.read(probe.config["peers"][0], "old", "/cluster", None)

    def test_restart_transport_failures_never_count_as_denial(self):
        probe = driver.Probe.__new__(driver.Probe)
        probe.config, probe.keys, probe.opener = self.config(), {"old": "retired-key"}, Mock()
        for failure in (urllib.error.URLError(ConnectionRefusedError()),
                        urllib.error.URLError(TimeoutError()), ConnectionResetError(), TimeoutError(),
                        urllib.error.HTTPError('https://peer.example', 503, 'unavailable', {}, io.BytesIO(b'private'))):
            with self.subTest(failure=type(failure).__name__):
                probe.opener.open.side_effect = failure
                self.assertEqual(probe(probe.config['peers'][0], 'old'), {'state': 'unavailable'})

    def test_every_route_must_reject_retired_key(self):
        probe = driver.Probe.__new__(driver.Probe)
        probe.config = self.config()
        probe.read = Mock(side_effect=[None] * 4)
        self.assertEqual(probe(probe.config["peers"][0], "old"), {"state": "denied"})
        self.assertEqual(probe.read.call_count, 4)
        probe.read = Mock(side_effect=[None, None, None, {"points": []}])
        self.assertEqual(probe(probe.config["peers"][0], "old"), {"state": "partial"})

    def test_key_bytes_are_frozen_and_transport_is_bounded(self):
        config = self.config()
        response = MagicMock()
        response.__enter__.return_value = response
        response.status = 200
        response.read.return_value = b'{"status":"ok","result":{"status":"enabled"}}'
        opener = Mock()
        opener.open.return_value = response
        context = Mock()
        with patch.object(driver, "private_file", side_effect=[b"old-material", b"new-material", b"private-pem"]) as files, \
                patch.object(driver.ssl, "create_default_context", return_value=context), \
                patch.object(driver.urllib.request, "build_opener", return_value=opener):
            probe = driver.Probe(config)
            config["old_key_file"] = "replaced-file"
            probe.read(config["peers"][0], "old", "/cluster", None)
            self.assertEqual(files.call_count, 3)
        request = opener.open.call_args.args[0]
        self.assertEqual(request.get_header("Api-key"), "old-material")
        self.assertEqual(request.full_url, "https://peer1.example/cluster")
        self.assertEqual(opener.open.call_args.kwargs["timeout"], 15)
        response.read.assert_called_once_with(8 * 1024 * 1024 + 1)
        context.load_cert_chain.assert_called_once_with("client.crt", "client.key")

    def test_allowed_probe_validates_actual_collection_and_payload(self):
        from test_workbench_qdrant_recovery import QdrantRecoveryTests
        fixture = QdrantRecoveryTests()
        probe = driver.Probe.__new__(driver.Probe)
        probe.config = fixture.config()
        cluster = {"status": "enabled", "peer_id": 1, "peers": {"1": {}, "2": {}, "3": {}}}
        probe.read = Mock(side_effect=[cluster] + fixture.responses()[:3])
        result = probe("https://peer1.example", "old")
        self.assertEqual(result["state"], "allowed")
        self.assertEqual(result["peer_id"], 1)
        self.assertEqual(len(result["snapshot"]["points"]), 1)
        values = fixture.responses()[:3]
        values[2]["points"][0]["payload"]["tenant"] = "foreign"
        probe.read = Mock(side_effect=[cluster] + values)
        with self.assertRaises(AssertionError): probe("https://peer1.example", "old")
