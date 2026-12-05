#!/usr/bin/env python3
"""Exercise real TLS/authenticated Collector ingestion; never impersonate vendor acceptance."""
import argparse
import json
import socket
import ssl
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path


def run(args):
    context = ssl.create_default_context(cafile=str(args.tls / "ca.crt"))
    marker = "mrm-probe-" + uuid.uuid4().hex
    now = str(time.time_ns())
    resource = {"attributes": [{"key": "service.name", "value": {"stringValue": marker}}]}
    payloads = {
        "traces": {"resourceSpans": [{"resource": resource, "scopeSpans": [{"spans": [{
            "traceId": uuid.uuid4().hex, "spanId": uuid.uuid4().hex[:16], "name": marker,
            "startTimeUnixNano": now, "endTimeUnixNano": str(int(now) + 1000)}]}]}]},
        "metrics": {"resourceMetrics": [{"resource": resource, "scopeMetrics": [{"metrics": [{
            "name": marker, "gauge": {"dataPoints": [{"timeUnixNano": now, "asInt": "1"}]}}]}]}]},
        "logs": {"resourceLogs": [{"resource": resource, "scopeLogs": [{"logRecords": [{
            "timeUnixNano": now, "body": {"stringValue": marker}}]}]}]},
    }

    def send(signal, token):
        request = urllib.request.Request(args.endpoint + "/v1/" + signal,
            data=json.dumps(payloads[signal]).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + token})
        with urllib.request.urlopen(request, context=context, timeout=5) as response:
            result = json.load(response)
            if result.get("partialSuccess"):
                raise AssertionError("Collector partially rejected signal: " + str(result))

    deadline = time.monotonic() + 60
    while True:
        try:
            send("logs", "incorrect-token")
        except urllib.error.HTTPError as error:
            assert error.code == 401, error.code
            break
        except (urllib.error.URLError, TimeoutError):
            if time.monotonic() >= deadline:
                raise
            time.sleep(0.25)
        else:
            raise AssertionError("Unauthenticated ingestion succeeded")
    started = time.monotonic()
    for signal in payloads:
        send(signal, args.token.read_text().strip())

    audit_marker = marker + "-audit"
    # AEP transport uses RFC6587 octet framing around RFC5424 records.
    record = ("<134>1 2026-12-02T00:00:00Z aep audit - bank-test - " +
              json.dumps({"eventId": audit_marker, "payloadHash": "sha256:" + "a" * 64})).encode()
    audit_context = ssl.create_default_context(cafile=str(args.tls / "ca.crt"))
    audit_context.load_cert_chain(args.tls / "client.crt", args.tls / "client.key")
    with socket.create_connection(("localhost", args.syslog_port), timeout=5) as sock:
        with audit_context.wrap_socket(sock, server_hostname="localhost") as secure:
            secure.sendall(str(len(record)).encode() + b" " + record)
    while time.monotonic() - started < 60:
        records = []
        if args.evidence.exists():
            for line in args.evidence.read_text().splitlines():
                try:
                    records.append(json.loads(line))
                except json.JSONDecodeError:
                    pass  # Writer may still be completing its last line.
        observed = {signal: any(marker in json.dumps(r) and key in r for r in records)
                    for signal, key in [("traces", "resourceSpans"),
                                        ("metrics", "resourceMetrics"), ("logs", "resourceLogs")]}
        audit = any(audit_marker in json.dumps(r) and "sha256:" + "a" * 64 in json.dumps(r)
                    for r in records)
        if all(observed.values()) and audit:
            print(json.dumps({"probe": marker, "signals": observed, "audit": audit,
                              "unauthenticatedHTTPStatus": 401,
                              "deliverySeconds": time.monotonic() - started,
                              "scope": "synthetic real-collector transport acceptance"}))
            return
        time.sleep(0.25)
    raise AssertionError("Collector did not export all signals and audit within 60 seconds")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--endpoint", default="https://localhost:4318")
    parser.add_argument("--tls", type=Path, required=True)
    parser.add_argument("--token", type=Path, required=True)
    parser.add_argument("--evidence", type=Path, required=True)
    parser.add_argument("--syslog-port", type=int, default=6514)
    run(parser.parse_args())
