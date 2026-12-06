# MLflow approval evidence on the stand

Run this read-only driver twice around a real operator-managed approval. It checks
the existing MLflow version, scanned Model, ModelApproval and AEP ChangeRequest;
it does not create a candidate, submit or approve a request, or promote a model.
Use an organization named `workbench-e2e-*` and a Model named `workbench-e2e-*`.
The fixture must use public test weights, not customer data.

1. Register a numeric MLflow version with `cozyai.oci` pointing to signed immutable
   test weights and `cozyai.format` set to safetensors, GGUF or ONNX. Export with
   `workbench-model`, apply through GitOps and wait for scanner Ready, signature
   and AI-BOM evidence. Set any MLflow stage/approval tags desired for the negative
   test; these must not create ModelApproval authority.
2. Run phase `draft`: zero ModelApprovals for that Model and empty
   `status.approvedBy` are required even though scanning is complete.
3. Submit the exported `model-approve` payload through AEP. A separate human
   approves it; wait for AEP Applied and the catalog's valid ModelApproval.
4. Run phase `approved`: exactly one matching, unexpired approval is required.
   Its digest must equal the scanner digest, with remote code disabled, and its
   approver must differ from the requester. The driver reads the referenced AEP
   ChangeRequest and verifies operation, organization, tier, target, digest,
   Applied phase and the same human approval event within the receipt timeline.

Private configuration (`0600`), with a separate token file:

```json
{
  "organization": "workbench-e2e-bank",
  "tier": "nonprod",
  "endpoint": "https://mlflow.fixture.example",
  "token_file": "/secure/mlflow-user-token",
  "registered_model": "workbench-e2e-model",
  "version": "1",
  "model": "workbench-e2e-candidate",
  "phase": "draft",
  "requester": "developer-subject"
}
```

```sh
workbench-e2e mlflow --config /secure/mlflow-fixture.json \
  --kubeconfig /secure/auditor.kubeconfig --context fixture-auditor
```

The auditor needs GET Model, LIST ModelApproval only in the fixture tier namespace,
and GET the named ChangeRequest in `tenant-workbench-e2e-bank`. No Secret access or
write verb is needed. The MLflow user token needs registry read access. HTTPS uses
the process trust store (`SSL_CERT_FILE` for a private CA); redirects are rejected.
Requests are bounded to 15 seconds and the whole evidence check to 30 seconds.
Output includes only scenario, phase, boolean result, deadline and zero writes;
it never prints tokens, model names, approval identities or registry payloads.

Unit tests reject stale generation, substituted digests/provenance, self-approval,
expiration, missing signature/AI-BOM, executable-code scans, unapplied/wrong AEP
requests and future approval events. They use fake APIs and do not establish live
stand acceptance. This driver covers the approval evidence portion of J4; notebook
metering, MLflow backup/restore, request submission and model promotion remain
separate acceptance checks.
