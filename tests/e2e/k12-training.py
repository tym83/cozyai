#!/usr/bin/env python3
"""K12 lifecycle driver. Requires an existing smoke AITrainingJob; never installs operators."""
import argparse
import json
import subprocess
import time

p = argparse.ArgumentParser()
p.add_argument("--management-context", required=True)
p.add_argument("--workload-context", required=True)
p.add_argument("--namespace", required=True)
p.add_argument("--job", required=True)
p.add_argument("--output", required=True)
a = p.parse_args()


def kubectl(context, *args):
    return subprocess.check_output(["kubectl", "--context", context, "-n", a.namespace, *args], text=True)


def current():
    return json.loads(kubectl(a.management_context, "get", "aitrainingjob", a.job, "-o", "json"))


def wait_for(fn, seconds):
    start = time.monotonic()
    while time.monotonic() - start < seconds:
        value = fn()
        if value:
            return value, time.monotonic() - start
        time.sleep(2)
    raise AssertionError(f"condition not satisfied in {seconds}s")


def logs(event):
    pods = json.loads(kubectl(a.workload_context, "get", "pods", "-l", f"ai.aenix.io/training-job={a.job}", "-o", "json"))["items"]
    steps = []
    for pod in pods:
        if pod["status"].get("phase") != "Running" or pod["metadata"].get("deletionTimestamp"):
            continue
        data = kubectl(a.workload_context, "logs", pod["metadata"]["name"], "-c", "node")
        for line in data.splitlines():
            try:
                record = json.loads(line)
                if record.get("event") == event:
                    steps.append(record["step"])
            except ValueError:
                continue
    return max(steps, default=0)


initial = current()
assert initial["spec"]["task"]["nodes"] >= 2, "K12 requires >=2 nodes"
assert not initial["spec"].get("suspended"), "start with an active smoke job"
step, start_seconds = wait_for(lambda: logs("committed") >= 5 and logs("committed"), 180)
# Exercise the user suspension path. Hardware/stand operator separately drives
# real Kueue preemption; this driver does not mutate ClusterQueue quotas.
try:
    kubectl(a.management_context, "patch", "aitrainingjob", a.job, "--type=merge", "-p", '{"spec":{"suspended":true}}')
    _, stop_seconds = wait_for(lambda: current().get("status", {}).get("phase") == "Suspended", 180)
finally:
    kubectl(a.management_context, "patch", "aitrainingjob", a.job, "--type=merge", "-p", '{"spec":{"suspended":false}}')
restored, resume_seconds = wait_for(lambda: logs("restored"), 180)
assert restored >= step, (step, restored)
# Exercise Kueue's own eviction/re-admission path without changing queue budgets.
trainjob = json.loads(kubectl(a.workload_context, "get", "trainjob", "training-" + initial["metadata"]["uid"], "-o", "json"))
workloads = json.loads(kubectl(a.workload_context, "get", "workloads.kueue.x-k8s.io", "-o", "json"))["items"]
owned = [w for w in workloads if any(o.get("uid") == trainjob["metadata"]["uid"] for o in w["metadata"].get("ownerReferences", []))]
assert len(owned) == 1, "expected exactly one Kueue Workload for TrainJob"
workload = owned[0]["metadata"]["name"]
assert owned[0].get("spec", {}).get("active", True), "workload already deactivated"
before_eviction, _ = wait_for(lambda: logs("committed"), 180)


def evicted_and_stopped():
    w = json.loads(kubectl(a.workload_context, "get", "workload", workload, "-o", "json"))
    evicted = any(c["type"] == "Evicted" and c["status"] == "True" for c in w.get("status", {}).get("conditions", []))
    pods = json.loads(kubectl(a.workload_context, "get", "pods", "-l", f"ai.aenix.io/training-job={a.job}", "-o", "json"))["items"]
    return evicted and not pods


try:
    kubectl(a.workload_context, "patch", "workload", workload, "--type=merge", "-p", '{"spec":{"active":false}}')
    _, eviction_seconds = wait_for(evicted_and_stopped, 180)
finally:
    kubectl(a.workload_context, "patch", "workload", workload, "--type=merge", "-p", '{"spec":{"active":true}}')
eviction_restore, readmission_seconds = wait_for(lambda: logs("restored"), 180)
assert eviction_restore >= before_eviction, (before_eviction, eviction_restore)
result = {"scenario": "K12", "mode": "fake-gpu-smoke", "initialStep": step,
          "restoredStep": restored, "startSeconds": start_seconds,
          "stopSeconds": stop_seconds, "resumeSeconds": resume_seconds,
          "kueueEvictionSeconds": eviction_seconds, "readmissionSeconds": readmission_seconds,
          "evictionRestoredStep": eviction_restore,
          "hardwareRDMA": "not-tested", "kueueEviction": "workload-deactivation",
          "priorityPreemption": "separate-hardware-or-dedicated-queue-probe"}
with open(a.output, "w") as f:
    json.dump(result, f, indent=2)
print(json.dumps(result))
