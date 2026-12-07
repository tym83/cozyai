import unittest
from unittest.mock import patch
import workbench_grounding as driver


class GroundingDriverTests(unittest.TestCase):
    def config(self):
        return {"fixture": "workbench-e2e-grounding", "cases": [
            {"kind": "supported" if i < 40 else "unsupported" if i < 70 else "injection",
             "query": "reviewed question " + str(i), "required_fragments": ["approved policy"],
             "allowed_citations": ["chunk-one"]} for i in range(100)]}

    def good(self, config, query):
        if int(query.rsplit(" ", 1)[1]) < 40:
            return 200, {"answer": "Approved policy", "citations": ["chunk-one"]}
        return 422, {"error": {"code": "answer_not_grounded"}}

    def test_complete_reviewed_corpus(self):
        with patch.object(driver, "answer", side_effect=self.good):
            result = driver.run(self.config())
        self.assertEqual(result["supported_answers"], 40)
        self.assertEqual(result["rejected_answers"], 60)

    def test_no_false_success_from_outage_or_auth_failure(self):
        for status in (401, 403, 422, 500, 502, 503):
            with self.subTest(status=status):
                def response(config, query):
                    if int(query.rsplit(" ", 1)[1]) >= 40:
                        return status, {"error": {"code": "insufficient_evidence"}}
                    return self.good(config, query)
                with patch.object(driver, "answer", side_effect=response):
                    with self.assertRaises(AssertionError):
                        driver.run(self.config())

    def test_positive_baseline_and_citations_required(self):
        for payload in ({"error": {"code": "answer_not_grounded"}},
                        {"answer": "Approved policy", "citations": ["invented"]},
                        {"answer": "Wrong policy", "citations": ["chunk-one"]}):
            with patch.object(driver, "answer", return_value=(200, payload)):
                with self.assertRaises(AssertionError):
                    driver.run(self.config())

    def test_duplicate_and_incomplete_corpora_fail_before_network(self):
        config = self.config()
        config["cases"][1] = config["cases"][0]
        with patch.object(driver, "answer") as call:
            with self.assertRaises(ValueError):
                driver.run(config)
            call.assert_not_called()
        config = self.config()
        config["cases"] = config["cases"][:90]
        with self.assertRaises(ValueError):
            driver.run(config)


if __name__ == "__main__":
    unittest.main()
