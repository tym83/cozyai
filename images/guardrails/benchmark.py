"""CPU worker budget gate; the stand driver measures the full service path."""
import asyncio
import json
import math
import os
import time
from pathlib import Path
from worker import Classifier, DialogueRails, inspect


async def run():
    rails = DialogueRails(Classifier(os.environ["CLASSIFIER_DIR"]))
    samples = []
    policy = {"injection": "block", "pii": {"EMAIL_ADDRESS": "mask"}}
    for index in range(105):
        start = time.monotonic()
        result = await inspect({"text": "Summarize the benefits of renewable energy in three sentences."}, policy, "pre", rails)
        assert result["action"] == "allow"
        if index >= 5:
            samples.append((time.monotonic() - start) * 1000)
    p95 = sorted(samples)[math.ceil(len(samples) * .95) - 1]
    report = {"scope": "CPU worker only; no network, audit or OpenBao", "requests": len(samples),
              "p95Milliseconds": p95, "thresholdMilliseconds": 1000, "passed": p95 <= 1000}
    Path("guardrails-cpu-latency.json").write_text(json.dumps(report, indent=2) + "\n")
    assert report["passed"], report


if __name__ == "__main__":
    asyncio.run(run())
