import json
from pathlib import Path
import unittest


class DashboardTest(unittest.TestCase):
    def test_tenant_filter_and_no_false_share_attribution(self):
        dashboard = json.loads((Path(__file__).parent / "gpu-tenants.json").read_text())
        self.assertEqual(len(dashboard["panels"]), 4)
        for panel in dashboard["panels"][:3]:
            expression = panel["targets"][0]["expr"]
            self.assertIn('label_ai_aenix_io_tenant=~"$tenant"', expression)
            self.assertIn('on(namespace,pod)', expression)
        allocations = dashboard["panels"][2]["targets"][0]["expr"]
        self.assertIn('node!=""', allocations)
        self.assertIn('phase=~"Running|Pending"', allocations)
        panel = dashboard["panels"][3]
        self.assertIn("not tenant billing", panel["title"])
        self.assertNotIn("group_left", panel["targets"][0]["expr"])
