import json
import pathlib
import tempfile
import unittest
from release_run import generate
from release_values import write as write_values
from release_values import references, validate_rendered


class ReleaseRunTests(unittest.TestCase):
    def test_missing_inventory_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ValueError):
                generate(tmp, "a" * 40, "run")

    def test_wrong_subject_fails_before_packaging(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            (root / "subjects").mkdir()
            for name in ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "downloader", "pod-access", "cozyai", "enterprise", "guardrails", "guardrails-worker", "evaluation", "redteam", "training-smoke", "training"):
                for variant in (("standard",) if name in ("evaluation", "redteam", "training-smoke", "training", "guardrails-worker") else ("standard", "fips")):
                    name_variant = name + "-" + variant
                    (root / "subjects" / (name_variant + ".json")).write_text(json.dumps({"name": name_variant, "image": "test", "digest": "sha256:" + "a" * 64}))
                    d = root / "materials" / ("materials-" + name_variant)
                    d.mkdir(parents=True)
                    (d / "image.txt").write_text("wrong-subject")
            with self.assertRaisesRegex(ValueError, "subject mismatch"):
                generate(root, "a" * 40, "run")


class CompleteRunTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = pathlib.Path(self.tmp.name)
        self.commit = "a" * 40
        for name in ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "downloader", "pod-access", "cozyai", "enterprise", "guardrails", "guardrails-worker", "evaluation", "redteam", "training-smoke", "training"):
            for variant in (("standard",) if name in ("evaluation", "redteam", "training-smoke", "training", "guardrails-worker") else ("standard", "fips")):
                identity = name + "-" + variant
                image = "ghcr.io/tym83/" + name
                digest = "sha256:" + "b" * 64
                self.write("subjects/" + identity + ".json", {"name": identity, "image": image, "digest": digest})
                folder = "materials/materials-" + identity + "/"
                self.write(folder + "image.txt", image + "@" + digest)
                for arch in (("amd64",) if name == "training" else ("amd64", "arm64")):
                    self.write(folder + arch + ".cdx.json", {"bomFormat": "CycloneDX", "components": [{}]})
                    self.write(folder + arch + ".spdx.json", {"spdxVersion": "SPDX-2.3", "packages": [{}]})
                    self.write(folder + arch + ".vex.json", {"schema": "cozyai.vex-disposition/v1", "status": "no_findings", "image": image + "@" + digest})
                    self.write(folder + arch + ".scan.json", {"SchemaVersion": 2, "Results": [{"Vulnerabilities": []}]})
                self.write(folder + "signature-verification.json", {})
                self.write(folder + "attestations.jsonl", {})
                self.write(folder + "provenance-verification.json", {"predicate": {"invocation": {"configSource": {"digest": {"sha1": self.commit}, "entryPoint": ".github/workflows/images.yml"}}}})
        self.write("e2e/network-probe.json", {"status": "passed", "directPublicBlocked": 3, "proxyHTTPS": 1, "directTargetBlocked": True, "elapsedSeconds": 12})
        for name in ("probe-cis.json", "cozyai-platform-audit.json", "cozyai-meter-agent-audit.json", "openbao-audit.json"):
            self.write("e2e/" + name, {"findings": [], "podTemplates": 3})
        events = [{"Action": "pass", "Package": "github.com/tym83/cozyai/internal/" + name} for name in
                  ("security", "keymaterial", "serverless", "meter", "gateway", "gateway/limits", "gateway/agents", "modelartifact", "podaccess", "sandboxapi", "identity", "pam", "audit", "enterprise", "guardrails", "contentlog", "orgpolicy", "organizationapi", "telemetry", "mrm")]
        events += [{"Action": "pass", "Test": name} for name in ("TestJWKRejectsOversizedRSAModulus", "TestApprovedAlgorithms", "TestCheck", "TestCorporateCAProxyAndTLS", "TestEveryEntrypointChecksPolicy", "TestSSHRejectsUnapprovedNegotiation", "TestRedisDistributedLimit", "TestKubernetesCorporateRootsAndTLS", "TestKubernetesConfigFactoriesEnforcePolicy", "TestKubernetesHTTPSProxyIdentity", "TestCorporateTLSConfigPreservesPeerRoots", "TestOTLPThreeSignalsAndHTTPPrivacy", "TestExporterTLSConfiguration", "TestObjectStorageCorporateTLS", "TestKubernetesTrustBundleRotation", "TestExternalProviderSharedAdmission/Valkey", "TestExternalAccountingDispatch/azure", "TestExternalAccountingDispatch/bedrock_cache_accounting")]
        self.write("fips/fips-tests.jsonl", "\n".join(json.dumps(e) for e in events))
        self.write("fips/startup-checks.log", "\n".join("bin/" + name + ": downgrade refused" for name in
                   ("controller", "gateway", "serverless", "meter", "meter-agent", "sandbox-api", "model-artifact", "pod-access", "cozyai", "cozyai-enterprise", "guardrails")))
        self.write("e2e/evidence-tests.log", "Ran 8 tests\nOK\n")
        write_values(self.root / "subjects", self.root / "deployment", self.commit, "sha-" + self.commit)
        for path in (self.root / "deployment").glob("*.values.json"):
            values = json.loads(path.read_text())
            # Explicit fixture; real CI renders these files with Helm.
            self.write("deployment/" + path.name.replace(".values.json", ".rendered.yaml"), "\n".join(references(values)))
        self.write("deployment/render-validation.json", validate_rendered(self.root / "deployment"))

    def write(self, name, value):
        p = self.root / name
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(value if isinstance(value, str) else json.dumps(value))

    def test_complete_and_wrong_commit(self):
        result = generate(self.root, self.commit, "test-run")
        self.assertEqual({s["id"] for s in result["scenarios"]}, {"K5", "K8", "K9", "K20"})
        with self.assertRaisesRegex(ValueError, "source"):
            generate(self.root, "c" * 40, "test-run")

    def test_missing_training_sbom(self):
        (self.root / "materials/materials-training-standard/amd64.cdx.json").unlink()
        with self.assertRaises(FileNotFoundError):
            generate(self.root, self.commit, "test-run")

    def test_wrong_deployment_digest(self):
        path = self.root / "deployment/platform-fips.values.json"
        values = json.loads(path.read_text())
        values["images"]["controller"]["digest"] = "sha256:" + "0" * 64
        self.write("deployment/platform-fips.values.json", values)
        with self.assertRaisesRegex(ValueError, "deployment values"):
            generate(self.root, self.commit, "test-run")

    def test_missing_rendered_image(self):
        self.write("deployment/platform-fips.rendered.yaml", "missing images")
        with self.assertRaisesRegex(ValueError, "missing from rendered"):
            generate(self.root, self.commit, "test-run")

    def test_failed_network(self):
        self.write("e2e/network-probe.json", {"status": "passed", "directPublicBlocked": 2})
        with self.assertRaisesRegex(ValueError, "network"):
            generate(self.root, self.commit, "test-run")

    def test_missing_fips_coverage(self):
        self.write("fips/fips-tests.jsonl", '{"Action":"pass"}\n')
        with self.assertRaisesRegex(ValueError, "coverage"):
            generate(self.root, self.commit, "test-run")

    def test_critical_scan(self):
        self.write("materials/materials-controller-fips/amd64.scan.json",
                   {"SchemaVersion": 2, "Results": [{"Vulnerabilities": [{"Severity": "CRITICAL"}]}]})
        with self.assertRaisesRegex(ValueError, "critical"):
            generate(self.root, self.commit, "test-run")

    def test_clean_disposition_cannot_hide_findings(self):
        self.write("materials/materials-controller-fips/amd64.scan.json",
                   {"SchemaVersion": 2, "Results": [{"Vulnerabilities": [{"Severity": "HIGH", "VulnerabilityID": "CVE-test"}]}]})
        with self.assertRaisesRegex(ValueError, "VEX"):
            generate(self.root, self.commit, "test-run")
