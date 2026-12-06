# Isolated document parsing

The workbench parser is the untrusted file-processing stage of ingestion. It is
implemented independently of source credentials, source ACLs, embeddings and
Qdrant writes. S3 source ingestion, durable scheduling and source-progress probes are implemented.
Other source connectors remain unfinished; unsupported approvals fail closed.

The worker uses hash-locked Docling Slim 2.156.0 with PDF, DOCX, HTML and Markdown
backends. PDF uses Docling's native text pipeline: **no OCR, layout model or table
structure inference**. Image-only/empty documents fail closed rather than
pretending successful ingestion. No model weights or remote inference are used.
See [Docling offline configuration](https://docling-project.github.io/docling/faq/)
and the [pinned converter API](https://github.com/docling-project/docling/blob/v2.156.0/docling/document_converter.py).

## Controller-provisioned sessions

In broker mode, the controller creates one `session` Pod per attempt before
publishing the reservation. The worker receives only GET and exec for that Pod,
plus read-only isolation inspection. It cannot create, update, patch, delete or
list Pods, or create Jobs. Pod configuration comes entirely from the approved
provider template: digest-pinned image, gVisor/Kata, no credentials/network,
2 CPU/1 GiB memory and a 300-second Pod lifetime. Two reservation slots bound
concurrent attempts. The template digest is versioned to retire earlier grants.

The session's main process sleeps without producing document logs. The worker
stages input, invokes `/worker.py`, and reads output through private exec streams.
The parser retains its 120-second subprocess limit; the exec call is bounded by
180 seconds and the complete operation by 240 seconds. Each exec rechecks live
namespace/Pod identity, Pod specification and isolation. Pod UID replacement or
an additional egress policy between phases fails closed. Input is writable for
staging within this one sandbox, then verified against the expected digest by
the parser. Cleanup remains controller-owned through the reservation finalizer.

The direct Job path below is retained for trusted provider-admin tooling; it is
not the worker's broker-mode permission model. See [worker deployment](workbench-ingestion.md#controller-deployed-workers) for the controller's retained spool and probes.

## Trust boundary and limits

A trusted connector snapshots the source document and its effective permissions,
computes SHA-256, and stages exactly one file on an encrypted per-attempt input
PVC. `Runner.Prepare` creates a separate namespace, deny-all NetworkPolicy,
credential-free ServiceAccount and input/output PVCs in the organization's
AppCluster. It refuses ComputePlane/management fallback and requires a RuntimeClass
with a `runsc`, `kata` or `kata-*` handler. The provider must qualify the installed
sandbox runtime, encrypted StorageClass and NetworkPolicy-enforcing CNI.

After the staging pod has finished and released the input PVC, `Runner.Start`
verifies isolation and creates one immutable Job. A second NetworkPolicy is
rejected because Kubernetes policies are additive. There are no DNS allowances,
service links, tokens, Secret mounts, init containers or remote model fetches.
The job has a read-only root filesystem, dropped capabilities, nonroot UID/GID
65532, seccomp RuntimeDefault, 2 CPU/1 GiB memory limits and a 180-second deadline.
The worker enforces a 120-second process-group timeout. Operators must restrict
write access to these namespaces and prevent admission from injecting sidecars,
credentials or network policy. Kubernetes object checks do not prove CNI/runtime
isolation; the stand must test those actual controls.

Input is `/input/source.<format>`: one regular, non-symlink, non-hardlinked file,
1 byte–16 MiB, matching the trusted digest. DOCX preflight caps archives at 1024
members/64 MiB total expansion/16 MiB per member/100:1 expansion ratio and rejects
path traversal, duplicate names, encrypted members, symlinks and VBA payloads.
PDF conversion allows at most 200 pages. These conservative limits can reject
legitimate large/compressed documents; rejection does not broaden permissions.

Output `/output/result.json` contains only `schema: 1`, `attempt`, `input_sha256`
and `text` (up to 4 MiB UTF-8). Publication is atomic and cannot replace an existing
result. The worker emits only `{"parsed":true|false}`; child/native-library output
is suppressed, including exception details. Document paths/content/credentials
are never diagnostic output. Both PVCs need encryption and access controls;
parsed text is not inherently encrypted just because logs exclude it.

The trusted orchestrator must use `Runner.Result` after JobComplete, providing
fresh source ACLs independently of the result. Failed/incomplete jobs are rejected
before reading output. Unknown fields (including ACL fields), wrong attempt,
wrong digest, unsupported schema, oversized text, stale/future ACLs and trailing
JSON are rejected. The source timestamp is never renewed by parsing. The returned
`rag.Document` can be passed to `rag.Ingest`; no parser process gets an index key
or user token. Before indexing, the connector must revalidate current source
content/version and permissions; a digest correlation is not proof that an
untrusted parser's text is semantically correct.

Call `Runner.Cleanup` after consumption, failure or cancellation. It deletes only
the owned per-attempt namespace and its staging resources, using UID/resourceVersion
preconditions. Cleanup still works if the RuntimeClass has been removed. It does
not delete the organization namespace. Orchestration retry must use a new attempt
ID; it must not reuse a previous output claim. Automatic durable retries/cleanup
scheduling and tenant crypto-erasure are not supplied by this parser stage.

## Reviewable Kubernetes plans

`workbench-parser-plan` emits the same Kubernetes objects without contacting a
cluster. Supply a trusted JSON configuration:

```json
{
  "tenant": "tenant-bank-nonprod",
  "knowledgeUID": "actual-knowledge-base-uid",
  "attempt": "ingest-001",
  "image": "registry.example/parser@sha256:REPLACE_WITH_REVIEWED_DIGEST",
  "runtimeClass": "gvisor",
  "encryptedStorageClass": "organization-encrypted",
  "format": "md",
  "inputSHA256": "REPLACE_WITH_64_LOWERCASE_HEX_CHARACTERS"
}
```

Replace placeholders; invalid digests are rejected. Render preparation and Job
separately, inspect their `wbparse-*` namespace and apply **only to the approved
organization AppCluster**, never management:

```sh
workbench-parser-plan --config attempt.json --phase prepare > prepare.json
# Apply preparation, stage source.md, close/unmount the staging writer.
workbench-parser-plan --config attempt.json --phase run > run.json
```

The CLI only renders; it does not execute Runner's live drift checks. Automated
connectors must use Runner rather than applying an unverified saved run plan.
Keep preparation/cleanup privileges in the trusted orchestrator; never grant them
to the parser or ordinary chat user. Do not put source ACLs or credentials into
attempt JSON. An external caller cannot treat this utility as an upload API.

## Verification and distribution status

Local tests use only Python's standard library and fake Kubernetes clients.
CI builds `Dockerfile.workbench-parser` and runs real Docling with Docker
`--network=none`, read-only root, no capabilities and bounded memory/CPU/PIDs.
It checks Unicode extraction, digest mismatch, output immutability, log exclusion
and 100 connection attempts with zero successes. This demonstrates container
isolation, **not** the stand's Kubernetes CNI or gVisor/Kata runtime.

The Python lock contains exact versions/hashes and no OCR/model dependencies.
Update it with the command in its header. The parser image is not automatically
published by the release matrix: full image SBOM/file-level license qualification
and both architecture/runtime tests are still required. In particular, newer
NumPy metadata declares bundled CC0 material alongside software licenses; that
must be reconciled with the distribution's OSI-only rule before release. Do not
infer an approved dependency inventory from a successful image build.

### AppCluster stand driver

`tests/e2e/workbench_parser.go` exercises the actual CNI and sandbox runtime:

```sh
GOFLAGS=-p=2 nice -n 10 go run ./cmd/workbench-e2e --fixture-digest
GOFLAGS=-p=2 nice -n 10 go run ./cmd/workbench-e2e \
  --kubeconfig /secure/management.kubeconfig --context approved-management \
  --config /secure/parser-stand.json
```

The fixture JSON contains `parser` (the Config above, with the printed fixture
digest, `format: md`, a new attempt ID, and a tenant whose name starts with
`tenant-workbench-e2e-`) and `targets`: 1–8 explicit `{ "ip": "...", "port": 443 }`
objects. Choose approved, reachable gateway/source/DNS TCP targets; no URL,
loopback, multicast or unspecified address is accepted. Only the embedded public
English/Russian/Kazakh fixture is staged. The driver resolves the organization's
AppCluster kubeconfig from management and refuses to adopt an existing attempt.

It temporarily permits only a public baseline probe to connect to those targets
and requires **100 successful connections before and 100 after the denial window** from the exact parser image/runtime.
It removes that exception and requires **100 denied connections** from a new
sandbox pod. It then stages the public Markdown file, runs the real parser Job,
verifies Unicode/correlation metadata without printing content, and deletes the
namespace. Successful output requires verified namespace deletion within 60 s;
parser Job completion is limited to 185 s including termination allowance.
Failures perform best-effort owned-namespace cleanup and exit nonzero. Permission
to run this fixture must be supplied explicitly; no default stand or customer
namespace is selected. This driver has not been run against the stand yet.

### Scoped staging access

`parser.AccessGrant` is the trusted provisioner's RBAC primitive. It validates the
API UID and live ownership/isolation of an already prepared private namespace,
then creates a Role and RoleBinding there for one configured organization worker
service account. Existing foreign or changed RBAC is rejected. Admission-mutated
permissions/subjects are compared against an untouched desired plan. Failed
post-grant verification rolls back the exact binding UID/resourceVersion, with a
separate five-second cleanup context. Revocation retains namespace data.

The direct-mode Role permits creation of parser Jobs/transfer Pods, reads of the `parse` Job,
get/delete/exec of `stage` and `result`, and reads of the prepared PVCs, parser
service account and NetworkPolicies. It grants no Secret, RBAC, namespace,
Pod-log, Pod-list, policy-write or cluster-wide access. The Runner can reuse fully
prepared isolation without create permission on those existing resources.

The provisioner now runs through KnowledgeReconciler using its existing trusted
AppCluster connection. Request admission, worker deployment and runtime health are
wired; durable source-progress verification remains required. Do not replace these boundaries with cluster-wide worker
Pod/exec permissions.

Input and output exec transfers now validate live isolation both before creating
the transfer Pod and immediately before streaming bytes. An additive egress policy
introduced while admitting the Pod therefore prevents the transfer. These checks
complement enforced network policy; they do not make concurrent administrator
policy changes atomic with a stream already in progress.

### Controller-owned Lease reservations

With `parserBroker: true`, ingestion requests one of two fixed Lease slots in the
organization namespace. Requests contain only an attempt UUID, a digest of the
provider parser template and a fixed 600-second lifetime. Document format, content
fingerprint, source path, content and credentials do not enter the Lease. The
controller derives the namespace, image, storage and worker service account from
provider configuration. Creation time comes from the Kubernetes API, not a client
clock. A new request incarnation cannot adopt an old namespace.

The controller adds a finalizer before provisioning, validates gVisor/Kata and
isolation, creates the staging grant, and separately grants GET of exactly that
namespace and configured RuntimeClass through resource-name-restricted RBAC. It
then publishes the namespace API UID. The worker verifies request/namespace UIDs
and cleanup protection before using the allocation. It cannot provision namespaces
or RBAC. The controller polls enabled ingestion every five seconds. Reservation
acquisition and release each have a 60-second ceiling.

Deleting, expiring or withdrawing a request revokes both grants, deletes only the
owned namespace with UID/resourceVersion preconditions, and removes the Lease
finalizer only after a subsequent API read confirms namespace absence. API errors,
foreign ownership and namespace recreation fail closed. Template changes and
knowledge suspension/deletion/provider withdrawal initiate cleanup. Provider
configuration is not needed to finish an already owned cleanup. The worker's
namespace-listing reaper is disabled in broker mode; controller expiry handles
abandoned reservations after ten minutes (attempt leases last five minutes).

Unit tests cover the full reservation/staging/result/cleanup path, expiry,
configuration withdrawal, foreign namespace rejection, slot reuse and cancellation.
`COZYAI_WORKBENCH_ENVTEST=1 go test -run TestParserAccessEnvtest -v
./internal/workbench/parser` checks real Kubernetes authorization before grants,
after grants and after revocation. Run it only in CI or the authorized builder
pod. This test does not exercise CNI, gVisor/Kata execution or namespace-controller
cleanup; the live stand driver remains required for those boundaries.

Request admission is now installed by the controller before processing reservations.
A fail-closed ValidatingAdmissionPolicy/Binding limits CREATE to the exact worker
principal and its two slots. UPDATE requires the controller principal obtained
from an AppCluster SelfSubjectReview; request spec, labels and provider-template
annotation remain immutable even for that controller. Only the cleanup finalizer
and allocated namespace UID may change. Extra metadata, owner references and
Lease payload fields are rejected. DELETE still requires RBAC and cannot bypass
controller-owned finalization. Rejections explicitly use HTTP 403.

The guard waits for the current policy generation's type-check status without
warnings, then verifies active enforcement using a dry-run controller CREATE.
Neither binding persistence nor elapsed time is treated as proof of activation.
Foreign admission objects are not adopted. Withdrawal/deletion preserves admission
until both request slots are empty, then removes the owned binding and policy with
UID/resourceVersion preconditions. The AppCluster must provide the stable v1
admission API and current Lease schema (tested with Kubernetes 1.35).

The real API-server test also exercises valid create/update/delete, nine rejected
request variations, worker update/finalizer rejection and controller identity
immutability. Envtest has no kube-controller-manager: type-check **status** is
supplied by the fixture, while CEL compilation, admission enforcement, dry-run
activation and authorization are real. Worker deployment, base Lease RBAC and retained spool/health integration are
provided by KnowledgeReconciler. Broker-mode workers have no workload-write permissions.

### NumPy distribution exclusion

The image build verifies NumPy 2.5.5 and removes only
`numpy/_core/tests/data/umath-validation-set-exp.csv` (CC0 test data), requiring
SHA-256 `ad401621bbf278a87dacf7e9da7d19abb00aabf9ef1e981b8332e3025961b1e9`.
Version/hash drift or a non-regular file fails the build. Runtime files and all
license notices are retained; `/usr/share/cozyai/numpy-distribution.json` records
the exclusion. NumPy's own full test-data suite is not part of this runtime image.

Upstream source review: NumPy v2.5.5 pins Highway
`ee36c837129310be19c17c9108c6dc3f6ae06942`. Its CC0 `random-inl.h` is referenced by
`hwy/contrib/random/random_test.cc`; NumPy's Meson runtime source list does not
include that test. Splitmix64 references are benchmark/test-data generators.
These findings and the dataset exclusion narrow the license review; they do not
assert completed qualification of all wheels, compiled objects or the final
image/SBOM. Automatic parser publication remains disabled pending that review.
