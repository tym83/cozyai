#!/usr/bin/env python3
"""Generate conservative OpenVEX from a Trivy JSON report.

Scanner observations are never automatically marked not_affected. Triage needs
an independently reviewed assertion; unresolved findings stay under_investigation.
"""
import argparse
import datetime
import hashlib
import json
import pathlib


def vex(report, image, timestamp):
    if "@sha256:" not in image:
        raise ValueError("VEX product must be digest pinned")
    statements = {}
    for result in report.get("Results", []):
        for finding in result.get("Vulnerabilities", []):
            vuln = finding["VulnerabilityID"]
            statements[vuln] = {"vulnerability": {"name": vuln},
                                "products": [{"@id": image}],
                                "status": "under_investigation",
                                "status_notes": "Scanner observation; no non-exploitability assertion has been approved."}
    if not statements:
        # OpenVEX requires at least one real vulnerability statement.
        return {"schema": "cozyai.vex-disposition/v1", "status": "no_findings",
                "image": image, "timestamp": timestamp,
                "note": "No scanner findings; no VEX statement is applicable. This is not an immunity assertion."}
    return {"@context": "https://openvex.dev/ns/v0.2.0",
            "@id": "https://github.com/tym83/cozyai/vex/" + hashlib.sha256((image + timestamp).encode()).hexdigest(),
            "author": "https://github.com/tym83/cozyai", "timestamp": timestamp,
            "version": 1, "statements": [statements[k] for k in sorted(statements)]}


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("report")
    p.add_argument("image")
    a = p.parse_args()
    print(json.dumps(vex(json.loads(pathlib.Path(a.report).read_text()), a.image,
                         datetime.datetime.now(datetime.timezone.utc).isoformat()), indent=2))
