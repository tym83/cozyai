#!/usr/bin/env python3
"""K6 stand API-key/OIDC/SPIFFE parity. Targets operator-supplied test endpoints only."""
import argparse
import json
import ssl
import time
import urllib.error
import urllib.request
from pathlib import Path


def call(url, context, token, tenant, expected, body=None, extra=None):
    headers = {"X-Tenant": tenant}
    if token:
        headers["Authorization"] = "Bearer " + token
    headers.update(extra or {})
    if body is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=json.dumps(body).encode() if body else None, headers=headers)
    try:
        with urllib.request.urlopen(req, context=context, timeout=30) as response:
            code, data = response.status, response.read()
    except urllib.error.HTTPError as exc:
        code, data = exc.code, exc.read()
    assert code in expected, f"unexpected HTTP status: {code}, expected {expected}"
    return json.loads(data) if data and code == 200 else {}


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--url", required=True, help="Direct-TLS gateway test endpoint")
    parser.add_argument("--serverless-url", help="Direct-TLS URL /v2/<test-endpoint>/health")
    parser.add_argument("--tenant", required=True)
    parser.add_argument("--api-key-file", type=Path, required=True)
    parser.add_argument("--oidc-token-file", type=Path, required=True)
    parser.add_argument("--cert-file", required=True)
    parser.add_argument("--key-file", required=True)
    parser.add_argument("--ca-file", required=True)
    parser.add_argument("--model", help="Optional disposable test model for usage parity")
    args = parser.parse_args()
    assert args.url.startswith("https://")
    if args.serverless_url:
        assert args.serverless_url.startswith("https://")
    ordinary = ssl.create_default_context(cafile=args.ca_file)
    workload = ssl.create_default_context(cafile=args.ca_file)
    workload.load_cert_chain(args.cert_file, args.key_file)
    api_key = args.api_key_file.read_text().strip()
    oidc = args.oidc_token_file.read_text().strip()
    variants = [("key", ordinary, api_key), ("oidc", ordinary, oidc), ("spiffe", workload, None)]
    start = time.monotonic()
    usage = []
    call(args.url.rstrip("/") + "/v1/models", ordinary, None, args.tenant, (401,), extra={"X-Forwarded-Client-Cert": "spiffe://forged/workload"})
    for kind, context, token in variants:
        call(args.url.rstrip("/") + "/v1/models", context, token, args.tenant, (200,))
        if kind != "key":
            call(args.url.rstrip("/") + "/v1/models", context, token, "tenant-identity-denied", (401, 403, 404))
        if args.serverless_url:
            call(args.serverless_url, context, token, args.tenant, (200,))
        if args.model:
            response = call(args.url.rstrip("/") + "/v1/chat/completions", context, token, args.tenant, (200,), body={"model": args.model, "messages": [{"role": "user", "content": "Reply with the single word bank."}], "temperature": 0, "max_tokens": 8})
            usage.append(response["usage"])
    if usage:
        for field in ["prompt_tokens", "completion_tokens"]:
            baseline = usage[0][field]
            assert all(abs(u[field] - baseline) <= max(baseline * .01, 0) for u in usage), "usage differs by more than 1%"
    elapsed = time.monotonic() - start
    assert elapsed <= 120
    print(json.dumps({"scenario": "K6-client-parity", "modes": 3, "seconds": round(elapsed, 3), "usageCompared": bool(usage), "result": "pass"}))
