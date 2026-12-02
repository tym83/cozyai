import json
import unittest
from unittest.mock import patch
import runner

class RunnerTests(unittest.TestCase):
    def config(self, kind):
        return {"evaluation": {"suite": {"kind": kind, "judge": "pinned-judge"}, "gatewayURL": "https://gateway/v1"}, "targetURL": "http://target/v1", "targetModel": "model"}

    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_golden_and_rag(self):
        suite = {"samples": [{"question": "Q", "reference": "A", "contexts": ["A"]}]}
        for kind, expected in [("golden", {"score": .75}), ("rag", {"faithfulness": .75, "context_recall": .75})]:
            calls = []
            def chat(base, model, messages, key):
                calls.append((base, model))
                return '{"score":0.75}' if model == "pinned-judge" else "answer"
            with patch.object(runner, "chat", side_effect=chat):
                self.assertEqual(runner.evaluate(self.config(kind), suite), expected)
            self.assertEqual(calls[0], ("http://target/v1", "model"))
            self.assertEqual(calls[1], ("https://gateway/v1", "pinned-judge"))

    def test_invalid_judge_results(self):
        for result in [True, 1.1, -1, "0.5", float("nan")]:
            with patch.object(runner, "chat", return_value=json.dumps({"score": result})):
                with self.assertRaises(ValueError):
                    runner.judge("url", "judge", {"question": "q", "reference": "a"}, "a", "score", "key")

    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_empty_suite(self):
        with self.assertRaises(ValueError):
            runner.evaluate(self.config("golden"), {"samples": []})

if __name__ == "__main__":
    unittest.main()
