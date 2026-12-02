import argparse
import copy
import datetime as dt
import json
import tempfile
import unittest
from unittest.mock import patch
import mrm


class AcceptanceDriverTests(unittest.TestCase):
    def test_live_contract_and_failed_receiver_evidence(self):
        now = dt.datetime.now(dt.timezone.utc)
        system = {"metadata": {"generation": 2}, "spec": {"modelRisk": {"tier": 1, "validationStatus": "Approved", "developer": "dev", "validator": "risk", "validUntil": (now + dt.timedelta(days=1)).isoformat()}}, "status": {"conditions": [{"type": "IndependentValidationReady", "status": "True", "observedGeneration": 2}]}}
        schedule = {"spec": {"monitoring": {"maxDrift": .1, "minQuality": .9, "maxFailureRate": .01, "maxAgeSeconds": 300}}, "status": {"lastMonitoringEvaluation": "e", "conditions": [{"type": "MonitoringHealthy", "status": "True"}]}}
        evaluation = {"status": {"phase": "Complete", "completedAt": now.isoformat(), "scores": {"drift": .1, "quality": .9, "failure_rate": .01}}}
        def command(*args):
            if args[0] == "kubectl":
                return {"aisystem": system, "evaluationschedule": schedule, "evaluation": evaluation}[args[4]]
            name = args[args.index("--format") + 1]
            if name == "audit-retention":
                return {"defaultComplianceRetentionVerified": True}
            return {"records": [1, 2, 3, 4]}
        telemetry = {"cozyai-" + service: {"metrics": 1, "logs": 1, "traces": 1, "p95DeliverySeconds": 60} for service in mrm.DEFAULT_SERVICES}
        with tempfile.NamedTemporaryFile(mode="w+") as file:
            json.dump(telemetry, file); file.flush()
            args = argparse.Namespace(namespace="tenant-bank-prod", system="s", schedule="s", enterprise="cli", organization="bank", start="2026-01-01T00:00:00Z", end="2026-02-01T00:00:00Z", audit_bucket="audit", otel_evidence=file.name, key_admin_url="https://gateway")
            with patch.object(mrm, "run", side_effect=command):
                self.assertEqual(mrm.check(args)["result"], "pass")
                schedule["spec"]["monitoring"]["maxAgeSeconds"] = 301
                with self.assertRaises(AssertionError):
                    mrm.check(args)
                schedule["spec"]["monitoring"]["maxAgeSeconds"] = 300
                telemetry["cozyai-controller"]["traces"] = 0
                file.seek(0); file.truncate(); json.dump(telemetry, file); file.flush()
                with self.assertRaises(AssertionError):
                    mrm.check(args)
