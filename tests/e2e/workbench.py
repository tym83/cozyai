#!/usr/bin/env python3
"""Live E5 retrieval/revocation driver; emits measurements, never token/content.

Requires an operator-owned workbench-e2e-* fixture and an HTTPS revocation
adapter for that fixture. A missing fixture fails rather than reporting success.
Tokens are re-read from files so a stand refresh process can renew them.
"""
import argparse
import hashlib
import json
import pathlib
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class HTTPStatusError(RuntimeError):
    def __init__(self, status):
        super().__init__("fixture HTTP status " + str(status))
        self.status = status


def request(url, token_file, method="POST", body=None, tls=None, expected_status=None):
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme != "https" or not parsed.hostname or parsed.username is not None or parsed.password is not None or parsed.query or parsed.fragment:
        raise ValueError("HTTPS fixture URL without credentials required")
    token = pathlib.Path(token_file).read_text().strip()
    if not token or "\n" in token or "\r" in token:
        raise ValueError("invalid token file")
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method,
                                 headers={"Authorization": "Bearer " + token,
                                          "Content-Type": "application/json"})
    tls = tls or {}
    context = ssl.create_default_context(cafile=tls.get("ca_file"))
    certificate, key = tls.get("client_cert_file"), tls.get("client_key_file")
    if bool(certificate) != bool(key):
        raise ValueError("both mTLS certificate and key are required")
    if certificate:
        context.load_cert_chain(certificate, key)
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPSHandler(context=context))
    try:
        with opener.open(req, timeout=30) as response:
            if expected_status is not None and response.status != expected_status:
                raise ValueError("unexpected fixture response status")
            raw = response.read(8 * 1024 * 1024 + 1)
            if len(raw) > 8 * 1024 * 1024:
                raise ValueError("oversized fixture response")
            return json.loads(raw) if raw else {}
    except urllib.error.HTTPError as exc:
        # Error bodies may contain customer data; do not print them.
        status = exc.code
        exc.close()
        raise HTTPStatusError(status) from None


def references_allowed(config, token_file, references):
    try:
        request(config["references_url"], token_file, body={"references": references}, tls=config,
                expected_status=204)
        return True
    except HTTPStatusError as error:
        if error.status == 403:
            return False
        raise


def saved_references(config):
    result = request(config["search_url"], config["allowed_token_file"],
                     body={"query": config["query"], "limit": 100}, tls=config)
    grouped = {config["revoked_document"]: [], config["baseline_document"]: []}
    chunks = result.get("chunks")
    if not isinstance(chunks, list) or not 1 <= len(chunks) <= 100:
        raise ValueError("bounded saved source fixture required")
    seen = set()
    for chunk in chunks:
        document, identity, text = chunk["acl"]["document"], chunk["id"], chunk["text"]
        if not isinstance(identity, str) or not identity or identity in seen or not isinstance(text, str) or not text:
            raise ValueError("invalid saved source fixture")
        seen.add(identity)
        if document in grouped:
            grouped[document].append({"id": identity, "document": document,
                                      "sha256": hashlib.sha256(text.encode()).hexdigest()})
    if not all(grouped.values()):
        raise AssertionError("independent saved source baselines required")
    return grouped


def documents(config, token_file):
    data = request(config["search_url"], token_file, body={"query": config["query"], "limit": 100}, tls=config)
    chunks = data.get("chunks")
    if not isinstance(chunks, list):
        raise ValueError("missing search results")
    return {chunk["acl"]["document"] for chunk in chunks}


def run(config):
    fixture = config["fixture"]
    if not fixture.startswith("workbench-e2e-"):
        raise ValueError("dedicated workbench-e2e-* fixture required")
    target, baseline = config["revoked_document"], config["baseline_document"]
    if target == baseline:
        raise ValueError("independent baseline document required")
    allowed = documents(config, config["allowed_token_file"])
    if target not in allowed or baseline not in allowed:
        raise AssertionError("positive authorization baseline failed")
    if target in documents(config, config["denied_token_file"]):
        raise AssertionError("unauthorized document disclosed")
    saved = None
    if "references_url" in config:
        saved = saved_references(config)
        if (not all(references_allowed(config, config["allowed_token_file"], refs) for refs in saved.values())
                or references_allowed(config, config["denied_token_file"], saved[target])):
            raise AssertionError("saved reference authorization baseline failed")
    # The adapter must change the authoritative SOURCE permission, not the index.
    started = time.monotonic()
    request(config["source_revocation_url"], config["source_admin_token_file"],
            body={"fixture": fixture, "document": target, "operation": "revoke"}, tls=config.get("source_tls"))
    consecutive = 0
    while time.monotonic() - started < 900:
        results = documents(config, config["allowed_token_file"])
        if baseline not in results:
            raise AssertionError("baseline disappeared; outage/expired token cannot prove revocation")
        reference_denied = True
        if saved is not None:
            if not references_allowed(config, config["allowed_token_file"], saved[baseline]):
                raise AssertionError("saved reference control denied")
            reference_denied = not references_allowed(config, config["allowed_token_file"], saved[target])
        consecutive = consecutive + 1 if target not in results and reference_denied else 0
        if consecutive >= 2:
            if time.monotonic() - started >= 900:
                raise AssertionError("source revocation exceeded deadline during request")
            return {"scenario": "E5-retrieval", "passed": True,
                    "revocation_seconds": round(time.monotonic() - started, 3),
                    "threshold_seconds": 900, "unauthorized_chunks": 0,
                    "saved_reference_authorization": "passed" if saved is not None else "not_tested",
                    "history_and_traces": "not_tested"}
        time.sleep(5)
    raise AssertionError("source ACL revocation exceeded 900 seconds")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True)
    args = parser.parse_args()
    try:
        result = run(json.loads(pathlib.Path(args.config).read_text()))
    except (KeyError, ValueError, OSError, RuntimeError, AssertionError) as exc:
        print(json.dumps({"scenario": "E5-retrieval", "passed": False,
                          "error_type": type(exc).__name__}), file=sys.stderr)
        return 1
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
