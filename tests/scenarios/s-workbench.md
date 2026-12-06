# Workbench security release gates

| Gate | Required measurement | Current coverage |
|---|---|---|
| S1 identity | No shared model API key in notebooks; wrong issuer/audience/group rejected; user tokens never in logs | OIDC and HTTP boundary tests; live notebook credential refresh remains unverified |
| S3 content | off: 0 plaintext records; hashed: 0 recoverable content; encrypted-full: 0 plaintext and no decrypt without valid content-log-access; key destruction makes all saved copies unreadable | Not implemented for LibreChat/Langfuse; release blocked |
| S4 egress | 100 attempted connections to unlisted destinations: 0 successes; only declared DNS, IdP, gateway and data services work | Explicit JupyterHub/MLflow egress rendering; live NetworkPolicy tests required |
| K17 grounding | Unsupported answer, fabricated citation, malformed judge output and unavailable judge all rejected; minimum support score 90/100 | Strict generation/judge HTTP tests; `tests/e2e/workbench_grounding.py`: 100–1000 reviewed cases, ≥20 per category, 0 unsupported disclosures; representative stand corpus and live evidence still required |

No unit assertion substitutes for the S3 crypto-destruction or E5 history tests.
No chat or tracing component may be represented as bank-ready until those gates
pass against the actual shipped UI, APIs, backups and export routes.

## Parser isolation stage (S2/S4)

- `go test ./internal/workbench/parser`: 0 launches for wrong cluster/runtime,
  foreign claims, changed deny policy, extra policy or ServiceAccount credentials;
  0 accepted parser-supplied ACLs, wrong digests/attempts or stale ACLs.
- `python3 -m unittest discover -s images/workbench-parser -v`: 0 accepted unsafe
  file links/archives, digest mismatches or oversized/empty text outputs.
- CI `workbench-parser`: real Docling Unicode parsing under network=none,
  read-only root/no capabilities, <=120 s worker/180 s Job budget, 100 attempted
  outbound connections and 0 successes. Input <=16 MiB; output <=4 MiB.
- Stand still required: run the same fixture through Runner with the deployed
  AppCluster gVisor/Kata and CNI; 100 network probes to DNS, metadata, gateway and
  source services must all fail. Docker network=none is not CNI evidence.

The executable stand driver is `go run ./cmd/workbench-e2e --config ... --kubeconfig ...
--context ...`: 200 successful baseline connections (100 before/100 after), 100 denied sandbox
connections, successful public Unicode parse <=185 s, verified disposable
namespace cleanup <=60 s. Fixture validation is unit-tested; actual stand
execution remains required. See `docs/workbench-parser.md` for explicit scope.

Scoped-access unit/race gate: `go test -race ./internal/workbench/parser
./internal/workbench/ingestion` must accept zero foreign/recreated namespace UIDs,
foreign RBAC owners or admission-expanded grants. A failed post-grant namespace
read leaves zero new RoleBindings. Injecting an allow-egress policy during stage
Pod admission causes zero input exec calls; injecting it during result Pod
admission causes zero output exec calls. Revocation deletes no namespace data.
These fake-client checks do not replace live RBAC/admission/CNI acceptance.

Reservation/RBAC gate: two request slots per knowledge UID; a 600-second API-clock
expiry; acquisition and release bounded by 60 seconds each. Foreign request and
namespace incarnations receive zero grants. Cleanup removes the finalizer only
after confirmed namespace deletion. CI `workbench-rbac` runs real Kubernetes
SelfSubjectAccessReviews: six allowed operations, ten denied operations, denial
before grant and denial after revocation. No global namespace/Pod listing,
Secrets, Pod logs, network-policy mutation or RBAC mutation is granted.

Request-admission gate (same envtest job): nine malformed/out-of-scope CREATE
attempts must all return 403; worker UPDATE and finalizer removal and controller
identity substitution must return 403. A valid worker request and controller
allocation/finalization must succeed. Zero readiness before current type-check
status or active dry-run rejection; zero foreign policy/binding adoption; zero
admission removal while a request remains. CEL enforcement is real; envtest
supplies only controller-manager type-check status. These checks do not assert
that a worker StatefulSet or workload admission has been deployed.

Broker-session gate: one controller-created Pod per attempt, at most two request
slots, Pod deadline 300 seconds and 2 CPU/1 GiB limits. Real RBAC must deny worker
Pod create/update/patch/delete/list, Job create and exec into `stage`; only GET/exec
of `session` is allowed, and exec is denied after revocation. Replacing the Pod UID
or adding allow-egress after staging must produce zero parser/result exec calls.
Injected credentials, mounts, runtime/image changes, removed deadline and terminal
Pod state must be rejected. Direct provider-admin Job checks remain separate.

### S3/E5 Qdrant recovery data integrity

`tests/e2e/workbench_qdrant_recovery.py` reads a frozen public collection of **1–100**
points before/after independent restore: **100%** UUID/vector-coordinate/payload
agreement, **5/5** ACL indexes, **3** replicas, write consistency **2**, **0** writes,
**0** source changes, and a **60-second** process deadline. Expired ACL timestamps
must not be refreshed by restore. Missing backup/storage/RPO/RTO/key-rotation
receipts are not covered by this data comparison. Procedure and required fixture:
[Qdrant recovery](../../docs/workbench-qdrant-recovery.md).

### S3 Qdrant read-only API-key rotation

