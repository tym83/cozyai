#!/usr/bin/env python3
"""Verify per-tenant allocated GPU series in a workload Prometheus."""
import argparse
import json
import urllib.parse
import urllib.request

p = argparse.ArgumentParser()
p.add_argument("--prometheus", required=True)
p.add_argument("--tenant", required=True)
p.add_argument("--expected-units", type=int, required=True)
p.add_argument("--output", required=True)
a = p.parse_args()
query = 'sum((kube_pod_container_resource_limits{resource=~"nvidia_com_(gpu|gpu_shared|mig_.*)",node!=""} * on(namespace,pod) group_left() max by(namespace,pod) (kube_pod_status_phase{phase=~"Running|Pending"} == 1)) * on(namespace,pod) group_left() max by(namespace,pod) (kube_pod_labels{label_ai_aenix_io_tenant=' + json.dumps(a.tenant) + '}))'
url = a.prometheus.rstrip("/") + "/api/v1/query?" + urllib.parse.urlencode({"query": query})
with urllib.request.urlopen(url, timeout=30) as response:
    body = json.load(response)
assert body["status"] == "success"
series = body["data"]["result"]
assert len(series) == 1, "missing or ambiguous allocation metrics"
actual = float(series[0]["value"][1])
assert actual == a.expected_units, (actual, a.expected_units)
with open(a.output, "w") as f:
    json.dump({"scenario": "K14", "tenant": a.tenant, "expectedUnits": a.expected_units,
               "observedUnits": actual, "errorUnits": 0, "hardwareUtilization": "hardware-probe-required"}, f, indent=2)
