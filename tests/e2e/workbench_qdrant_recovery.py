#!/usr/bin/env python3
"""Read-only restored Qdrant fixture evidence; never prints payloads or API keys."""
import argparse
import json
import math
import re
import signal
import ssl
import sys
import time
import urllib.request
import uuid

from workbench import NoRedirect
from workbench_mlflow_recovery import deadline, origin, private_file

FIXTURE_TEXT = "cozyai workbench Qdrant recovery fixture"
INDEXES = {"tenant": "keyword", "knowledge_base": "keyword", "document": "keyword",
           "groups": "keyword", "acl_checked_at": "integer"}


def validate(config):
    required = {"fixture", "tenant", "knowledge_base", "collection", "dimensions", "points"}
    required |= {side + suffix for side in ("source", "restored")
                 for suffix in ("_url", "_key_file", "_cert_file", "_client_key_file")}
    if not required <= set(config) or set(config) - required - {"ca_file"}:
        raise ValueError("invalid Qdrant recovery configuration")
    strings = required - {"points", "dimensions"}
    if any(not isinstance(config[key], str) or not 0 < len(config[key]) <= 2048 for key in strings):
        raise ValueError("bounded configuration strings required")
    if (not config["fixture"].startswith("workbench-e2e-")
            or not config["knowledge_base"].startswith("workbench-e2e-")
            or not re.fullmatch(r"[a-zA-Z0-9_-]{1,128}", config["collection"])
            or not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", config["tenant"])):
        raise ValueError("dedicated fixture required")
    if (type(config["points"]) is not int or not 1 <= config["points"] <= 100
            or type(config["dimensions"]) is not int or not 1 <= config["dimensions"] <= 65536):
        raise ValueError("bounded nonempty fixture required")
    if origin(config["source_url"]) == origin(config["restored_url"]):
        raise ValueError("distinct fixture origins required")
    return config


def request(config, side, suffix, body=None):
    base = config[side + "_url"].rstrip("/")
    origin(base)
    key = private_file(config[side + "_key_file"], 8192).decode().strip()
    if not key or any(ord(char) < 33 or ord(char) > 126 for char in key):
        raise ValueError("invalid API key")
    private_file(config[side + "_client_key_file"], 32768)
    context = ssl.create_default_context(cafile=config.get("ca_file"))
    context.load_cert_chain(config[side + "_cert_file"], config[side + "_client_key_file"])
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                        urllib.request.HTTPSHandler(context=context))
    # Only these three read-only operations are permitted, including POST reads.
    if suffix not in ("", "/points/count?consistency=all", "/points/scroll?consistency=all"):
        raise ValueError("unsupported recovery operation")
    url = base + "/collections/" + config["collection"] + suffix
    data = None if body is None else json.dumps(body, allow_nan=False).encode()
    req = urllib.request.Request(url, data=data, method="GET" if body is None else "POST",
                                 headers={"api-key": key, "Content-Type": "application/json"})
    with opener.open(req, timeout=15) as response:
        if response.status != 200:
            raise ValueError("fixture read failed")
        raw = response.read(8 * 1024 * 1024 + 1)
        if len(raw) > 8 * 1024 * 1024:
            raise ValueError("oversized recovery response")
    result = json.loads(raw)
    if result.get("status") != "ok":
        raise ValueError("source operation failed")
    return result["result"]


def point(config, value):
    identity = value["id"]
    if not isinstance(identity, str) or str(uuid.UUID(identity)) != identity:
        raise AssertionError("canonical fixture point UUID required")
    vector, payload = value["vector"], value["payload"]
    if (not isinstance(vector, list) or len(vector) != config["dimensions"]
            or any(type(number) not in (int, float) or not math.isfinite(number) for number in vector)):
        raise AssertionError("invalid fixture vector")
    if (set(payload) != set(INDEXES) | {"text"}
            or payload["tenant"] != config["tenant"]
            or payload["knowledge_base"] != config["knowledge_base"]
            or payload["text"] != FIXTURE_TEXT
            or not re.fullmatch(r"[a-f0-9]{64}", payload["document"])
            or type(payload["acl_checked_at"]) is not int or payload["acl_checked_at"] <= 0
            or not isinstance(payload["groups"], list) or not payload["groups"]
            or len(payload["groups"]) > 128
            or any(not isinstance(group, str) or not group.startswith("/") for group in payload["groups"])
            or len(set(payload["groups"])) != len(payload["groups"])):
        raise AssertionError("invalid or non-public fixture payload")
    # Vector position is semantic. Never sort vector coordinates to compare them.
    return identity, {"vector": vector, "payload": payload}


def snapshot(config, side, fetch):
    info = fetch(config, side, "")
    params = info["config"]["params"]
    if (info["status"] != "green" or params["vectors"].get("size") != config["dimensions"]
            or params["vectors"].get("distance") != "Cosine"
            or params["replication_factor"] != 3 or params["write_consistency_factor"] != 2
            or params.get("on_disk_payload") is not True):
        raise AssertionError("incompatible or unhealthy restored collection")
    schema = info["payload_schema"]
    if any(schema.get(name, {}).get("data_type") != kind for name, kind in INDEXES.items()):
        raise AssertionError("ACL prefilter index missing")
    count = fetch(config, side, "/points/count?consistency=all", {"exact": True})["count"]
    if type(count) is not int or count != config["points"]:
        raise AssertionError("fixture point count differs")
    page = fetch(config, side, "/points/scroll?consistency=all",
                 {"limit": 100, "with_payload": True, "with_vector": True})
    if page.get("next_page_offset") is not None or len(page["points"]) != count:
        raise AssertionError("incomplete fixture page")
    points = {}
    for value in page["points"]:
        identity, content = point(config, value)
        if identity in points:
            raise AssertionError("duplicate point")
        points[identity] = content
    return {"params": params, "indexes": {name: schema[name]["data_type"] for name in INDEXES}, "points": points}


def exercise(config, fetch=request, clock=time.monotonic):
    validate(config)
    started = clock()
    before = snapshot(config, "source", fetch)
    restored = snapshot(config, "restored", fetch)
    after = snapshot(config, "source", fetch)
    elapsed = clock() - started
    if before != restored or before != after or elapsed >= 60:
        raise AssertionError("changed source, restore mismatch or deadline exceeded")
    return {"scenario": "E5-S3-Qdrant-recovery", "passed": True, "points": config["points"],
            "dimensions": config["dimensions"], "acl_indexes": len(INDEXES), "writes": 0,
            "elapsed_seconds": round(elapsed, 3), "deadline_seconds": 60,
            "backup_provenance_rpo_rto_and_revocation": "required_separately"}


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--config")
    flags.add_argument("--print-fixture", action="store_true")
    options = flags.parse_args()
    if options.print_fixture:
        print(FIXTURE_TEXT)
        return 0
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(60)
    try:
        result = exercise(json.loads(private_file(options.config, 65536)))
        print(json.dumps(result))
    except Exception:
        print(json.dumps({"scenario": "E5-S3-Qdrant-recovery", "passed": False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
