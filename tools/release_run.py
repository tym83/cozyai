#!/usr/bin/env python3
"""Validate CI observations before declaring the scoped release scenarios passed."""
import datetime
import json
import os
import pathlib
import sys
from release_values import generate as release_values
from release_values import validate_rendered


def generate(root, commit, run_id):
    root = pathlib.Path(root)
    subjects = [json.loads(p.read_text()) for p in sorted((root / "subjects").glob("*.json"))]
    expected = {f"{name}-{variant}" for name in ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "downloader", "pod-access", "cozyai", "enterprise", "guardrails") for variant in ("standard", "fips")} | {"evaluation-standard", "redteam-standard", "training-smoke-standard", "training-standard", "guardrails-worker-standard"}
    if {s["name"] for s in subjects} != expected or len(subjects) != len(expected):
        raise ValueError("incomplete or duplicated image inventory")
    for subject in subjects:
        folder = root / "materials" / ("materials-" + subject["name"])
        if (folder / "image.txt").read_text().strip() != subject["image"] + "@" + subject["digest"]:
            raise ValueError("image material subject mismatch")
        for arch in (("amd64",) if subject["name"] == "training-standard" else ("amd64", "arm64")):
            cdx = json.loads((folder / f"{arch}.cdx.json").read_text())
            spdx = json.loads((folder / f"{arch}.spdx.json").read_text())
            if cdx.get("bomFormat") != "CycloneDX" or not cdx.get("components") or not spdx.get("spdxVersion", "").startswith("SPDX-") or not spdx.get("packages"):
                raise ValueError("invalid SBOM format")
            vex = json.loads((folder / f"{arch}.vex.json").read_text())
            scan = json.loads((folder / f"{arch}.scan.json").read_text())
            if scan.get("SchemaVersion") != 2 or not scan.get("Results"):
                raise ValueError("missing scan coverage")
            if any(v["Severity"] == "CRITICAL" for r in scan.get("Results", []) for v in r.get("Vulnerabilities", [])):
                raise ValueError("critical vulnerability remains unresolved")
            findings = {v["VulnerabilityID"] for r in scan["Results"] for v in r.get("Vulnerabilities", [])}
            if findings:
                statements = vex.get("statements", [])
                if (vex.get("@context") != "https://openvex.dev/ns/v0.2.0"
                        or {v.get("vulnerability", {}).get("name") for v in statements} != findings
                        or any(v.get("status") != "under_investigation" for v in statements)):
                    raise ValueError("invalid or incomplete VEX findings")
            elif (vex.get("schema") != "cozyai.vex-disposition/v1" or vex.get("status") != "no_findings"
                  or vex.get("image") != subject["image"] + "@" + subject["digest"]):
                raise ValueError("missing clean-scan VEX disposition")
        for name in ("signature-verification.json", "provenance-verification.json", "attestations.jsonl"):
            if not (folder / name).read_text().strip():
                raise ValueError("missing cryptographic verification result")
        provenance = json.loads((folder / "provenance-verification.json").read_text())
        if isinstance(provenance, list):
            provenance = provenance[0]
        source = provenance.get("predicate", {}).get("invocation", {}).get("configSource", {})
        if source.get("digest", {}).get("sha1") != commit or source.get("entryPoint") != ".github/workflows/images.yml":
            raise ValueError("verified provenance source does not match release commit/workflow")
    probe = json.loads((root / "e2e/network-probe.json").read_text())
    if probe.get("status") != "passed" or probe.get("directPublicBlocked") != 3 or probe.get("proxyHTTPS") != 1 or not probe.get("directTargetBlocked") or probe.get("elapsedSeconds", 999) > 30:
        raise ValueError("network probe thresholds not met")
    for name in ("probe-cis.json", "cozyai-platform-audit.json", "cozyai-meter-agent-audit.json", "openbao-audit.json"):
        audit = json.loads((root / "e2e" / name).read_text())
        if audit["findings"] or audit["podTemplates"] < 1:
            raise ValueError("CIS/coverage threshold not met")
    events = [json.loads(line) for line in (root / "fips/fips-tests.jsonl").read_text().splitlines()]
    if any(e.get("Action") == "fail" for e in events) or not any(e.get("Action") == "pass" for e in events):
        raise ValueError("FIPS tests did not pass")
    passed_packages = {e.get("Package") for e in events if e.get("Action") == "pass" and not e.get("Test")}
    required_packages = {"github.com/tym83/cozyai/internal/" + name for name in
                         ("security", "keymaterial", "serverless", "meter", "gateway", "gateway/limits", "gateway/agents", "modelartifact", "podaccess", "sandboxapi", "identity", "pam", "audit", "enterprise", "guardrails", "contentlog", "orgpolicy", "organizationapi", "telemetry", "mrm")}
    if not required_packages.issubset(passed_packages):
        raise ValueError("FIPS key-path package coverage is incomplete")
    passed_tests = {e.get("Test") for e in events if e.get("Action") == "pass"}
    if not {"TestJWKRejectsOversizedRSAModulus", "TestApprovedAlgorithms", "TestCheck", "TestCorporateCAProxyAndTLS", "TestEveryEntrypointChecksPolicy", "TestSSHRejectsUnapprovedNegotiation", "TestRedisDistributedLimit", "TestKubernetesCorporateRootsAndTLS", "TestKubernetesConfigFactoriesEnforcePolicy", "TestKubernetesHTTPSProxyIdentity", "TestCorporateTLSConfigPreservesPeerRoots", "TestOTLPThreeSignalsAndHTTPPrivacy", "TestExporterTLSConfiguration", "TestObjectStorageCorporateTLS", "TestKubernetesTrustBundleRotation", "TestExternalProviderSharedAdmission/Valkey", "TestExternalAccountingDispatch/azure", "TestExternalAccountingDispatch/bedrock_cache_accounting"}.issubset(passed_tests):
        raise ValueError("required cryptographic policy tests did not run")
    checks = (root / "fips/startup-checks.log").read_text().splitlines()
    expected_checks = {"bin/" + name + ": downgrade refused" for name in
                       ("controller", "cozyai", "cozyai-enterprise", "gateway", "meter", "meter-agent", "model-artifact", "pod-access", "sandbox-api", "serverless", "guardrails")}
    if len(checks) != len(expected_checks) or set(checks) != expected_checks:
        raise ValueError("missing binary startup downgrade check")
    if "OK" not in (root / "e2e/evidence-tests.log").read_text():
        raise ValueError("evidence generator tests did not pass")
    catalogue = json.loads((root / "deployment/runtime-images.json").read_text())
    expected_values = release_values(subjects, commit, catalogue["tag"])
    for name, expected in expected_values.items():
        if json.loads((root / "deployment" / name).read_text()) != expected:
            raise ValueError("deployment values do not match verified image subjects")
    render_validation = validate_rendered(root / "deployment")
    if json.loads((root / "deployment/render-validation.json").read_text()) != render_validation:
        raise ValueError("deployment render validation mismatch")
    deployment_artifacts = sorted(expected_values) + [name + ".rendered.yaml" for name in sorted(render_validation["profiles"])] + ["render-validation.json"]
    groups = {
        "K5": [str(p.relative_to(root)) for p in sorted((root / "materials").rglob("*")) if p.is_file()] + [str(p.relative_to(root)) for p in sorted((root / "subjects").glob("*.json"))],
        "K8": ["e2e/network-probe.json", "e2e/policy-tests.jsonl", "e2e/cozyai-platform-audit.json", "e2e/cozyai-meter-agent-audit.json"],
        "K9": ["fips/fips-tests.jsonl", "fips/startup-checks.log", "e2e/probe-cis.json", "e2e/openbao-audit.json"],
        "K20": ["e2e/evidence-tests.log"] + ["deployment/" + name for name in deployment_artifacts],
    }
    return {"schema": "cozyai.evidence/v1", "commit": commit, "runID": run_id,
            "environment": "github-hosted-linux-kind-calico", "startedAt": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "scenarios": [{"id": k, "status": "passed", "artifacts": v} for k, v in groups.items()]}


if __name__ == "__main__":
    root = pathlib.Path(sys.argv[1])
    data = generate(root, os.environ["GITHUB_SHA"], os.environ["GITHUB_RUN_ID"] + "/" + os.environ["GITHUB_RUN_ATTEMPT"])
    (root / "run.json").write_text(json.dumps(data, indent=2) + "\n")
