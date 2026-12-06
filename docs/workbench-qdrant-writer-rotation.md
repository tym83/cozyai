# Qdrant writer-key rotation

`tests/e2e/workbench_qdrant_writer_rotation.py` tests writer authorization with
**real PUT requests**, plus unchanged reader access. Use only an approved,
disposable collection named `workbench_e2e_*`; never run it on production data.
It repeats an identical upsert of one existing public fixture point, retaining
its vector, payload, ACL groups and original ACL-check timestamp. It does not
create/delete collections or intentionally add/remove points. Freeze all other
ingestion and fixture mutations until comparison finishes.

Use the [reader rotation configuration](workbench-qdrant-rotation.md), with
`old_key_file`/`new_key_file` holding writer keys. Add `reader_key_file` for the
unchanged reader key and `proof_point_id` for a canonical UUID already present in
the frozen fixture. All three keys must differ. The fixture remains bounded at
1–100 points; every point must carry the exact public recovery-fixture text and
valid fixture ACL/payload. The proof point's vector must be exactly `[1, 0, ...]`
with the configured dimensions, so repeated Cosine normalization cannot introduce
floating-point drift. Other points may retain their existing validated vectors.

```sh
python3 tests/e2e/workbench_qdrant_writer_rotation.py --config /secure/writer-rotation.json
```

The driver validates a complete reader snapshot before each writer check. It
then checks all four read routes with the writer credential and submits the
identical proof point to `PUT /collections/<fixture>/points?wait=true&ordering=strong`.
Only HTTP 200 / `status=ok` / `result.status=completed` with a nonnegative integer
operation ID proves write authorization. An asynchronous acknowledgement is
insufficient. See [Qdrant upsert semantics](https://api.qdrant.tech/api-reference/points/upsert-points).

After baseline verifies the old writer works and the new writer is denied, apply
the approved GitOps change: create a new versioned organization Secret with the
new `api-key` and unchanged `read-only-api-key`, update `qdrant.apiKeySecret`, and
update the separate provider `KnowledgeRuntime.writeKeySecret` for ingestion.
Keep `readKeySecret` and TLS identities unchanged. Observe the chart/worker
rollouts and keep ingestion paused for this frozen-data drill. Resume only after
the final successful receipt and configuration convergence. Retain Secret-version,
Flux/Helm, Pod/worker revision and approval evidence; remove obsolete Secret
objects only under the approved retention/rollback policy.

Gate: 900 seconds, at least two healthy matching peers per sampled round, at most
one peer restarting for less than 60 seconds, then two complete rounds on all
three peers. The new writer must read and complete the PUT; the old writer must
receive explicit 401/403 on all four reads **and the PUT**. The frozen reader must
keep reading matching data. A reader-only new credential cannot pass; reader
denial or ACL/data/identity drift stops before further proof writes. Transport
outage/503 never proves revocation. The driver caps write attempts at 1,200 and
reports attempted and positively completed writes separately, including ambiguous
transport outcomes in the attempt count. It emits no keys, point IDs or payload.

This is a bounded synthetic authorization drill, not production write-availability,
crash-durability, snapshot/restore, TLS or KMS-key evidence. It does not exercise
ordinary ingestion workers, refresh ACL timestamps or prove the reader cannot
write. Live AppCluster execution remains NOT RUN until its fixture is available.
