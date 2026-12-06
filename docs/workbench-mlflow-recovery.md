# MLflow recovery evidence

This read-only driver compares one frozen public fixture in the original and
restored MLflow instances. It checks the tracking run (including metrics,
parameters and tags), exact numeric registry version/provenance and artifact
bytes through authenticated HTTPS APIs. It performs nine GET requests, zero writes,
and fails if any evidence differs or the complete command exceeds 60 seconds.
The source is read again after the restored instance; a changed source invalidates
the comparison. Keep the fixture frozen throughout: these sequential reads are not
a transactional snapshot and cannot detect a change reverted between reads.
Credentials and content never appear in its result.

This is a recovery **verification** step. The operator must first provision a
disposable organization AppCluster, a source and a distinct restored Cozystack
Postgres database and bucket, encrypted storage/KMS, and two isolated MLflow
origins with valid Keycloak access. Do not point both origins at one backend.
The driver cannot prove that two hostnames use distinct storage: retain the
Cozystack restore Job, database/bucket identities, backup timestamp, key version
and approved change receipt with the result. Platform RPO <=300 seconds and
RTO <=3600 seconds belong to the complete K18 disaster drill and are not inferred
from the duration of these reads.

1. Create a `workbench-e2e-*` experiment and finished run in the source. Record at
   least one public metric, parameter and tag. Use the default proxied artifact
   location (`mlflow-artifacts:/<experiment-id>/<run-id>/artifacts`). Generate the
   public artifact and log it under the exact name `workbench-e2e.txt`:

   ```sh
   python3 tests/e2e/workbench_mlflow_recovery.py --print-fixture > workbench-e2e.txt
   ```

2. Create one numeric version of a `workbench-e2e-*` registered model linked to
   that run, with a source and at least one tag. Wait for status READY. Freeze
   the experiment/model: further writes invalidate this comparison. No production
   Model or approval is created by this driver.
3. Through the approved operational procedure, take a consistent Postgres and
   artifact-bucket backup, restore to isolated storage and deploy the restored
   MLflow instance. Preserve the original artifact layout. Apply the same reviewed
   image/migration as the source. Confirm restored TLS and Keycloak policy and
   supply separate short-lived user token files for each origin (mode 0600).
4. Write a 0600 JSON configuration (replace fixture IDs with actual values):

   ```json
   {
     "fixture": "workbench-e2e-recovery",
     "source_url": "https://mlflow-source.example",
     "restored_url": "https://mlflow-restored.example",
     "source_token_file": "/private/source-token",
     "restored_token_file": "/private/restored-token",
     "model": "workbench-e2e-model",
     "version": "1",
     "run_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
     "artifact_path": "1/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/artifacts/workbench-e2e.txt",
     "ca_file": "/private/corporate-ca.pem"
   }
   ```

   `ca_file` is optional when system CA trust suffices. URLs must be distinct HTTPS
   origins without userinfo, query or path. Environment proxies and redirects are
   disabled. Config <=64 KiB, tokens <=8 KiB, metadata responses <=1 MiB; artifact
   bytes must exactly match the generated fixture. Run on a POSIX stand host:

   ```sh
   python3 tests/e2e/workbench_mlflow_recovery.py --config recovery.json
   ```

5. Attach the sanitized result to the actual backup/restore evidence. A pass proves
   this fixture's metadata and artifact equivalence at observation time. It does
   not prove backup provenance, all historical runs, source ACL enforcement,
   organization key destruction, migration rollback or general availability.
   Repeat after the approved database/S3 credential and KMS-key rotation; preserve
   rotation receipts separately. A failed comparison is never accepted as a
   successful negative test.

The in-repo unit tests cover changed metrics/params/source/version/run, missing
tracking data, artifact corruption, unsafe destinations, duplicate origins,
oversized/public files and deadline exhaustion. Live AppCluster backup/restore
and rotation runs remain not run until the fixture exists.

API references: [MLflow REST API](https://mlflow.org/docs/latest/api_reference/rest-api.html),
[MLflow 3.6.0 artifact transport](https://github.com/mlflow/mlflow/blob/v3.6.0/mlflow/store/artifact/http_artifact_repo.py).
