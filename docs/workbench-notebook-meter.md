# Notebook per-user metering evidence

Run `tests/e2e/workbench_notebook.py --model workbench-e2e-model` inside each of
two disposable notebook servers belonging to different Keycloak subjects in the
same `tenant-workbench-e2e-*` tenant. The default is 100 successful calls per user,
one before the initial token expires and 99 after renewal, all within 900 seconds.
Use an approved public fixture model. Allow time for the 99 later calls when
choosing the fixture token lifetime (30–840 seconds remaining at start). A failure
never reduces the required call count. `--calls 2` tests renewal only.

Save each JSON receipt in a private regular file (mode 0600). Receipts contain
subject hashes, tenant/model, request IDs and token totals, but no bearer token or
model response. Obtain the actual persisted token export from the meter using an
authorized billing operator and a dedicated fixture export consumer:
`GET /v1/usage/export?consumer=<fixture-consumer>&stream=tokens&limit=1000`.
The meter deliberately excludes rows younger than 60 seconds. Follow the existing
meter export/ack contract to collect non-overlapping pages until all 200 IDs are
present. Preserve original pages as provenance; for multiple pages combine their
`events` arrays without filtering, rewriting attribution or deduplicating records.
Protect exports as private files because they contain user identifiers.

```sh
python3 tests/e2e/workbench_notebook_meter.py \
  --receipt /secure/alice-notebook.json --receipt /secure/bob-notebook.json \
  --export /secure/meter-export.json
```

The driver reads files only and does not advance export watermarks. It requires
100 distinct requests per receipt, two different subject hashes, one tenant/model,
and exactly one matching meter CloudEvent for each request. It checks the actual
user hash, tenant, model, route, successful status, non-estimated/non-uncertain
usage and exact input-plus-output token total. Missing or duplicate evidence,
identity mismatch and reduced call counts fail. Unrelated events are ignored.
The result contains input-file SHA-256 values and aggregate measurements, never
raw subjects, bearer tokens or event payloads. Files are bounded: 256 KiB per
receipt and 8 MiB / 10,000 events per export.

A pass proves consistency of the supplied evidence, not its external authenticity.
Retain the authenticated export acquisition record and original pages. It does
not prove GPU placement, idle culling, token pricing or ledger settlement. Those
remain separate E6 checks. Live notebook/Keycloak/meter execution remains NOT RUN
until an organization AppCluster fixture is available; synthetic unit tests are
not live acceptance.
