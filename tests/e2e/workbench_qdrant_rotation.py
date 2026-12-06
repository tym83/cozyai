#!/usr/bin/env python3
"""Observe a GitOps Qdrant API-key rotation on three real peers; never mutate them."""
import argparse
import http.client
import json
import signal
import ssl
import sys
import time
import urllib.error
import urllib.request

from workbench import NoRedirect
from workbench_mlflow_recovery import deadline, origin, private_file
import workbench_qdrant_recovery as recovery

OPERATIONS = (("/cluster", None), ("", None),
              ("/points/count?consistency=all", {"exact": True}),
              ("/points/scroll?consistency=all", {"limit": 100, "with_payload": True, "with_vector": True}))


class Unavailable(ValueError):
    """A bounded restart observation, never evidence of revoked credentials."""


def validate(config):
    fields = {"fixture", "tenant", "knowledge_base", "collection", "dimensions", "points",
              "peers", "old_key_file", "new_key_file", "cert_file", "client_key_file"}
    if set(config) - fields - {"ca_file"} or not fields <= set(config):
        raise ValueError("invalid rotation configuration")
    peers = config["peers"]
    if (not isinstance(peers, list) or len(peers) != 3
            or any(not isinstance(peer, str) or len(peer) > 2048 for peer in peers)
            or len({origin(peer) for peer in peers}) != 3):
        raise ValueError("three distinct peer origins required")
    projected = {key: config[key] for key in ("fixture", "tenant", "knowledge_base", "collection", "dimensions", "points")}
    for side, peer, key in (("source", peers[0], "old"), ("restored", peers[1], "new")):
        projected.update({side + "_url": peer, side + "_key_file": config[key + "_key_file"],
                          side + "_cert_file": config["cert_file"],
                          side + "_client_key_file": config["client_key_file"]})
    recovery.validate(projected)
    return config


class Probe:
    def __init__(self, config):
        self.config = validate(config)
        # Freeze key bytes and TLS trust for the whole observation. Projected file
        # replacement cannot turn the retired-key probe into a different identity.
        self.keys = {kind: private_file(config[kind + "_key_file"], 8192).decode().strip()
                     for kind in ("old", "new")}
        if (self.keys["old"] == self.keys["new"]
                or any(not key or any(ord(c) < 33 or ord(c) > 126 for c in key) for key in self.keys.values())):
            raise ValueError("distinct valid API keys required")
        private_file(config["client_key_file"], 32768)
        context = ssl.create_default_context(cafile=config.get("ca_file"))
        context.load_cert_chain(config["cert_file"], config["client_key_file"])
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                                 urllib.request.HTTPSHandler(context=context))

    def open_request(self, kind, request):
        return self.opener.open(request, timeout=15)

    def read(self, peer, kind, suffix, body):
        if peer not in self.config["peers"] or (suffix, body) not in OPERATIONS:
            raise ValueError("unapproved read operation")
        path = suffix if suffix == "/cluster" else "/collections/" + self.config["collection"] + suffix
        data = None if body is None else json.dumps(body).encode()
        request = urllib.request.Request(peer.rstrip("/") + path, data=data,
                                         method="GET" if body is None else "POST",
                                         headers={"api-key": self.keys[kind], "Content-Type": "application/json"})
        try:
            with self.open_request(kind, request) as response:
                if response.status != 200:
                    raise ValueError("invalid peer response")
                raw = response.read(8 * 1024 * 1024 + 1)
                if len(raw) > 8 * 1024 * 1024:
                    raise ValueError("oversized peer response")
        except urllib.error.HTTPError as error:
            code = error.code
            error.close()
            if code in (401, 403):
                return None
            if code == 503:
                raise Unavailable("peer restarting") from None
            raise ValueError("peer request failed") from None
        except urllib.error.URLError as error:
            if isinstance(error.reason, (ConnectionRefusedError, ConnectionResetError, TimeoutError)):
                raise Unavailable("peer transport unavailable") from None
            raise
        except (ConnectionRefusedError, ConnectionResetError, TimeoutError, http.client.RemoteDisconnected):
            raise Unavailable("peer transport unavailable") from None
        value = json.loads(raw)
        if value.get("status") != "ok":
            raise ValueError("peer operation failed")
        return value["result"]

    def __call__(self, peer, kind):
        try:
            values = {suffix: self.read(peer, kind, suffix, body) for suffix, body in OPERATIONS}
        except Unavailable:
            return {"state": "unavailable"}
        denied = sum(value is None for value in values.values())
        if denied == len(OPERATIONS):
            return {"state": "denied"}
        if denied:
            return {"state": "partial"}
        cluster = values["/cluster"]
        peer_id = cluster.get("peer_id")
        if (cluster.get("status") != "enabled" or type(peer_id) is not int or not 0 < peer_id < 2**64
                or not isinstance(cluster.get("peers"), dict) or str(peer_id) not in cluster["peers"]
                or len(cluster["peers"]) != 3):
            raise AssertionError("three-peer distributed fixture required")
        snapshot = recovery.snapshot(self.config, kind, lambda _config, _side, suffix, _body=None: values[suffix])
        return {"state": "allowed", "peer_id": peer_id, "members": set(cluster["peers"]), "snapshot": snapshot}


