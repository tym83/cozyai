#!/usr/bin/env python3
"""Read-only MLflow recovery evidence against two real, isolated fixture origins."""
import argparse
import hashlib
import json
import os
import re
import signal
import ssl
import stat
import sys
import time
import urllib.parse
import urllib.request

from workbench import NoRedirect

FIXTURE = b"cozyai workbench recovery fixture\n"


def private_file(path, limit):
    descriptor = os.open(path, os.O_RDONLY | os.O_NONBLOCK)
    try:
        info = os.fstat(descriptor)
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or not 0 < info.st_size <= limit:
            raise ValueError("private bounded regular file required")
    except Exception:
        os.close(descriptor)
        raise
    with os.fdopen(descriptor, "rb") as handle:
        data = handle.read(limit + 1)
        if not 0 < len(data) <= limit:
            raise ValueError("invalid file size")
        return data


def origin(value):
    url = urllib.parse.urlsplit(value)
    if (url.scheme != "https" or not url.hostname or url.username is not None
            or url.password is not None or url.path not in ("", "/") or url.query or url.fragment):
        raise ValueError("HTTPS fixture origin required")
    return url.scheme, url.hostname.lower(), url.port or 443


def validate(config):
    required = {"fixture", "source_url", "restored_url", "source_token_file", "restored_token_file",
                "model", "version", "run_id", "artifact_path"}
    if set(config) - required - {"ca_file"} or not required <= set(config):
        raise ValueError("invalid recovery configuration")
    if any(not isinstance(config[key], str) or not config[key] or len(config[key]) > 2048 for key in required):
        raise ValueError("bounded strings required")
    if (not config["fixture"].startswith("workbench-e2e-") or not config["model"].startswith("workbench-e2e-")
            or not re.fullmatch(r"[1-9][0-9]{0,9}", config["version"])
            or not re.fullmatch(r"[a-f0-9]{32}", config["run_id"])):
        raise ValueError("dedicated immutable fixture required")
    if origin(config["source_url"]) == origin(config["restored_url"]):
        raise ValueError("distinct source and restored origins required")
    # The artifact proxy path is opaque data, never an absolute URL or traversal.
    path = config["artifact_path"]
    if not re.fullmatch(r"[0-9]+/" + config["run_id"] + r"/artifacts/workbench-e2e\.txt", path):
        raise ValueError("public fixture artifact path required")
    return config


def request(config, side, path, query=None, binary=False):
    base = config[side + "_url"].rstrip("/")
    origin(base)
    token = private_file(config[side + "_token_file"], 8192).decode().strip()
    if not token or any(ord(c) < 33 or ord(c) > 126 for c in token):
        raise ValueError("invalid token")
    url = base + path
    if query:
        url += "?" + urllib.parse.urlencode(query)
    context = ssl.create_default_context(cafile=config.get("ca_file"))
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                        urllib.request.HTTPSHandler(context=context))
    req = urllib.request.Request(url, method="GET", headers={"Authorization": "Bearer " + token})
    limit = len(FIXTURE) if binary else 1024 * 1024
    with opener.open(req, timeout=15) as response:
        if response.status != 200:
            raise ValueError("fixture read failed")
        body = response.read(limit + 1)
        if len(body) > limit:
            raise ValueError("oversized fixture response")
    return body if binary else json.loads(body)


def canonical(value):
    if isinstance(value, dict):
        return {key: canonical(child) for key, child in value.items()}
    if isinstance(value, list):
        return sorted((canonical(child) for child in value), key=lambda child: json.dumps(child, sort_keys=True))
    return value


def snapshot(config, side, fetch):
    run = fetch(config, side, "/api/2.0/mlflow/runs/get", {"run_id": config["run_id"]})["run"]
    info, data = run["info"], run["data"]
    if info["run_id"] != config["run_id"] or info["status"] != "FINISHED" or info.get("lifecycle_stage") != "active":
        raise AssertionError("completed active fixture run required")
    if any(not isinstance(data.get(key), list) or not data[key] for key in ("metrics", "params", "tags")):
        raise AssertionError("fixture tracking data missing")
    expected_uri = "mlflow-artifacts:/" + config["artifact_path"].rsplit("/", 1)[0]
    if info["artifact_uri"].rstrip("/") != expected_uri:
        raise AssertionError("artifact source mismatch")
    version = fetch(config, side, "/api/2.0/mlflow/model-versions/get",
                    {"name": config["model"], "version": config["version"]})["model_version"]
    if (version["name"] != config["model"] or str(version["version"]) != config["version"]
            or version["run_id"] != config["run_id"] or version.get("status") != "READY"
            or not version.get("tags") or not version.get("source")):
        raise AssertionError("fixture registry provenance missing")
    artifact = fetch(config, side, "/api/2.0/mlflow-artifacts/artifacts/" + config["artifact_path"], binary=True)
    if artifact != FIXTURE:
        raise AssertionError("fixture artifact differs")
    return canonical({"info": info, "data": data, "version": version}), hashlib.sha256(artifact).hexdigest()


def exercise(config, fetch=request, clock=time.monotonic):
    validate(config)
    started = clock()
    source = snapshot(config, "source", fetch)
    restored = snapshot(config, "restored", fetch)
    source_after = snapshot(config, "source", fetch)
    elapsed = clock() - started
    if source != restored or source_after != source or elapsed >= 60:
        raise AssertionError("recovery evidence mismatch or deadline exceeded")
    return {"scenario": "J4-S3-MLflow-recovery", "passed": True, "tracking_runs": 1,
            "registry_versions": 1, "artifacts": 1, "writes": 0,
            "elapsed_seconds": round(elapsed, 3), "deadline_seconds": 60,
            "backup_provenance_and_rpo_rto": "required_separately"}


def deadline(_signal, _frame):
    raise TimeoutError("recovery evidence deadline exceeded")


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--config")
    flags.add_argument("--print-fixture", action="store_true")
    options = flags.parse_args()
    if options.print_fixture:
        sys.stdout.buffer.write(FIXTURE)
        return 0
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(60)
    try:
        config = json.loads(private_file(options.config, 65536))
        result = exercise(config)
        print(json.dumps(result))
    except Exception:
        print(json.dumps({"scenario": "J4-S3-MLflow-recovery", "passed": False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
