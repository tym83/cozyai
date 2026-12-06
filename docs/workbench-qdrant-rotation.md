# Qdrant read-only API-key rotation

`tests/e2e/workbench_qdrant_rotation.py` observes a real provider-approved GitOps
rotation on a disposable three-peer organization fixture. It never changes
Secrets, workloads or Qdrant. It tests API keys only: certificate/CA rotation,
writer credentials and storage/OpenBao encryption-key rotation are separate drills.

Prepare the frozen public collection described in
[Qdrant recovery](workbench-qdrant-recovery.md). Keep source synchronization paused
for the comparison; timestamps must not change. Supply three fixed peer HTTPS
origins (headless Pod DNS with valid server SANs), not a load-balanced Service.
The driver checks three distinct persistent `peer_id` values and identical cluster
membership, configuration, point count, vectors and full public-fixture ACL/text.
Keep the mTLS identity and trust bundle stable throughout this API-key drill.

Create a private JSON config, changing all fixture-specific values:

```json
{
  "fixture": "workbench-e2e-key-rotation",
  "tenant": "tenant-fixture",
  "knowledge_base": "workbench-e2e-kb",
  "collection": "kb_fixture_uid",
  "dimensions": 2,
  "points": 1,
  "peers": [
    "https://qdrant-0.qdrant-headless.tenant-fixture.svc:6333",
    "https://qdrant-1.qdrant-headless.tenant-fixture.svc:6333",
    "https://qdrant-2.qdrant-headless.tenant-fixture.svc:6333"
  ],
  "old_key_file": "/secure/old-read-only-key",
  "new_key_file": "/secure/new-read-only-key",
  "cert_file": "/secure/client.crt",
  "client_key_file": "/secure/client.key",
  "ca_file": "/secure/ca.crt"
}
```

Config/API-key/private-key files require private permissions and bounded regular
files. Keys must differ. Key bytes and TLS configuration are loaded once; changing
the projected files cannot substitute a different retired identity during proof.
Run on a controlled POSIX stand host with direct access to the fixture peers:

```sh
python3 tests/e2e/workbench_qdrant_rotation.py --config /secure/rotation.json
```

Wait for the flushed `baseline_verified` JSON line. It proves the old key reads
all peers while the new key is denied on all four tested routes. Only then perform
the approved GitOps change:

1. Provision a **new, versioned** organization Secret through the approved secret
   manager. Keep `api-key` (writer) unchanged and replace `read-only-api-key` with
   the prepared new value. Never commit plaintext credentials to Git.
2. Change `qdrant.apiKeySecret` in the organization chart to that Secret's new name.
   This changes the StatefulSet pod template and triggers the rolling update.
   Updating the old Secret in place is insufficient: these keys are env variables,
   not hot-reloaded files. Do not force-delete peers or modify retained data PVCs.
3. Update the provider `KnowledgeRuntime.readKeySecret` to the corresponding
   versioned reader Secret. Its `read-only-api-key` is projected into retrieval
   env; the provider configuration revision triggers the retrieval rollout.
   Writer ingestion remains on its unchanged, separate writer credential.
4. Observe rollout/quorum readiness and the driver's two final complete rounds.
   Retain Flux/Helm revision, Pod UIDs, Secret-version identifiers and approval
   receipts separately. Remove superseded Secret objects only after consumers
   have migrated and the approved rollback window has closed.

Gate: **900 seconds** for the whole process; **3/3** distinct peers retain the
frozen data; new key succeeds and old key gets **401/403 on all four routes**
(`/cluster`, collection info, exact count, full scroll) in **two consecutive rounds**.
Partial denials never pass the final gate. During a rolling update at least **two
peers** must produce complete healthy snapshots in every sampled round. One peer
may be restarting for **less than 60 seconds** from its first unavailable
observation; recovery is checked against the original identity/data. Connection
refusal/reset, request timeout and HTTP 503 are classified as unavailable, never
as revoked credentials. Two unavailable peers, a 60-second restart, both keys
explicitly denied, TLS trust errors, 404, 429 and other 5xx fail. All three peers
must satisfy the final two rounds; an outage cannot complete rotation.
Each request is limited to 15 seconds
and 8 MiB, proxies/redirects are disabled, polls pause five seconds between rounds.
Receipts contain counts/timing only; no keys, topology, point IDs or payloads.
This is sampled availability evidence, not a proof of zero downtime between probes.

Live execution remains NOT RUN without the authorized AppCluster fixture. A
successful result neither proves CA revocation nor encryption-key destruction,
backup rotation, continuous service availability or restoration provenance.
