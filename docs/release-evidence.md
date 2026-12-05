# Release evidence and supply-chain verification

`images.yml` builds standard and `-fips` variants, signs immutable OCI subjects,
and delegates provenance generation to the separate SLSA container generator
workflow. BuildKit provenance is supplementary; it is not the L3 mechanism.
Hosted ephemeral builders and a separately signed generator provide the build
isolation/provenance mechanisms. Repository access controls, reviewed workflows,
protected tags and verifier policy are still required for a SLSA L3 assessment.
See the [generator security boundary](https://github.com/slsa-framework/slsa-github-generator).

Each image produces CycloneDX and SPDX JSON, vulnerability scan results and
OpenVEX. Scanner findings are `under_investigation`; automation never declares
them `not_affected`. When a scan has no findings, its `.vex.json` records an
explicit `cozyai.vex-disposition/v1` `no_findings` disposition, signed as a custom
attestation. It is not an OpenVEX document or a blanket immunity claim:
[OpenVEX requires a nonempty statement list](https://github.com/openvex/spec/blob/main/openvex_json_schema.json).
The release validator rejects missing findings or a clean disposition paired
with a nonempty scan. Critical findings block release. The SBOM is also the component/license
inventory for third-party risk review; license acceptability requires the bank's
policy. Export models, manifests, chart values, usage data and object-storage
content in the bank's documented exit procedure; image evidence alone is not an
exit plan.

## Evidence pack

The signed pack includes `artifacts/deployment/platform-{standard,fips}.values.json`
and `meter-agent-{standard,fips}.values.json`, generated from the verified OCI
subjects. JSON is accepted as Helm values. Use these overlays for a bank release:
chart defaults are development pins and do not select the release's FIPS images.
The platform overlay also pins downloader, backend proxy and guardrails images;
Python engines retain standard images in the FIPS profile. `runtime-images.json`
contains all 27 immutable references, including training runtimes and standalone
CLIs. The validator rejects any overlay that differs from verified subjects.
`tests/e2e/release-values.sh` lints and renders all four profiles; the archive
also contains the rendered manifests and `render-validation.json` with their
SHA-256 hashes and image-reference counts. These are installation render checks,
not evidence of a live deployment using bank credentials.

After verifying and extracting the archive, render/install with the bank's
configuration and the chosen release overlay, for example:

```sh
helm template cozyai charts/cozyai-platform -f bank-values.yaml \
  -f artifacts/deployment/platform-fips.values.json
helm template meter charts/cozyai-meter-agent -f bank-meter-values.yaml \
  -f artifacts/deployment/meter-agent-fips.values.json
```

The overlays only select platform images; they do not provision bank credentials,
internal ingress, proxy endpoints, third-party engines or training jobs. Private
mirrors must preserve OCI digests and carry the signatures/attestations; override
repository locations consistently for nested runtime references too.

Create a run directory from executable scenario outputs, with `run.json`:

```json
{
  "schema": "cozyai.evidence/v1",
  "commit": "0123456789012345678901234567890123456789",
  "runID": "github-run-id-attempt",
  "environment": "bank-acceptance-cluster",
  "startedAt": "2026-12-02T12:00:00Z",
  "scenarios": [
    {"id":"K5","status":"passed","artifacts":["supply-chain.json"]},
    {"id":"K8","status":"passed","artifacts":["network-probe.json"]},
    {"id":"K9","status":"passed","artifacts":["fips-tests.jsonl","cis.json"]},
    {"id":"K20","status":"passed","artifacts":["evidence-tests.log"]}
  ]
}
```

This is a schema example, not a completed run. A scenario runner must write the
manifest only after its checks pass. Additional scenarios are accepted with
`requirement` and `mechanism` fields, and all their referenced outputs are
included. Missing, duplicate, failed or skipped scenarios fail packaging.
Paths must be relative regular files within the run directory; symlinks,
traversal, empty files and artifacts over 128 MiB are refused. Do not supply
unredacted Secrets, credentials, request payloads or raw namespace dumps.

```sh
make evidence RUN_DIR=artifacts/bank-run EVIDENCE_OUTPUT=dist/evidence.tar.gz
# For an offline bank signing key/KMS URI:
make evidence RUN_DIR=artifacts/bank-run EVIDENCE_OUTPUT=dist/evidence.tar.gz COSIGN_KEY=awskms:///key-id COSIGN_OFFLINE=1
cosign verify-blob --bundle dist/evidence.tar.gz.sigstore.json \
  --certificate-identity 'https://github.com/tym83/cozyai/.github/workflows/images.yml@refs/tags/vVERSION' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com dist/evidence.tar.gz
```

The archive includes the source/run identity, generated control matrix, STRIDE
model, all referenced artifacts and a sorted SHA256SUMS manifest. Tar metadata
and gzip timestamps are deterministic. The detached Sigstore bundle signs the
entire compressed archive. Verification must pin issuer and exact workflow/tag
identity, or the approved bank public key; accepting any valid signature is
insufficient. A failed signing command leaves an unsigned local tarball but
returns failure: do not publish that file. Output is exclusively created to
prevent overwriting previously reviewed evidence.

A signature authenticates the producer and bytes. It does not independently
prove the truth of supplied scenario results. Protect the e2e runner, require
its commit to match the release, retain original CI artifacts and reject runs
with missing environmental prerequisites. K20 tests cover deterministic
packaging and rejection paths; downstream bank verification remains mandatory.
