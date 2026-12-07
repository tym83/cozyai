#!/usr/bin/env python3
"""Compare two real notebook receipts with a private persisted meter export."""
import argparse
import hashlib
import json
import math
import re
import sys

from workbench_mlflow_recovery import private_file


def exercise(receipts, exported):
    if not isinstance(receipts, list) or len(receipts) != 2:
        raise ValueError("two notebook receipts required")
    expected, subjects, scopes = {}, set(), set()
    for receipt in receipts:
        if (receipt.get("scenario") != "E6-notebook-renewal" or receipt.get("passed") is not True
                or receipt.get("threshold_seconds") != 900
                or type(receipt.get("renewal_seconds")) not in (int, float)
                or not math.isfinite(receipt["renewal_seconds"])
                or not 0 <= receipt["renewal_seconds"] < 900):
            raise ValueError("successful bounded notebook receipt required")
        subject, tenant, model = (receipt[key] for key in ("subject_sha256", "tenant", "model"))
        if (not isinstance(subject, str) or not re.fullmatch(r"[a-f0-9]{64}", subject)
                or not isinstance(tenant, str) or not tenant.startswith("tenant-workbench-e2e-")
                or not isinstance(model, str) or not model.startswith("workbench-e2e-")
                or len(tenant) > 253 or len(model) > 253):
            raise ValueError("dedicated notebook identity required")
        subjects.add(subject)
        scopes.add((tenant, model))
        ids, totals = receipt["request_ids"], receipt["total_tokens"]
        if not isinstance(ids, list) or not isinstance(totals, list) or len(ids) != 100 or len(totals) != 100:
            raise ValueError("100 requests per notebook required")
        for identity, total in zip(ids, totals):
            if (not isinstance(identity, str) or not re.fullmatch(r"[A-Za-z0-9_-]{1,200}", identity)
                    or identity in expected or type(total) is not int or not 0 < total <= 2**63 - 1):
                raise ValueError("unique bounded request evidence required")
            expected[identity] = (subject, tenant, model, total)
    if len(subjects) != 2 or len(scopes) != 1:
        raise ValueError("two distinct users in one tenant/model required")
    events = exported["events"]
    if not isinstance(events, list) or len(events) > 10000:
        raise ValueError("bounded meter export required")
    seen = set()
    for event in events:
        data = event.get("data", {})
        identity = data.get("requestId")
        # Compare every occurrence, including an envelope ID that conflicts with
        # its payload. Never hide conflicting duplicates by converting to a map.
        if identity not in expected and event.get("id") not in expected:
            continue
        if (identity not in expected or identity in seen or event.get("id") != identity
                or event.get("specversion") != "1.0" or event.get("source") != "cozyai/meter"
                or event.get("type") != "ai.aenix.io.usage.tokens"):
            raise AssertionError("invalid or duplicate meter event")
        subject, tenant, model, total = expected[identity]
        user = data.get("user")
        counts = (data.get("inputTokens"), data.get("outputTokens"))
        if (not isinstance(user, str) or not user or len(user) > 8192
                or hashlib.sha256(user.encode()).hexdigest() != subject
                or event.get("subject") != tenant or data.get("tenant") != tenant
                or data.get("model") != model or data.get("route") != "chat.completions"
                or data.get("statusCode") != 200 or data.get("estimated") is not False
                or data.get("uncertain", False) is not False or data.get("batch") is not False
                or any(type(count) is not int or not 0 <= count <= 2**63 - 1 for count in counts)
                or sum(counts) != total):
            raise AssertionError("persisted user attribution or token usage mismatch")
        seen.add(identity)
    if seen != set(expected):
        raise AssertionError("persisted requests missing from meter export")
    return {"scenario": "E6-notebook-meter", "passed": True, "users": 2,
            "requests": len(seen), "misattributed_requests": 0, "missing_requests": 0,
            "total_tokens": sum(value[3] for value in expected.values()),
            "evidence": "operator_supplied_meter_export", "gpu_and_idle_culling": "not_tested"}


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--receipt", action="append", required=True)
    flags.add_argument("--export", dest="export_file", required=True)
    options = flags.parse_args()
    try:
        if len(options.receipt) != 2:
            raise ValueError("two receipt files required")
        receipts = [private_file(path, 256 * 1024) for path in options.receipt]
        exported = private_file(options.export_file, 8 * 1024 * 1024)
        result = exercise([json.loads(raw) for raw in receipts], json.loads(exported))
        result["receipt_sha256"] = [hashlib.sha256(raw).hexdigest() for raw in receipts]
        result["export_sha256"] = hashlib.sha256(exported).hexdigest()
        print(json.dumps(result))
    except Exception:
        print(json.dumps({"scenario": "E6-notebook-meter", "passed": False}), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
