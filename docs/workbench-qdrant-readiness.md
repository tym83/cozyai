# Qdrant readiness exclusion and recovery

`tests/e2e/workbench_qdrant_readiness.py` observes an approved single-peer fault on
an isolated three-peer AppCluster fixture. It performs only Kubernetes `get`
requests for Pods and EndpointSlices. It does not inject faults or alter resources.
Use a kubeconfig context with namespace-scoped read permission for those resources;
do not use production workloads. The release must start with `workbench-e2e-`.

Create a private mode-0600 JSON file:

```json
{
  "context": "workbench-fixture",
  "namespace": "tenant-fixture",
  "release": "workbench-e2e-health",
  "target": "workbench-e2e-health-qdrant-0"
}
```

Run from a host with `kubectl` and access to that context:

```sh
python3 tests/e2e/workbench_qdrant_readiness.py --config /secure/readiness.json
```

The initial receipt `baseline_verified` means all three distinct Pod UIDs are
Ready and serving through the ordinary Qdrant Service. Apply the fixture's approved
fault to the target peer only, keeping its TCP listener open but making its HTTPS
`/readyz` fail or time out. For example, a controlled process pause can exercise
the timeout while leaving the listening socket open. Preserve the fault-injection
receipt separately; this observer does not establish the fault's exact timestamp
or independently prove that TCP remained open. Keep the other two peers healthy.

The observer allows 300 seconds from baseline collection to apply the fault and
observe exclusion. From its first observation of target Pod NotReady, the target
must cease being a ready Service endpoint within **30 seconds**. Unknown endpoint
readiness counts as serving, matching Kubernetes routing semantics. Every endpoint
must reference the expected namespace, Pod name and UID; stale/foreign targets,
missing peers, replacements and unaffected-peer outages fail immediately.

After `exclusion_verified`, remove the fault. All three original Pod UIDs must be
Ready and serving in **two consecutive observations** within **300 seconds** of
that receipt. The probe interval is one second after each observation; API reads
have a five-second Kubernetes timeout and ten-second process timeout. The whole
process has a 610-second deadline. API/authentication failures never count as
exclusion. Receipts contain timing/counts only, never kubeconfig, server responses,
private payloads or certificates. An independent cleanup trap/operator must remove
the injected fault even if this observer fails.

This verifies Kubernetes readiness propagation and recovery. It does not establish
continuous availability, consensus quorum, certificate rotation, ingestion safety
or backup integrity. The mTLS transport and chart tests run without AppCluster;
the live fixture remains **NOT RUN** until separately evidenced.
