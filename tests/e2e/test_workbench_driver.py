import unittest
from unittest.mock import patch
import workbench


class DriverTests(unittest.TestCase):
    def config(self):
        return {"fixture": "workbench-e2e-test", "revoked_document": "restricted",
                "baseline_document": "public", "allowed_token_file": "allowed",
                "denied_token_file": "denied", "source_revocation_url": "https://fixture/revoke",
                "source_admin_token_file": "admin"}

    def test_requires_positive_and_independent_baseline(self):
        for results in ([set()], [{"restricted", "public"}, {"restricted"}],
                        [{"restricted", "public"}, set(), set()]):
            with self.subTest(results=results), patch.object(workbench, "documents", side_effect=results), \
                    patch.object(workbench, "request"), patch.object(workbench.time, "sleep"):
                with self.assertRaises(AssertionError):
                    workbench.run(self.config())

    def test_revocation_needs_two_successful_queries(self):
        results = [{"restricted", "public"}, set(), {"restricted", "public"}, {"public"}, {"public"}]
        with patch.object(workbench, "documents", side_effect=results), \
                patch.object(workbench, "request") as revoke, patch.object(workbench.time, "sleep"):
            result = workbench.run(self.config())
        self.assertTrue(result["passed"])
        self.assertEqual(result["history_and_traces"], "not_tested")
        revoke.assert_called_once()

    def test_source_adapter_does_not_receive_retrieval_certificate(self):
        config = self.config()
        config.update(client_cert_file="retrieval.crt", client_key_file="retrieval.key")
        results = [{"restricted", "public"}, set(), {"public"}, {"public"}]
        with patch.object(workbench, "documents", side_effect=results), \
                patch.object(workbench, "request") as revoke, patch.object(workbench.time, "sleep"):
            workbench.run(config)
        self.assertIsNone(revoke.call_args.kwargs["tls"])

    def test_rejects_credentials_and_queries_before_reading_token(self):
        for url in ("https://:secret@example.test/v1/search", "https://example.test/?secret=value"):
            with self.subTest(url=url), patch.object(workbench.pathlib.Path, "read_text") as read:
                with self.assertRaises(ValueError):
                    workbench.request(url, "unused")
                read.assert_not_called()

    def test_refuses_nonfixture_mutation(self):
        config = self.config()
        config["fixture"] = "real-customer-data"
        with patch.object(workbench, "request") as revoke:
            with self.assertRaises(ValueError):
                workbench.run(config)
            revoke.assert_not_called()


if __name__ == "__main__":
    unittest.main()
