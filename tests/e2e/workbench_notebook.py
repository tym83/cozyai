#!/usr/bin/env python3
"""Run inside a disposable workbench-e2e notebook; never emits bearer tokens."""
import argparse
import base64
import hashlib
import json
import os
import signal
import sys
import time


def identity(token):
    parts = token.split(".")
    if len(parts) != 3 or len(token) > 8192:
        raise ValueError("JWT fixture required")
    claims = json.loads(base64.urlsafe_b64decode(parts[1] + "=" * (-len(parts[1]) % 4)))
    if not isinstance(claims.get("sub"), str) or not claims["sub"] or type(claims.get("exp")) is not int:
        raise ValueError("Invalid fixture claims")
    # Claims schedule the test only. Gateway verifies the real token signature.
    return claims["sub"], claims["exp"]


def completion(client, model):
    response = client.chat.completions.create(
        model=model, messages=[{"role": "user", "content": "Reply with OK. Public acceptance fixture."}],
        max_tokens=8, timeout=30)
    request_id = getattr(response, "_request_id", None)
    usage = getattr(response, "usage", None)
    if not request_id or usage is None or type(usage.total_tokens) is not int or usage.total_tokens < 1:
        raise AssertionError("Request ID and positive usage are required")
    return request_id, usage.total_tokens


def exercise(client, credentials, subject, model, wall=time.time, monotonic=time.monotonic, sleep=time.sleep, calls=2):
    if type(calls) is not int or not 2 <= calls <= 100:
        raise ValueError("2..100 fixture calls required")
    token, tenant = credentials()
    if not tenant.startswith("tenant-workbench-e2e-") or not model.startswith("workbench-e2e-"):
        raise ValueError("Dedicated fixture tenant and model required")
    before_subject, expires = identity(token)
    if before_subject != subject:
        raise AssertionError("Notebook and gateway subject mismatch")
    lifetime = expires - wall()
    if not 30 <= lifetime <= 840:
        raise ValueError("Fixture access token must expire in 30..840 seconds")
    started = monotonic()
    first, first_usage = completion(client, model)
    # Monotonic waiting cannot be extended indefinitely by wall-clock changes.
    target = started + lifetime + 2
    while monotonic() < target:
        if monotonic() - started >= 900:
            raise AssertionError("Renewal deadline exceeded")
        sleep(min(1, target - monotonic()))
    replacement, next_tenant = credentials()
    after_subject, next_expiry = identity(replacement)
    if replacement == token or next_tenant != tenant or after_subject != subject or next_expiry <= expires:
        raise AssertionError("Expired token was not renewed for the same user")
    request_ids, usages = [first], [first_usage]
    for _ in range(calls - 1):
        if monotonic() - started >= 900:
            raise AssertionError("Renewal deadline exceeded")
        request_id, usage = completion(client, model)
        if request_id in request_ids:
            raise AssertionError("Distinct gateway requests required")
        request_ids.append(request_id)
        usages.append(usage)
    elapsed = monotonic() - started
    if elapsed >= 900:
        raise AssertionError("Distinct bounded gateway requests required")
    return {"scenario": "E6-notebook-renewal", "passed": True,
            "renewal_seconds": round(elapsed, 3), "threshold_seconds": 900,
            "subject_sha256": hashlib.sha256(subject.encode()).hexdigest(),
            "tenant": tenant, "model": model,
            "request_ids": request_ids, "total_tokens": usages,
            "meter_export_comparison": "required_separately"}


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--model", required=True)
    flags.add_argument("--calls", type=int, default=100)
    options = flags.parse_args()
    def deadline(_signal, _frame):
        raise TimeoutError("notebook fixture deadline exceeded")
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(900)
    try:
        from cozyai_notebook import credentials, openai_client
        with openai_client() as client:
            result = exercise(client, credentials, os.environ["JUPYTERHUB_USER"], options.model, calls=options.calls)
        print(json.dumps(result))
    except Exception:
        print(json.dumps({"scenario": "E6-notebook-renewal", "passed": False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
