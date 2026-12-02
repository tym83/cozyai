#!/usr/bin/env python3
"""K6 break-glass handoff probe for an explicitly configured test PAM target.
Never prints or persists the minted credential. The probe URL must be a read-only
Kubernetes resource allowed by the test ServiceAccount's Role.
"""
import argparse
import base64
import datetime
import json
import ssl
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path


def call(url, context, token=None, body=None):
    request = urllib.request.Request(url,
        data=json.dumps(body).encode() if body is not None else None,
        headers={"Content-Type": "application/json"})
    if token:
        request.add_header("Authorization", "Bearer " + token)
    try:
        with urllib.request.urlopen(request, context=context, timeout=15) as response:
            return response.status, json.load(response)
    except urllib.error.HTTPError as exc:
        # Error bodies may contain private diagnostics. Do not emit them.
        return exc.code, {}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for option in ["url", "target", "ticket", "operator-token-file", "cert-file",
                   "key-file", "ca-file", "probe-url", "kube-ca-file",
                   "namespace", "service-account", "audience"]:
        parser.add_argument("--" + option, required=True)
    args = parser.parse_args()
    assert all(urllib.parse.urlsplit(u).scheme == "https" for u in [args.url, args.probe_url])
    ordinary = ssl.create_default_context(cafile=args.ca_file)
    proxy = ssl.create_default_context(cafile=args.ca_file)
    proxy.load_cert_chain(args.cert_file, args.key_file)
    kube = ssl.create_default_context(cafile=args.kube_ca_file)
    operator = Path(args.operator_token_file).read_text().strip()
    body = {"target": args.target, "ticket": args.ticket, "reason": "K6 dedicated test target verification"}
    start = time.monotonic()
    assert call(args.url, ordinary, operator, body)[0] in (401, 403)
    assert call(args.url, proxy, None, body)[0] == 401
    assert call(args.url, proxy, operator, dict(body, target="identity-nonexistent-target"))[0] == 403
    assert call(args.url, proxy, operator, dict(body, ticket=""))[0] == 400
    code, response = call(args.url, proxy, operator, body)
    assert code == 200, "recording/approval handoff failed"
    assert response.get("sessionID"), "recording session missing"
    credential = response["token"]
    # Claims are checked for bounds; the live API below verifies signature and trust.
    claims = json.loads(base64.urlsafe_b64decode(credential.split(".")[1] + "=="))
    assert claims["sub"] == f"system:serviceaccount:{args.namespace}:{args.service_account}"
    audience = claims["aud"]
    assert args.audience in (audience if isinstance(audience, list) else [audience])
    now = time.time()
    assert 0 < claims["exp"] - now <= 605
    assert claims["exp"] - claims["iat"] <= 605
    expiry = datetime.datetime.fromisoformat(response["expiresAt"].replace("Z", "+00:00")).timestamp()
    assert abs(expiry - claims["exp"]) <= 1
    assert call(args.probe_url, kube, credential)[0] == 200, "minted token rejected by target API"
    assert time.monotonic() - start <= 60
    print(json.dumps({"scenario": "K6-PAM", "result": "pass",
        "negativeChecks": 4, "maxTTLSeconds": 605, "sessionID": response["sessionID"],
        "ticket": args.ticket, "seconds": round(time.monotonic() - start, 3)}))


if __name__ == "__main__":
    main()
