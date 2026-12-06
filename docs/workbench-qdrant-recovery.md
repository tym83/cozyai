# Qdrant restored-data evidence

`tests/e2e/workbench_qdrant_recovery.py` compares a frozen public fixture collection
with an independently restored collection. It performs nine read operations:
collection configuration, exact count and complete scroll on the source, restore,
and source again. Scroll/count use `consistency=all`; the API key must be read-only.
The driver does not create snapshots, restore data, rotate keys or modify ACLs.

Provision an isolated `workbench-e2e-*` knowledge base containing 1–100 points
whose text is exactly the output of `--print-fixture`. Freeze ingestion before
backup and keep it frozen during comparison. Preserve the collection name, point
UUIDs, vectors and payloads. Restore into distinct storage and a distinct HTTPS
origin with the same three-replica/two-write-consistency collection configuration
and all five ACL payload indexes. Require green collection status before testing.
Supply separate mTLS certificates/private keys and read-only API keys for each
side; do not reuse a production collection. Example private configuration:

```json
{
  "fixture": "workbench-e2e-qdrant-recovery",
  "tenant": "tenant-fixture",
  "knowledge_base": "workbench-e2e-recovery",
  "collection": "kb_fixture_uid",
  "points": 1,
  "dimensions": 2,
  "source_url": "https://qdrant-source.example",
  "restored_url": "https://qdrant-restored.example",
  "source_key_file": "/secure/source-api-key",
  "restored_key_file": "/secure/restored-api-key",
  "source_cert_file": "/secure/source.crt",
  "source_client_key_file": "/secure/source.key",
  "restored_cert_file": "/secure/restored.crt",
  "restored_client_key_file": "/secure/restored.key",
  "ca_file": "/secure/ca.crt"
}
```

Set the actual dimensions and exact point count; the small example is not a model
configuration. Config/API-key/private-key files must be private regular files.
Run inside the stand's controlled network on Linux/macOS Python:

```sh
python3 tests/e2e/workbench_qdrant_recovery.py --config /secure/recovery.json
```

Gate: 100% point IDs, vector coordinates in their original order, full ACL/text
payloads and collection parameters agree; zero missing ACL indexes, duplicates,
unexpected pages or source changes. The receipt contains counts/timing only.
The process deadline is 60 seconds; each request is bounded to 15 seconds/8 MiB.
Redirects and environment proxies are disabled. Error output contains no bodies,
URLs, IDs, keys or payloads. Larger recovery exercises need separate tooling.

This receipt does not prove independent backing storage, backup provenance,
RPO/RTO or successful key rotation: attach the actual snapshot/export/restore Jobs,
object version/checksum, encrypted bucket/key and storage identity receipts.
Restored ACL timestamps must remain unchanged, including expired ones. Restore
never grants a fresh lease; run E5 outage/revocation tests and resume current
source synchronization before authorizing retrieval. Live acceptance is NOT RUN
without the AppCluster/source/restore fixture.

Snapshot files and intermediate snapshot data are stored under
`/qdrant/storage/snapshots` and `/qdrant/storage/snapshots_temp` on the existing
organization data PVC; `/tmp` uses a bounded memory-backed volume. The configured
StorageClass must actually provide the required encryption; its name alone is
not evidence. Size the PVC for live data plus concurrent snapshots and temporary
copies, monitor free capacity, and remove local snapshots only after independently
verifying the exported backup. These local files share the data volume's failure
domain and are not an independent backup. On upgrade, export any snapshots from
the old ephemeral `/qdrant/snapshots` mount before rolling Pods: they are not migrated.
See [upstream snapshot paths](https://qdrant.tech/documentation/operations/snapshots/).
