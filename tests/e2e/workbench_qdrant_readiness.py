#!/usr/bin/env python3
"""Observe a single-peer readiness fault and recovery on a disposable fixture."""
import argparse
import json
import re
import signal
import subprocess
import sys
import time

from workbench_mlflow_recovery import deadline, private_file


def validate(config):
    if set(config) != {"context", "namespace", "release", "target"}:
        raise ValueError("invalid readiness configuration")
    if any(not isinstance(value, str) or not value or len(value) > 128 for value in config.values()):
        raise ValueError("bounded configuration strings required")
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", config["namespace"]):
        raise ValueError("invalid namespace")
    if not re.fullmatch(r"workbench-e2e-[a-z0-9-]{1,30}", config["release"]):
        raise ValueError("dedicated fixture release required")
    if config["target"] not in {config["release"] + "-qdrant-" + str(i) for i in range(3)}:
        raise ValueError("target must be one of three fixture peers")
    return config


def snapshot(config, get):
    names = {config["release"] + "-qdrant-" + str(i) for i in range(3)}
    pods = get("pods", "app.kubernetes.io/instance=" + config["release"] + ",app.kubernetes.io/component=qdrant")["items"]
    identities, ready = {}, set()
    for pod in pods:
        metadata = pod["metadata"]
        name, uid = metadata["name"], metadata["uid"]
        if name not in names or name in identities or not uid or metadata.get("deletionTimestamp"):
            raise AssertionError("unexpected or terminating peer")
        identities[name] = uid
        conditions = pod.get("status", {}).get("conditions", [])
        if any(item.get("type") == "Ready" and item.get("status") == "True" for item in conditions):
            ready.add(name)
    if set(identities) != names or len(set(identities.values())) != 3:
        raise AssertionError("three distinct fixture pods required")
    slices = get("endpointslices.discovery.k8s.io", "kubernetes.io/service-name=" + config["release"] + "-qdrant")["items"]
    serving = set()
    if not slices:
        raise AssertionError("service EndpointSlices missing")
    for item in slices:
        for endpoint in item.get("endpoints", []):
            target = endpoint.get("targetRef", {})
            name = target.get("name")
            if (target.get("kind") != "Pod" or target.get("namespace") != config["namespace"]
                    or name not in identities or target.get("uid") != identities[name]):
                raise AssertionError("foreign or stale service endpoint")
            # Kubernetes treats an unknown readiness condition as ready.
            if endpoint.get("conditions", {}).get("ready") is not False:
                serving.add(name)
    return identities, ready, serving


def exercise(config, observe, clock=time.monotonic, pause=time.sleep, emit=lambda _value: None):
    validate(config)
    started = clock()
    identities, ready, serving = observe()
    peers = set(identities)
    if len(peers) != 3 or ready != peers or serving != peers:
        raise AssertionError("three ready, serving peers required")
    emit({"scenario": "S3-Qdrant-readiness", "phase": "baseline_verified"})
    failed = None
    # The operator applies the approved fault after the baseline receipt. The
    # 300-second window includes intervention; exclusion is measured from the
    # first observed Pod NotReady, not from an unobserved fault injection.
    while clock() - started < 300:
        current, ready, serving = observe()
        if current != identities:
            raise AssertionError("peer identity changed")
        others = peers - {config["target"]}
        if not others <= ready or not others <= serving:
            raise AssertionError("unaffected peer unavailable")
        if config["target"] not in ready:
            if failed is None:
                failed = clock()
            if config["target"] not in serving:
                break
        if failed is not None and clock() - failed >= 30:
            raise TimeoutError("endpoint exclusion exceeded 30 seconds")
        pause(1)
    else:
        raise TimeoutError("no verified exclusion within intervention window")
    excluded = clock() - failed
    if excluded >= 30 or clock() - started >= 300:
        raise TimeoutError("endpoint exclusion exceeded 30 seconds")
    emit({"scenario": "S3-Qdrant-readiness", "phase": "exclusion_verified", "exclusion_seconds": round(excluded, 3)})
    recovery_started = clock()
    consecutive = 0
    while clock() - recovery_started < 300:
        current, ready, serving = observe()
        if current != identities or not others <= ready or not others <= serving:
            raise AssertionError("peer replacement or unaffected-peer outage")
        consecutive = consecutive + 1 if ready == peers and serving == peers else 0
        if consecutive == 2 and clock() - recovery_started < 300:
            return {"scenario": "S3-Qdrant-readiness", "passed": True, "peers": 3,
                    "consecutive_recovery_observations": 2, "writes": 0,
                    "exclusion_seconds": round(excluded, 3),
                    "recovery_seconds": round(clock() - recovery_started, 3)}
        pause(1)
    raise TimeoutError("readiness recovery exceeded 300 seconds")


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--config", required=True)
    options = flags.parse_args()
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(610)
    try:
        config = validate(json.loads(private_file(options.config, 65536)))

        def get(resource, selector):
            result = subprocess.run(["kubectl", "--context", config["context"], "--namespace", config["namespace"],
                                     "--request-timeout=5s", "get", resource, "-l", selector, "-o", "json"],
                                    check=True, capture_output=True, timeout=10)
            if len(result.stdout) > 1024 * 1024:
                raise ValueError("oversized fixture response")
            return json.loads(result.stdout)

        result = exercise(config, lambda: snapshot(config, get), emit=lambda value: print(json.dumps(value), flush=True))
        print(json.dumps(result))
    except Exception:
        print(json.dumps({"scenario": "S3-Qdrant-readiness", "passed": False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
