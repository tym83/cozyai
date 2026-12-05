import base64
import json
import types
import unittest
from unittest.mock import Mock

import workbench_notebook as driver


def token(subject, expires):
    payload = base64.urlsafe_b64encode(json.dumps({"sub": subject, "exp": expires}).encode()).decode().rstrip("=")
    return "fixture." + payload + ".signature"


class NotebookDriverTests(unittest.TestCase):
    def test_renewal_and_failure_semantics(self):
        for failure in (None, "stale", "subject", "tenant", "usage", "request_id"):
            with self.subTest(failure=failure):
                current = [1000.0]
                def sleep(seconds):
                    current[0] += seconds
                first = token("alice", 1030)
                second = first if failure == "stale" else token("bob" if failure == "subject" else "alice", 1300)
                credentials = Mock(side_effect=[(first, "tenant-workbench-e2e-bank"), (second, "foreign" if failure == "tenant" else "tenant-workbench-e2e-bank")])
                client = Mock()
                client.chat.completions.create.side_effect = [
                    types.SimpleNamespace(_request_id="first", usage=types.SimpleNamespace(total_tokens=0 if failure == "usage" else 3)),
                    types.SimpleNamespace(_request_id="first" if failure == "request_id" else "second", usage=types.SimpleNamespace(total_tokens=4))]
                def run():
                    return driver.exercise(client, credentials, "alice", "workbench-e2e-model", wall=lambda:current[0], monotonic=lambda:current[0], sleep=sleep)
                if failure:
                    with self.assertRaises((AssertionError, ValueError)):
                        run()
                else:
                    result = run()
                    self.assertTrue(result["passed"])
                    self.assertEqual(result["request_ids"], ["first", "second"])
                    self.assertEqual(result["renewal_seconds"], 32)
                    self.assertNotIn(first, json.dumps(result))
                    self.assertNotIn("alice", json.dumps(result))

    def test_non_fixture_and_long_token_lifetime_fail(self):
        for tenant, expiry in (("tenant-bank", 1030), ("tenant-workbench-e2e-bank", 2000)):
            with self.assertRaises(ValueError):
                driver.exercise(Mock(), lambda:(token("alice", expiry),tenant), "alice", "workbench-e2e-model", wall=lambda:1000)
