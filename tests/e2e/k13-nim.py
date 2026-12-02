#!/usr/bin/env python3
"""Check a provisioned, approved NIM endpoint through the public gateway."""
import argparse
import json
import os
import time
import urllib.request

p = argparse.ArgumentParser()
p.add_argument("--gateway", required=True)
p.add_argument("--model", required=True)
p.add_argument("--output", required=True)
a = p.parse_args()
assert a.gateway.startswith("https://"), "gateway must use HTTPS"
# Read credential from environment; never persist it in evidence or command args.
headers = {"Authorization": "Bearer " + os.environ["COZYAI_API_KEY"], "Content-Type": "application/json"}
latencies = []
for _ in range(10):
    start = time.monotonic()
    request = urllib.request.Request(a.gateway.rstrip("/") + "/v1/chat/completions", headers=headers,
        data=json.dumps({"model": a.model, "messages": [{"role": "user", "content": "Reply OK."}], "max_tokens": 8}).encode())
    with urllib.request.urlopen(request, timeout=60) as response:
        body = json.load(response)
    assert body.get("choices") and body.get("usage", {}).get("total_tokens", 0) > 0
    latencies.append(time.monotonic() - start)
result = {"scenario": "K13", "requests": 10, "successRate": 1.0, "maxLatencySeconds": max(latencies),
          "approvalRevocation": "separate-controller-test", "billingReconciliation": "separate-meter-test"}
assert result["maxLatencySeconds"] <= 60
with open(a.output, "w") as f:
    json.dump(result, f, indent=2)
