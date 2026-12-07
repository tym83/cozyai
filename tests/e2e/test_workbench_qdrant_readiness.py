import copy
import unittest
from unittest.mock import Mock

import workbench_qdrant_readiness as driver


class ReadinessTests(unittest.TestCase):
    def config(self):
        return {"context": "fixture", "namespace": "tenant-fixture", "release": "workbench-e2e-health",
                "target": "workbench-e2e-health-qdrant-0"}

    def objects(self):
        config = self.config()
        pods = [{"metadata": {"name": config["release"] + "-qdrant-" + str(i), "uid": "uid-" + str(i)},
                 "status": {"conditions": [{"type": "Ready", "status": "True"}]}} for i in range(3)]
        endpoints = [{"targetRef": {"kind": "Pod", "namespace": config["namespace"], **pod["metadata"]},
                      "conditions": {"ready": True}} for pod in pods]
        return {"items": pods}, {"items": [{"endpoints": endpoints}]}

    def test_snapshot_requires_exact_current_pod_identities(self):
        pods, slices = self.objects()
        result = driver.snapshot(self.config(), Mock(side_effect=[pods, slices]))
        self.assertEqual(result[1], result[2])
        self.assertEqual(len(result[0]), 3)
        for mutation in (lambda p, s: p["items"].pop(),
                         lambda p, s: p["items"][0]["metadata"].update(deletionTimestamp="now"),
                         lambda p, s: s["items"][0]["endpoints"][0]["targetRef"].update(uid="stale"),
                         lambda p, s: s["items"][0]["endpoints"][0]["targetRef"].update(namespace="foreign"),
                         lambda p, s: s["items"].clear()):
            p, s = copy.deepcopy(pods), copy.deepcopy(slices)
            mutation(p, s)
            with self.assertRaises(AssertionError):
                driver.snapshot(self.config(), Mock(side_effect=[p, s]))

    def test_unknown_endpoint_readiness_is_serving(self):
        pods, slices = self.objects()
        pods["items"][0]["status"]["conditions"][0]["status"] = "False"
        slices["items"][0]["endpoints"][0]["conditions"] = {}
        _, ready, serving = driver.snapshot(self.config(), Mock(side_effect=[pods, slices]))
        self.assertNotIn(self.config()["target"], ready)
        self.assertIn(self.config()["target"], serving)
        slices["items"][0]["endpoints"][0]["conditions"]["ready"] = False
        _, ready, serving = driver.snapshot(self.config(), Mock(side_effect=[pods, slices]))
        self.assertEqual(ready, serving)

    def exercise(self, mode):
        config = self.config()
        identities = {config["release"] + "-qdrant-" + str(i): str(i) for i in range(3)}
        peers, others = set(identities), set(identities) - {config["target"]}
        state = {"time": 0, "phase": "initial"}

        def observe():
            current = dict(identities)
            if state["phase"] == "initial":
                return current, peers, peers if mode != "bad-baseline" else others
            if mode == "outage": raise OSError("private diagnostic")
            if mode == "replacement": current[config["target"]] = "replaced"
            if mode == "other-failed": return current, set(), set()
            if mode == "never-failed": return current, peers, peers
            if state["phase"] == "baseline_verified":
                return current, others, peers if mode == "stale-endpoint" else others
            if mode == "never-recovered": return current, others, others
            return current, peers, peers

        def pause(seconds):
            state["time"] += seconds

        def emit(value):
            state["phase"] = value["phase"]

        return driver.exercise(config, observe, clock=lambda: state["time"], pause=pause, emit=emit)

    def test_success_requires_exclusion_then_two_recovered_observations(self):
        receipt = self.exercise("success")
        self.assertTrue(receipt["passed"])
        self.assertEqual(receipt["consecutive_recovery_observations"], 2)
        self.assertEqual(receipt["writes"], 0)
        self.assertEqual(receipt["recovery_seconds"], 1)

    def test_no_fault_stale_endpoint_outage_or_replacement_cannot_pass(self):
        for mode in ("bad-baseline", "outage", "replacement", "other-failed", "never-failed", "stale-endpoint", "never-recovered"):
            with self.subTest(mode=mode), self.assertRaises((AssertionError, TimeoutError, OSError)):
                self.exercise(mode)

    def test_only_three_peer_disposable_fixture_is_accepted(self):
        for change in ({"release": "production"}, {"target": "foreign"}, {"namespace": "../foreign"}, {"extra": "ignored"}):
            with self.assertRaises(ValueError):
                driver.validate(self.config() | change)
