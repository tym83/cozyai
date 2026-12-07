# Notebook placement and idle-removal observation

`tests/e2e/workbench_notebook_idle.py` reads one disposable notebook Pod, its
scheduled Node and its single home PVC. Run it outside the notebook, using the
organization AppCluster kubeconfig/context. Verify that context against the
organization AppCluster reference; a context name alone cannot prove placement.
The caller needs GET on that Pod/PVC and its Node. The driver creates/deletes
nothing and never lists other tenants.

For each GPUClass profile, spawn a dedicated notebook and record the approved
GPUClass/profile snapshot, expected image digest, resource name/count, selector,
StorageClass and rendered idle timeout. Use the actual fixture values in a
private (0600) configuration file:

```json
{
  "context": "organization-appcluster",
  "namespace": "tenant-workbench-e2e-bank",
  "pod": "jupyter-alice",
  "container": "notebook",
  "image": "registry.example/notebook@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "gpu_resource": "nvidia.com/gpu",
  "gpu_count": 1,
  "node_selector": {"gpu-class": "fixture"},
  "storage_class": "organization-encrypted",
  "idle_seconds": 900
}
```

```sh
python3 tests/e2e/workbench_notebook_idle.py --config /secure/notebook-idle.json
```

Start while the notebook is active. **After** `placement_verified`, stop kernel
work, close browser/websocket clients and stop activity-producing probes. No
operator may stop/delete/restart the server, edit the Pod or modify the fixture
until the result. The timer starts at the baseline before activity stops, making
the bound conservative. Starting observation after a notebook has already been
idle is not valid idle-SLO evidence. Preserve Hub last-activity/culler logs and
Kubernetes deletion audit to confirm ordering and deletion cause.

The baseline requires a managed Ready/Running Pod, the configured immutable image,
exact GPU requests/limits, matching Pod selector and actual ready-node labels,
no automounted service-account token and a Bound PVC in the required class. The
driver then requires two consecutive observations of Pod absence, one second
apart, within **idle timeout + 120 seconds**, retaining the original Bound PVC UID
and a healthy original Node. Replacement/reappearance, observed failure/eviction,
node outage, changed spec, lost/replaced PVC, API errors and deadline exhaustion
fail. Each kubectl request has a 5-second server and 10-second process timeout.
The whole observer is bounded at idle timeout +130 seconds including setup.

The receipt proves observed state and timing, not the cause of deletion, physical
GPU execution, encryption implementation or billing. Attach Hub/culler/deletion
audit and actual storage-provider encryption evidence; do not substitute manual
Pod deletion for idle culling. Run the separate notebook/meter drivers for user
attribution. Live AppCluster runs remain NOT RUN until the fixture is available.
