import unittest
from unittest.mock import MagicMock, patch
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



class ReferenceDriverTests(unittest.TestCase):
    def test_expected_no_content_status_is_enforced(self):
        for status in (200, 204):
            opener = MagicMock()
            response = opener.open.return_value.__enter__.return_value
            response.status, response.read.return_value = status, b''
            with patch.object(workbench.pathlib.Path, 'read_text', return_value='token'), \
                    patch.object(workbench.urllib.request, 'build_opener', return_value=opener):
                if status == 204:
                    self.assertEqual(workbench.request('https://fixture/check', 'token', expected_status=204), {})
                else:
                    with self.assertRaises(ValueError):
                        workbench.request('https://fixture/check', 'token', expected_status=204)

    def test_last_request_cannot_exceed_revocation_deadline(self):
        with patch.object(workbench, 'documents', side_effect=[{'restricted', 'public'}, set(), {'public'}, {'public'}]), \
                patch.object(workbench, 'request'), patch.object(workbench.time, 'sleep'), \
                patch.object(workbench.time, 'monotonic', side_effect=[0, 0, 0, 901]):
            with self.assertRaises(AssertionError): workbench.run(DriverTests().config())

    def test_saved_reference_revocation_requires_independent_control(self):
        config = DriverTests().config()
        config['references_url'] = 'https://fixture/v1/references/authorize'
        saved = {'restricted': [{'id': 'r'}], 'public': [{'id': 'p'}]}
        for outcomes, passed in (([True, True, False, True, False, True, False], True),
                                 ([True, True, False, False], False),
                                 ([True, True, True], False)):
            with self.subTest(outcomes=outcomes), \
                    patch.object(workbench, 'saved_references', return_value=saved), \
                    patch.object(workbench, 'references_allowed', side_effect=outcomes), \
                    patch.object(workbench, 'documents', side_effect=[{'restricted', 'public'}, set(), {'public'}, {'public'}]), \
                    patch.object(workbench, 'request'), patch.object(workbench.time, 'sleep'):
                if passed:
                    result = workbench.run(config)
                    self.assertEqual(result['saved_reference_authorization'], 'passed')
                    self.assertEqual(result['history_and_traces'], 'not_tested')
                else:
                    with self.assertRaises(AssertionError): workbench.run(config)

    def test_only_explicit_source_denial_counts(self):
        for status in (401, 403, 429, 500, 503):
            with self.subTest(status=status), patch.object(workbench, 'request', side_effect=workbench.HTTPStatusError(status)):
                if status == 403:
                    self.assertFalse(workbench.references_allowed({'references_url': 'https://fixture/check'}, 'token', []))
                else:
                    with self.assertRaises(workbench.HTTPStatusError):
                        workbench.references_allowed({'references_url': 'https://fixture/check'}, 'token', [])

    def test_reference_capture_binds_exact_content(self):
        config = DriverTests().config()
        config.update(search_url='https://fixture/search', query='public fixture')
        chunks = [{'id': 'a', 'text': 'public content', 'acl': {'document': 'restricted'}},
                  {'id': 'b', 'text': 'control content', 'acl': {'document': 'public'}}]
        with patch.object(workbench, 'request', return_value={'chunks': chunks}):
            saved = workbench.saved_references(config)
        self.assertEqual(saved['restricted'][0]['sha256'], workbench.hashlib.sha256(b'public content').hexdigest())
        for invalid in ([], chunks[:1], chunks + [chunks[0]]):
            with patch.object(workbench, 'request', return_value={'chunks': invalid}):
                with self.assertRaises((ValueError, AssertionError)): workbench.saved_references(config)

if __name__ == '__main__':
    unittest.main()
