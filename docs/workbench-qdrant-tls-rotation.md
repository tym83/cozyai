# Qdrant mTLS client-identity retirement

`tests/e2e/workbench_qdrant_tls_rotation.py` observes an approved trust/credential
rotation on a disposable three-peer fixture. It does not issue certificates,
change Secrets, restart Pods or alter data. It reuses the frozen public fixture
and four read operations from the [reader-key rotation drill](workbench-qdrant-rotation.md).
Keep the API key unchanged. Supply distinct old/new client certificate chains,
each including the root, their private keys, and an approved server-trust bundle
that covers both transition phases. Every certificate must already be valid and
remain valid for at least 960 seconds; expiry cannot stand in for revocation.

Use the same fixture/tenant/knowledge_base/collection/dimensions/points/peers
fields as the reader-key drill. Replace its credential fields with:

```json
{
  "api_key_file": "/secure/unchanged-reader-key",
  "ca_file": "/secure/server-trust-overlap.pem",
  "old_cert_file": "/secure/old-client-chain.pem",
  "old_client_key_file": "/secure/old-client.key",
  "new_cert_file": "/secure/new-client-chain.pem",
  "new_client_key_file": "/secure/new-client.key"
}
```

All configuration/credential files must be private bounded regular files. Client
chains and keys are loaded through private Linux memfd descriptors, which are
closed after OpenSSL parses them; private keys are never copied to a disk-backed
temporary directory. Key, certificate and server-trust bytes stay frozen
for the run; replacing projected files cannot change which identity is tested.
Use Python 3.13/OpenSSL on a controlled Linux stand host with memfd and procfs:

```sh
LC_ALL=C python3 tests/e2e/workbench_qdrant_tls_rotation.py --config /secure/tls-rotation.json
```

The baseline must read all three peers with the old client while the new client
gets explicit TLS client-certificate rejection on every operation. After the
flushed baseline receipt, perform the approved GitOps rotation: introduce trust
overlap, replace server/peer and ingestion/retrieval/health client credentials,
then retire the old client trust. Update versioned Secret references and roll
one peer at a time when required by the deployed Qdrant TLS reload behavior.
Do not remove old trust until all consumers and peer identities have moved.
Keep the headless DNS SANs, current data PVCs and cluster identities intact.
Record Secret versions, issuer/certificate identifiers, Flux/Helm revisions,
restart/handshake evidence and approval receipts outside the driver's output.

Gate: total 900 seconds, at least two healthy matching peers per sampled round,
at most one restarting peer for less than 60 seconds, followed by two complete
rounds on all three peers with the new client reading unchanged data and the old
client receiving explicit TLS rejection on all four routes. HTTP 401/403 is an
API-key failure and cannot prove certificate retirement. Local server trust/SAN
verification failures, expired/not-yet-valid certificates and unexpected errors
fail. Recognized transport outages/503 remain unavailable states; they never
count as TLS rejection. Output contains counts/timing only.

This proves retirement of the tested client identity and preserved fixture reads,
not all CA-issued identities, CRL/OCSP behavior, destruction of private keys,
server certificate revocation, storage-key rotation or continuous service
availability. A same-CA leaf renewal that leaves both clients authorized cannot
pass this retirement gate. Test other clients and peer handshakes separately.
The real local mTLS unit fixture verifies both directions of trust handover,
API-key separation, strict server trust and frozen projected files; live
AppCluster rotation remains NOT RUN until an authorized fixture exists.