Run `tests/e2e/workbench_qdrant_rotation.py` during an approved GitOps rotation:
**3/3 distinct peer IDs**, old-key success/new-key denial baseline, then **2**
consecutive rounds with new-key success and old-key **401/403 on all 4 routes**
per peer, within **900 seconds**. Preserve **100%** fixture vectors/payload/ACL
and require complete healthy snapshots from at least **2 peers** in every sampled
round. At most **1 peer** may be restarting for **<60 s**; final rounds require
all **3 peers**. **0** mutations by the driver; **0** outage/TLS/5xx responses accepted as
revocation. Certificate/writer/encryption-key rotation is outside this drill.
[Procedure](../../docs/workbench-qdrant-rotation.md); live fixture NOT RUN.

### S3 Qdrant local readiness transport

Each peer's Pod readiness uses its own loopback HTTPS `/readyz` with the Pod DNS
SAN, a separate clientAuth identity and the reader key. Requests terminate within
**2 seconds**, probes run every **5 seconds**, and **1 failed probe** removes
readiness. A listening TCP port alone must never make the Pod ready. The automated
mTLS test rejects **9/9** negative cases (503, redirect, 401, wrong SAN, missing
client certificate, untrusted CA, missing key, canceled request, stalled response headers). Helm tests reject
an unpinned health image or a missing/reused server TLS Secret. On the AppCluster
fixture, keep Qdrant listening while making `/readyz` fail and verify the Pod leaves
Service EndpointSlices; restore readiness and verify recovery. Also check all
three `/cluster` peer IDs: this probe does not replace a quorum/failover drill.
Builder transport/chart tests run in CI; live EndpointSlice acceptance: NOT RUN.

Executable driver: `tests/e2e/workbench_qdrant_readiness.py` requires **3** distinct
Pod UIDs, exclusion within **30 s from observed NotReady**, then **2** consecutive
healthy observations within **300 s** after exclusion. Missing faults, stale
endpoints, replaced Pods and API outages cannot pass. See the
[readiness drill](../../docs/workbench-qdrant-readiness.md) for fault timing limits.

Qdrant snapshot placement: rendered StatefulSet must place both completed and
intermediate snapshots on the existing data PVC, with **0** disk-backed
`emptyDir` volumes and **0** child mounts overriding those paths. `/tmp` must be
memory-backed and bounded at **1 GiB**. `TestOrganizationChartSecurity` enforces
these properties. Live storage encryption and export/restore evidence remain
separate requirements; local snapshots do not satisfy independent backup.

S3 mTLS client retirement: `workbench_qdrant_tls_rotation.py` uses the same
**3-peer / 900 s / 2 final rounds / <60 s single restart** gate with an unchanged
API key. **0** HTTP auth failures or server trust errors count as client retirement;
old-client rejection must be an explicit TLS alert on all **4 routes**. All
certificates remain valid for **>=960 s** at startup. Real mTLS tests switch trust
and replace credential files after loading. [Protocol](../../docs/workbench-qdrant-tls-rotation.md).

S3 writer-key rotation: `workbench_qdrant_writer_rotation.py` requires unchanged
reader snapshots plus new-writer completed idempotent upsert and old-writer
**401/403 on 5 routes** (four reads and PUT), across **3 peers / 2 final rounds /
900 s**. At most one peer restart **<60 s**, max **1,200** PUT attempts, **0**
intended new/deleted points or ACL changes. Only `workbench_e2e_*` collections and
an existing public unit-basis proof point are accepted. A new read-only key,
reader denial, async-only acknowledgement or changed data cannot pass.
[Protocol](../../docs/workbench-qdrant-writer-rotation.md); live NOT RUN.

### S3 / J4 MLflow migration session and rollback

Run `tests/e2e/mlflow-migration/fixture.sh` under a 480-second deadline using the
hash-locked qualification environments. Active DDL PID must equal advisory-lock
PID; a competing session must acquire zero locks during DDL/autocommit. Forced
backend loss must prevent continuation on another connection, including explicit
invalidation/rollback. Unknown schema heads must perform zero initialization DDL.
Two concurrent initializers finish within 60 seconds. Tracking/registry fixtures
must match exactly after 3.17.2 → 3.18.0, retry, and restoration to a distinct database
read by 3.17.2; fresh initialization must accept real 3.18.0 writes. The schema
must advance from dc11669786a5 to f4a9b2c7d1e6. Synthetic DDL and fresh initialization
also exercise migration execution. Autocommit failure may retain committed DDL and
requires backup rollback. This does not qualify S3 restore, Cozystack/AppCluster,
RPO/RTO or future revisions. See the EN/RU MLflow migration procedure.

The migration and server must use distinct Secret names and distinct DB users on
the same explicit origin/database. Runtime privilege preflight must create zero
schema objects when a superuser or privileged membership is supplied. The
non-superuser migrator must initialize the schema successfully; the separate
runtime must read/write real tracking and registry data while CREATE TABLE is
rejected with SQLSTATE 42501. Server/proxy containers receive zero migration
Secret references. URI query overrides and missing/shared Secrets fail closed.

The same offline fixture rotates both database passwords. Each old password must
fail authentication twice, with successful new-password connections; network/TLS
errors cannot count as rejection. An established old session must remain usable
before explicit retirement, then disappear from pg_stat_activity within 10 seconds.
Migration retry and frozen tracking/registry readback must succeed using only new
credentials. All phases remain inside the 480-second fixture deadline. OpenBao,
GitOps rollout and artifact-key rotation require separate stand acceptance.

The full current MLflow HTTP server must read the seeded run/registry provenance
within 45 seconds using the DML role, then persist/read a public parameter in a new
fixture run. It receives zero schema-owner/admin credentials. Responses are <=1 MiB,
requests use a three-second socket timeout; server/worker process groups are retired on all exit paths.
This offline HTTP gate does not qualify ingress/SSO or artifact transfers.
The HTTP server process must run as UID/GID 1000 without supplementary groups;
its home and CA copy are private, and no PostgreSQL administrator files are supplied.
