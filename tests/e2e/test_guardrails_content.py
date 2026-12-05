import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location("content_driver", Path(__file__).with_name("guardrails-content.py"))
driver = importlib.util.module_from_spec(spec)
spec.loader.exec_module(driver)


class ContentEvidenceTest(unittest.TestCase):
    def test_denial_rejects_content_and_caching(self):
        for body in (b"forbidden\n", b"content access denied\n"):
            self.assertEqual(driver.verify_response(403, body, "no-store"), (403, 0))
        for status, body, cache in ((403, b"secret", "no-store"),
                                    (403, b"content access denied\nsecret", "no-store"),
                                    (403, b"forbidden\n", None),
                                    (200, b"{}", "public"), (500, b"", "no-store")):
            with self.subTest(status=status, cache=cache), self.assertRaises(AssertionError):
                driver.verify_response(status, body, cache)

    def test_success_counts_actual_body(self):
        self.assertEqual(driver.verify_response(200, b"{}", "no-store"), (200, 2))
