# LibreChat document-store compatibility gate

`tests/e2e/documentdb/probe.mjs` exercises the **unmodified message schema** from
LibreChat commit `d4e85d2205c78413ee27d631d7e3b7313556f21d` with Mongoose 8.24.9.
It downloads only that schema, its fading definition and MIT license, verifies
fixed SHA-256 hashes before import, and uses locked npm dependencies. This gate
checks a candidate Mongo-wire backend; it does not install or qualify a database
image, LibreChat server, tenant-isolation plugin, encrypted history or source ACLs.

Run only against a disposable database named `workbench-e2e-*`. The probe creates
two collections with fresh random names, creates every upstream message index,
and performs public-fixture writes. It drops only those collections on normal
completion or a caught failure, then disconnects. It never drops the database or
uses an existing application collection. On process termination/deadline, destroy
the disposable database through the fixture's approved cleanup procedure.

Prepare a TLS Mongo-wire endpoint and an independently provisioned fixture user
with collection/index/write/transaction privileges in this disposable database.
The gateway must authenticate SCRAM-SHA-256 against `admin`. This test does not
provision identities or justify giving a production chat user database admin rights.
Keep username/password files and the JSON config private (0600); CA trust is explicit.
The endpoint is a single `mongodb://host:port` origin, without userinfo, database
path or query options. TLS is mandatory, including hostname and CA verification;
there is no insecure transport override.

```json
{
  "database": "workbench-e2e-contract",
  "endpoint": "mongodb://documentdb-fixture.example:10260",
  "usernameFile": "/secure/fixture-user",
  "passwordFile": "/secure/fixture-password",
  "caFile": "/secure/ca.crt"
}
```

On a controlled stand host with Node 24 (tested with 24.12.0):

```sh
cd tests/e2e/documentdb
npm ci --ignore-scripts --no-audit --no-fund
node fetch-upstream.mjs
node --import tsx probe.mjs --config /secure/documentdb.json
```

Numeric gates within **120 seconds**:

- **2** collections with all message indexes, including the unique
  `(messageId,user,tenantId)` key and `expiredAt` TTL declaration.
- Cross-collection commit persists both writes; explicit abort persists neither.
- An independent client sees the committed baseline, **0** uncommitted rows,
  the row after commit, and **0** rows from the transaction about to abort.
- A duplicate in the second collection returns **11000**; abort also removes the
  earlier write in the first collection (**0** partial writes).
- An owner-filtered query returns **2** owned messages and excludes a foreign
  fixture owner; sorted pagination, BSON dates/nested content, atomic increment,
  bulk update and aggregation retain their expected values.
- Normal completion deletes both fixture collections. A failed request, assertion,
  cleanup or timeout cannot produce a successful receipt.

Each of the two clients uses a three-connection pool, 5-second server selection, 3-second connect
and 10-second socket bounds, with automatic read/write retry disabled. Config is
limited to 64 KiB, username to 256 bytes and password to 8 KiB. Symlinks and public
credential/config files are rejected. Failure output contains only a fixed phase;
receipts contain revision/version/counts, not credentials or fixture data.

The TTL assertion verifies **index configuration**, not background deletion latency.
The explicit owner predicate verifies query semantics, not authorization: the
LibreChat server must still bind the authenticated owner and recheck source ACLs.
This gate does not test all LibreChat models, middleware, methods, search/export,
backup, full concurrent isolation (including repeatable reads/write conflicts) or production availability. Keep those acceptance
results separate. A pass is necessary evidence for this schema boundary, not a
claim that the complete workbench scope is finished.

Source: [pinned LibreChat message schema](https://github.com/LibreChat-AI/LibreChat/blob/d4e85d2205c78413ee27d631d7e3b7313556f21d/packages/data-schemas/src/schema/message.ts).
