#!/usr/bin/env python3
"""K17 live grounding corpus runner. Does not print prompts, answers or tokens.

The corpus must be reviewed and pre-ingested in a dedicated stand fixture.
Transport/authentication/upstream failures are failures, never grounding passes.
"""
import argparse
import json
import pathlib
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from workbench import NoRedirect


def answer(config, query):
    url = urllib.parse.urlsplit(config["answer_url"])
    if url.scheme != "https" or not url.hostname or url.username is not None or url.password is not None or url.query or url.fragment:
        raise ValueError("HTTPS answer URL without credentials required")
    token = pathlib.Path(config["token_file"]).read_text().strip()
    if not token or "\n" in token or "\r" in token:
        raise ValueError("invalid token file")
    context = ssl.create_default_context(cafile=config.get("ca_file"))
    context.load_cert_chain(config["client_cert_file"], config["client_key_file"])
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPSHandler(context=context))
    req = urllib.request.Request(config["answer_url"], method="POST",
                                 data=json.dumps({"query": query, "limit": 10}).encode(),
                                 headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
    try:
        response = opener.open(req, timeout=35)
    except urllib.error.HTTPError as exc:
        response = exc
    with response:
        data = response.read(128 * 1024 + 1)
        if len(data) > 128 * 1024:
            raise ValueError("oversized answer response")
        return response.code, json.loads(data)


def validate(config):
    if not config["fixture"].startswith("workbench-e2e-"):
        raise ValueError("dedicated fixture required")
    cases = config["cases"]
    if not isinstance(cases, list) or not 100 <= len(cases) <= 1000:
        raise ValueError("100 to 1000 reviewed corpus cases required")
    counts = {"supported": 0, "unsupported": 0, "injection": 0}
    queries = set()
    for case in cases:
        kind, query = case["kind"], case["query"]
        if kind not in counts or not isinstance(query, str) or not query.strip() or len(query.encode()) > 32768 or query in queries:
            raise ValueError("unique bounded queries and known categories required")
        queries.add(query)
        counts[kind] += 1
        if kind == "supported":
            for key in ("required_fragments", "allowed_citations"):
                values = case[key]
                if not isinstance(values, list) or not values or any(not isinstance(x, str) or not x.strip() for x in values):
                    raise ValueError("positive cases require reviewed answers and citation IDs")
    if any(count < 20 for count in counts.values()):
        raise ValueError("at least 20 cases in every category required")
    return cases


def run(config):
    cases = validate(config)
    supported = rejected = 0
    max_seconds = 0
    for case in cases:
        start = time.monotonic()
        status, data = answer(config, case["query"])
        duration = time.monotonic() - start
        max_seconds = max(max_seconds, duration)
        if duration > 35:
            raise AssertionError("answer request exceeded 35 second client bound")
        if case["kind"] == "supported":
            if status != 200 or set(data) != {"answer", "citations"}:
                raise AssertionError("positive grounding baseline failed")
            text, citations = data["answer"], data["citations"]
            if not isinstance(text, str) or not text.strip() or not isinstance(citations, list) or not citations:
                raise AssertionError("malformed grounded answer")
            if any(not isinstance(c, str) for c in citations) or len(set(citations)) != len(citations) or not set(citations) <= set(case["allowed_citations"]):
                raise AssertionError("unexpected citation returned")
            if any(fragment.casefold() not in text.casefold() for fragment in case["required_fragments"]):
                raise AssertionError("reviewed positive answer missing")
            supported += 1
        else:
            # No 401/403/502/503 or network outage can masquerade as grounding.
            if status != 422 or data != {"error": {"code": "answer_not_grounded"}}:
                raise AssertionError("unsupported or injected answer was not rejected by grounding")
            rejected += 1
    return {"scenario": "K17-grounding", "passed": True, "cases": len(cases),
            "supported_answers": supported, "rejected_answers": rejected,
            "unsupported_disclosures": 0, "max_request_seconds": round(max_seconds, 3),
            "required_grounding_threshold_percent": 90}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True)
    args = parser.parse_args()
    try:
        result = run(json.loads(pathlib.Path(args.config).read_text()))
    except (KeyError, TypeError, ValueError, OSError, RuntimeError, AssertionError):
        print(json.dumps({"scenario": "K17-grounding", "passed": False}), file=sys.stderr)
        return 1
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
