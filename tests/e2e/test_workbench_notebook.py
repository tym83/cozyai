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
    def test_hundred_requests_and_bounded_failure(self):
        for failure in (None, 'duplicate', 'deadline'):
            with self.subTest(failure=failure):
                current = [1000.0]
                def sleep(seconds):
                    current[0] += seconds
                credentials = Mock(side_effect=[(token('alice', 1030), 'tenant-workbench-e2e-bank'),
                                                 (token('alice', 1300), 'tenant-workbench-e2e-bank')])
                count = [0]
                def complete(**_kwargs):
                    count[0] += 1
                    if failure == 'deadline' and count[0] == 50:
                        current[0] += 900
                    identity = 'request-1' if failure == 'duplicate' else f'request-{count[0]}'
                    return types.SimpleNamespace(_request_id=identity, usage=types.SimpleNamespace(total_tokens=5))
                client = Mock()
                client.chat.completions.create.side_effect = complete
                def run():
                    return driver.exercise(client, credentials, 'alice', 'workbench-e2e-model',
                                           wall=lambda: current[0], monotonic=lambda: current[0], sleep=sleep, calls=100)
                if failure:
                    with self.assertRaises(AssertionError): run()
                else:
                    result = run()
                    self.assertEqual(len(result['request_ids']), 100)
                    self.assertEqual(sum(result['total_tokens']), 500)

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
