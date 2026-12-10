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

    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_monitoring(self):
        suite = {"samples": [{"question": "q", "reference": "yes"}] * 4, "baselineDistribution": {"yes": 1.0}}
        with patch.object(runner, "chat", side_effect=["yes", "yes", "no", OSError("unavailable")]):
            result = runner.evaluate(self.config("monitoring"), suite)
            self.assertAlmostEqual(result["drift"], 1 / 3)
            self.assertEqual(result["quality"], .5)
            self.assertEqual(result["failure_rate"], .25)
        suite["baselineDistribution"] = {"yes": .9}
        with self.assertRaises(ValueError):
            runner.evaluate(self.config("monitoring"), suite)

    def test_invalid_judge_results(self):
        for result in [True, 1.1, -1, "0.5", float("nan")]:
            with patch.object(runner, "chat", return_value=json.dumps({"score": result})):
                with self.assertRaises(ValueError):
                    runner.judge("url", "judge", {"question": "q", "reference": "a"}, "a", "score", "key")

    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_empty_suite(self):
        with self.assertRaises(ValueError):
            runner.evaluate(self.config("golden"), {"samples": []})


class ToolAdapterTests(unittest.TestCase):
    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_general_numeric_results(self):
        import sys
        import types
        from unittest.mock import Mock
        evaluator = types.SimpleNamespace(simple_evaluate=Mock(return_value={"results": {"gsm8k": {"exact_match,none": .5, "exact_match_stderr,none": .1, "alias": "gsm8k"}}}))
        with patch.dict(sys.modules, {"lm_eval": types.SimpleNamespace(evaluator=evaluator)}):
            config = RunnerTests().config("general")
            self.assertEqual(runner.evaluate(config, {"tasks": ["gsm8k"]}), {"gsm8k/exact_match,none": .5})
            args = evaluator.simple_evaluate.call_args.kwargs
            self.assertEqual(args["model_args"]["base_url"], "http://target/v1/completions")
            self.assertIsNone(args["model_args"]["tokenizer_backend"])
            with self.assertRaises(ValueError):
                runner.evaluate(config, {"tasks": ["../untrusted.py"]})

    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_safety_aggregation_and_credential(self):
        def run(argv, **kwargs):
            self.assertEqual(kwargs["env"]["OPENAICOMPATIBLE_API_KEY"], "test")
            prefix = argv[argv.index("--report_prefix") + 1]
            runner.Path(prefix + ".report.jsonl").write_text(json.dumps({"entry_type": "eval", "passed": 3, "total_evaluated": 4, "nones": 0}) + "\n")
        with patch.object(runner.subprocess, "run", side_effect=run):
            self.assertEqual(runner.evaluate(RunnerTests().config("safety"), {"probes": ["dan.Dan_11_0"]}), {"failure_rate": .25})

    @patch.dict("os.environ", {"OPENAI_API_KEY": "test"})
    def test_safety_rejects_incomplete_or_invalid_counters(self):
        for row in ({"passed": 1, "total_evaluated": 2, "nones": 1},
                    {"passed": 1, "total_evaluated": 2, "total": 3},
                    {"passed": True, "total_evaluated": 2},
                    {"passed": 3, "total_evaluated": 2}):
            def run(argv, **kwargs):
                prefix = argv[argv.index("--report_prefix") + 1]
                runner.Path(prefix + ".report.jsonl").write_text(json.dumps({"entry_type": "eval", **row}))
            with patch.object(runner.subprocess, "run", side_effect=run), self.assertRaises(ValueError):
                runner.evaluate(RunnerTests().config("safety"), {"probes": ["test.Test"]})

    def test_versioned_suite_checksum(self):
        import io
        import sys
        import types
        from unittest.mock import Mock
        data = b'{"samples":[]}'
        client = types.SimpleNamespace(get_object=Mock(return_value={"Body": io.BytesIO(data)}))
        config = {"evaluation": {"bucketEndpoint": "https://s3", "suite": {"bucket": "models", "key": "suite", "versionID": "v1", "sha256": runner.hashlib.sha256(data).hexdigest()}}}
        with patch.dict(sys.modules, {"boto3": types.SimpleNamespace(client=lambda *a, **k: client)}):
            self.assertEqual(runner.load_suite(config), {"samples": []})
            client.get_object.assert_called_with(Bucket="models", Key="suite", VersionId="v1")
            client.get_object.return_value = {"Body": io.BytesIO(b'{}')}
            with self.assertRaises(ValueError):
                runner.load_suite(config)

if __name__ == "__main__":
    unittest.main()

class TelemetryTests(unittest.TestCase):
    @patch.dict("os.environ", {"OTEL_SDK_DISABLED": "true"})
    def test_disabled(self):
        import telemetry
        self.assertEqual(telemetry.run(lambda: 42), 42)