def exercise(config, probe, clock=time.monotonic, pause=time.sleep, ready=lambda _receipt: None):
    validate(config)
    started = clock()
    baseline = [probe(peer, "old") for peer in config["peers"]]
    if any(value["state"] != "allowed" for value in baseline):
        raise AssertionError("old-key positive baseline required")
    identities = {value["peer_id"] for value in baseline}
    if (len(identities) != 3 or any(value["members"] != {str(peer) for peer in identities} for value in baseline)
            or any(value["snapshot"] != baseline[0]["snapshot"] for value in baseline)):
        raise AssertionError("distinct consistent peers required")
    if any(probe(peer, "new")["state"] != "denied" for peer in config["peers"]):
        raise AssertionError("new key must start unauthorized")
    remaining = 900 - (clock() - started)
    if remaining <= 0:
        raise TimeoutError("rotation deadline exceeded")
    ready({"scenario": "S3-Qdrant-key-rotation", "phase": "baseline_verified", "remaining_seconds": int(remaining)})
    consecutive = 0
    unavailable_since = {}
    longest_outage = 0
    while clock() - started < 900:
        complete = True
        healthy_peers = 0
        for peer, expected in zip(config["peers"], baseline):
            observed = clock()  # Include both request timeouts in the restart bound.
            new, old = probe(peer, "new"), probe(peer, "old")
            healthy = [value for value in (new, old) if value["state"] == "allowed"]
            if any(value != expected for value in healthy):
                raise AssertionError("peer identity or data change")
            if not healthy:
                if not any(value["state"] in ("unavailable", "partial") for value in (new, old)):
                    raise AssertionError("both identities denied")
                unavailable_since.setdefault(peer, observed)
                outage = clock() - unavailable_since[peer]
                longest_outage = max(longest_outage, outage)
                if outage >= 60:
                    raise TimeoutError("peer restart exceeded 60 seconds")
            else:
                healthy_peers += 1
                if peer in unavailable_since:
                    outage = clock() - unavailable_since.pop(peer)
                    longest_outage = max(longest_outage, outage)
                    if outage >= 60:
                        raise TimeoutError("peer restart exceeded 60 seconds")
            complete = complete and new["state"] == "allowed" and old["state"] == "denied"
        if healthy_peers < 2:
            raise AssertionError("fewer than two healthy peers during rolling restart")
        consecutive = consecutive + 1 if complete else 0
        elapsed = clock() - started
        if consecutive >= 2 and elapsed < 900:
            return {"scenario": "S3-Qdrant-key-rotation", "passed": True, "peers": 3,
                    "consecutive_rounds": consecutive, "writes": 0, "deadline_seconds": 900,
                    "minimum_healthy_peers": 2, "peer_restart_deadline_seconds": 60,
                    "longest_observed_restart_seconds": round(longest_outage, 3),
                    "elapsed_seconds": round(elapsed, 3),
                    "certificate_and_encryption_key_rotation": "not_tested"}
        pause(5)
    raise TimeoutError("rotation deadline exceeded")


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument("--config", required=True)
    options = flags.parse_args()
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(900)
    try:
        config = json.loads(private_file(options.config, 65536))
        result = exercise(config, Probe(config), ready=lambda value: print(json.dumps(value), flush=True))
        print(json.dumps(result))
    except Exception:
        print(json.dumps({"scenario": "S3-Qdrant-key-rotation", "passed": False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
