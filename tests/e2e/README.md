# Stand acceptance tests

```sh
make e2e-local          # helper unit tests, no stand access
make e2e GROUP=B        # explicit stand run; omit GROUP to attempt every scenario
```

Only `~/workshop.txt`, context `admin@workshop`, and namespaces `cozy-ai`,
`tenant-aiprov`, `tenant-aicust1`, `tenant-aicust2` are accepted by the management
helper. ComputePlane operations go through `stand/cp-kubectl.sh aicust1|aicust2`.
Never run load/chaos processes on the laptop. The test catalog preserves the
thresholds from DESIGN §12; G6/G7 come from §3.7.

Every stand attempt writes private JSON results and `SUMMARY.md` under
`out/<UTC run>/`. `pass`, `fail`, `blocked`, `unimplemented` and `partial` are
distinct. A stand run with anything other than `pass` exits nonzero, even when
Go reports a prerequisite as SKIP. Without `COZYAI_E2E=1`, tests make no stand
requests. Helpers do not retain raw HTTP bodies, kubeconfigs or credentials.

All 39 scenario IDs have registered drivers. Registration does not imply a
successful stand run: missing deployments, missing audit evidence, product
failures and unavailable external integration evidence remain visible failures
or blocked/partial results. Model fixtures are reconciled by Flux from
`fixtures/`; lock files pin Hugging Face revisions, CPU vLLM and worker images.
Only repository metadata is resolved on the laptop; weights download in-cluster.

R creates dedicated ServiceAccounts in both customer namespaces and binds the
product's existing roles. Tokens remain in memory. Its 1120 cells perform real
CRUD, Secret reads, exec and HTTP billing probes, including positive controls.
The provider billing identity is a provider ServiceAccount authenticated by
TokenReview. No replacement tenant RBAC allow-list is installed.

B1 creates ServerlessEndpoint objects and waits for controller-issued identities
and credentials. Pinned RunPod SDK workers (2.2.1, 2.3.0, 2.4.1) execute in the
customer ComputePlane and use public HTTPS. No manual SDK configuration is needed.
A2/J3 use the OpenAI Go SDK. A3/A6/A9/B6 launch bounded load Jobs; D2 runs its
outage/clock/node coordinator as a Job against a disposable ComputePlane worker.
D2 refuses to disrupt anything without independent API audit evidence. D3 uses
API-server audit and kubelet evidence, never the meter's own lifecycle table as
its expected baseline. Missing audit coverage cannot pass reconciliation.

G6 deletes only its disposable customer ComputePlane namespace. D9 compares
report, CloudEvents and export totals, but actual AEP journal receipt additionally
requires an authorized journal source. The task's namespace allowlist does not
include AEP tenants. No external receipt is inferred from successful export.

Tests create temporary CRs and credentials and register cleanup. Billing scenarios
snapshot and restore customer policy and balance; chaos additionally restores
meter replicas and removes its dedicated node pool. Run serially on the dedicated
acceptance tenants. Inspect each run's evidence and cleanup errors before reruns.

C2 uses a digest-pinned CPU JupyterLab image built in GitHub Actions. It requests
one simulated GPU and exercises the real HTTPS notebook, SSH and browser terminal
paths without the stock CUDA image's disk footprint. J1 still selects the product
catalog's Jupyter template. D2 alone opts its coordinator Pod into the stand's
existing `policy.cozystack.io/allow-to-apiserver` egress policy; its API permissions
remain restricted by dedicated temporary ServiceAccounts and object-scoped roles.

The two public CPU model fixtures keep one replica for compatibility, accounting
and rate-limit probes. A3 creates its own zero-replica endpoint to measure cold
activation. A4 warms its disposable endpoint before starting the stream, then
sets its minimum to zero while streaming. A9 waits for both weighted revisions
to be Ready before measuring routing percentages and rollback errors.
