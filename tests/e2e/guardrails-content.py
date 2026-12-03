#!/usr/bin/env python3
"""E4/S3 live content-access boundary driver; creates or changes no grants."""
import argparse
import json
import ssl
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--url", required=True, help="HTTPS guardrails service base URL")
    p.add_argument("--tenant", required=True)
    p.add_argument("--record", required=True)
    p.add_argument("--request", required=True, help="tenant-org/approved-request")
    p.add_argument("--ca", required=True)
    p.add_argument("--cert", required=True)
    p.add_argument("--key", required=True)
    p.add_argument("--reader-token-file", required=True)
    p.add_argument("--other-token-file", required=True)
    p.add_argument("--expect-destroyed", action="store_true")
    p.add_argument("--output", default="guardrails-content-evidence.json")
    args = p.parse_args()
    if not args.url.startswith("https://"):
        p.error("HTTPS required")
    tls = ssl.create_default_context(cafile=args.ca)
    tls.load_cert_chain(args.cert, args.key)
    path = args.url.rstrip("/") + "/internal/guardrails/v1/content/" + urllib.parse.quote(args.tenant, safe="") + "/" + urllib.parse.quote(args.record, safe="")

    def read(token_file, approval):
        request = urllib.request.Request(path + "?request=" + urllib.parse.quote(approval, safe=""),
                                         headers={"Authorization": "Bearer " + Path(token_file).read_text().strip()})
        try:
            with urllib.request.urlopen(request, context=tls, timeout=5) as response:
                data = response.read()
                return response.status, len(data)
        except urllib.error.HTTPError as error:
            return error.code, 0

    denied = [read(args.reader_token_file, ""), read(args.reader_token_file, "tenant-invalid/missing"),
              read(args.other_token_file, args.request)]
    assert all(status == 403 and size == 0 for status, size in denied), "unauthorized disclosure"
    status, size = read(args.reader_token_file, args.request)
    if args.expect_destroyed:
        assert status == 403 and size == 0, "deleted key content still accessible"
    else:
        assert status == 200 and size > 0, "approved content read failed"
    Path(args.output).write_text(json.dumps({"scenarios": ["E4", "S3"], "denialCases": len(denied),
                                           "unauthorizedDisclosures": 0, "destroyed": args.expect_destroyed,
                                           "passed": True}, indent=2) + "\n")


if __name__ == "__main__":
    main()
