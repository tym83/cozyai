import unittest
from release_vex import vex


class VEXTests(unittest.TestCase):
    def test_no_false_suppression(self):
        result = vex({"Results": [{"Vulnerabilities": [{"VulnerabilityID": "CVE-2026-1"}]}]},
                     "ghcr.io/tym83/test@sha256:" + "a" * 64, "2026-12-02T00:00:00Z")
        self.assertEqual(result["statements"][0]["status"], "under_investigation")

    def test_unpinned_rejected(self):
        with self.assertRaises(ValueError):
            vex({}, "image:latest", "now")

    def test_clean_scan_has_explicit_disposition(self):
        result = vex({"Results": []}, "ghcr.io/tym83/test@sha256:" + "a" * 64, "now")
        self.assertEqual(result["status"], "no_findings")
        self.assertNotIn("@context", result)
