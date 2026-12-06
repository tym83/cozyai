# MLflow migration session and rollback qualification

The organization chart requires a digest-pinned image containing MLflow **3.18.0**,
SQLAlchemy **2.0.44** and Alembic **1.20.1** for its migration initializer. Other
versions fail closed before database access; changing the image requires reviewing
and requalifying this version contract. This does not provide or qualify a complete
production MLflow image or its dependency licenses.

The initializer mounts the exact tested Python script from an immutable ConfigMap
whose name includes its SHA-256 prefix. It runs the script as a file, not an
interpolated database command. A bounded child process suppresses dependency/SQL
stdout and stderr at the descriptor boundary; only a fixed failure message reaches
Pod logs. The database URI stays in a Secret-backed environment variable and never
appears in child arguments. PostgreSQL must use `sslmode=verify-full`; duplicate or
empty overriding `sslmode` parameters are rejected.

One SQLAlchemy connection acquires advisory session lock `721843091` and performs
all initialization and Alembic DDL. A small owned Alembic environment uses this
connection directly with the installed, unmodified MLflow migration scripts. The
stock MLflow 3.18.0 `env.py` opens a second connection even when given a shared
connection, so it is not used. A `do_connect` listener forbids a second database
connection for this engine, including reconnection after invalidation/rollback.
The lock survives commits and Alembic autocommit blocks. Losing its session stops
DDL on that same backend; it cannot continue on a replacement session without the
lock. NullPool closes the session and releases the lock when the operation ends.

An empty dedicated database is bootstrapped with MLflow's initial table metadata
on the locked session, then upgraded. An exact initial-table set can be retried
before the first upgrade. Existing versioned databases must be at
`dc11669786a5` (3.17.2) or `f4a9b2c7d1e6` (3.18.0).
Unknown revisions, partial committed upgrades and unrelated unversioned tables
require reviewed recovery; the initializer will not guess a repair or downgrade.

Lock acquisition is bounded to 180 seconds, with a 10-second connection timeout
and 10-second lock-query statement timeout. Upgrade sets a 180-second process
alarm and SQL statement timeout; the supervising process kills an overlong child
after 370 seconds, inside its 380-second outer deadline. Dependency imports and
connection setup count toward the outer bound. A failed initializer never starts
the server. Keep `Recreate`, drain external writers and take a consistent database
and artifact backup before changing the image. Session fencing is not a promise
that every migration is transactional: autocommit can preserve a prefix of DDL.
Rollback means restoring the pre-upgrade backup to isolated storage and running
the previous reviewed image, not reversing the Git image on the upgraded database.

## Executable qualification

`tests/e2e/mlflow-migration/fixture.sh` creates a private PostgreSQL 17 TLS/SCRAM
instance on loopback port 55449 in a new temporary directory, removes it on exit,
and never uses an existing cluster. Run only in the builder or CI:

```sh
WORKBENCH_PG_ROOT=/private/postgres-root \
WORKBENCH_MLFLOW_PYTHON=/private/mlflow-3.18/bin/python \
WORKBENCH_MLFLOW_PREVIOUS_PYTHON=/private/mlflow-3.17/bin/python \
timeout 480 sh tests/e2e/mlflow-migration/fixture.sh
```

The CI-only `Dockerfile.workbench-mlflow-qualification` pins the PostgreSQL base
image and both CPython 3.13 Linux amd64 wheel sets with hashes. CI runs it with
`--network=none --cpus=2 --memory=2g`. It is not published as a runtime image.

The fixture checks that active DDL and the advisory lock have the **same backend
PID**, while a competing connection cannot acquire the lock. It terminates that
backend during ordinary DDL and autocommit, checks rollback/committed-prefix
behavior, and tests that invalidation plus rollback cannot reconnect. It seeds
public runs/metrics/parameters/tags and a registry version with MLflow 3.17.2,
backs up the database, runs concurrent 3.18.0 initializers within 60 seconds,
verifies exact record equivalence and retry idempotency, restores the backup to
another database and reads it with 3.17.2. It also initializes a fresh database and
writes/reads tracking and registry records with 3.18.0.

The transition advances the schema from `dc11669786a5` to `f4a9b2c7d1e6`,
including new skill registry tables and issue columns/indexes. Fresh initialization
and synthetic DDL/autocommit fixtures additionally exercise failure handling.
The complete fixture has a 480-second bound.
No S3 bytes, Cozystack backups, OIDC, AppCluster failover, large customer database,
RPO/RTO or future migration revision is qualified by these tests. Live acceptance
uses the separate recovery/approval drivers and remains NOT RUN without a fixture.

## Separate database credentials

Set **both** `mlflow.connectionSecret` (runtime role and S3 credentials) and
`mlflow.migrationConnectionSecret` (schema owner, `backend-uri` only). The names
must differ. Only the initializer receives the migration Secret; the server and
OIDC proxy do not. The initializer also reads the runtime URI for preflight and
post-upgrade checks. Both URIs must identify the same explicit host/port/database
with different decoded usernames and `sslmode=verify-full`. Query parameters may
only be `sslmode`, `sslrootcert`, `sslcert`, `sslkey`, `sslpassword` and
`application_name`, with no duplicates or empty values. In particular, `host`,
`user`, `service` or `options` query overrides cannot redirect a checked URI.
Both roles must use the `public` schema.

Provision these roles and grants through the organization's Cozystack Postgres
GitOps/bootstrap configuration, with credentials projected through OpenBao; the
initializer does not create roles or grant privileges. The migrator owns the
MLflow objects and needs schema CREATE/USAGE, not superuser. The runtime needs
CONNECT, schema USAGE, SELECT/INSERT/UPDATE/DELETE on application tables and
USAGE/SELECT on sequences, including appropriate default privileges for newly
migrated objects. It must be able to read `public.alembic_version`. It must not own
relations or have database/schema CREATE, superuser, CREATEROLE, CREATEDB,
REPLICATION or BYPASSRLS, nor membership in predefined `pg_*` roles. The check
includes transitively reachable role membership, even without automatic inheritance.
The runtime role is checked in a read-only transaction before any migration and
again before server startup; the second check also reads the expected schema head.
Changing privileges later remains a controlled database administration operation.

Use versioned Secret names and roll the Deployment through GitOps for credential
rotation. In-place environment-variable Secret updates do not refresh running
processes. Retain the prior configuration and required rollback evidence; never
work around a rejected role by putting the schema-owner URI in the runtime Secret.

The qualification fixture uses a non-superuser migrator and a separate DML role.
It verifies real tracking/registry writes and restore reads as that DML role while
`CREATE TABLE` fails with PostgreSQL SQLSTATE 42501. It rejects a superuser runtime
and a non-inherited role membership capable of schema creation. These are startup
privilege checks, not a claim of continuous database-privilege monitoring.

## Password rotation and session retirement

Schedule a maintenance window for password rotation with `Recreate`. Drain client
writers and stop the MLflow Deployment through GitOps; verify that no server or
initializer is still running. Do not assume changing a password revokes existing
PostgreSQL sessions: authenticated connections remain usable until closed.

For each dedicated runtime/migrator role, change its password through the
organization's approved Cozystack/OpenBao provisioning workflow. Publish new
versioned Secrets and update both chart references in GitOps. Keep roles and
ownership unchanged: replacing the username requires a separately reviewed
ownership/default-grant migration. Retire remaining sessions for these dedicated
roles in this organization's database through the database administration workflow;
do not terminate unrelated tenant or backup sessions. Verify zero old sessions,
old-password authentication rejection, and successful TLS authentication with each
new password. TLS/network errors are not evidence of credential retirement.

Resume the Deployment with the new references. Require successful initialization,
Ready replicas and readback of a frozen tracking/registry/artifact fixture. Record
the change receipt, Secret versions, database identity and result without password
or URI content. If initialization fails, keep serving stopped, correct the approved
configuration and retry; never restore a compromised old password as a rollback.
Database/artifact restore remains a separate recovery procedure.

The offline qualification rotates both passwords, proves an already authenticated
old session still works before explicit termination, checks each old password is
rejected twice between successful new-password connections, and bounds retirement
to 10 seconds per session. It then reruns migration and verifies the unchanged
tracking/registry fixture using new credentials. The test mutates only its private
loopback PostgreSQL instance; it does not qualify live OpenBao synchronization,
GitOps rollout, S3 key rotation or maintenance-window availability.

The chart explicitly disables MLflow server job execution, periodic jobs and
custom scorers. MLflow 3.18 enables its job executor by default and may otherwise
use local SQLite queue state; that is outside this tracking/draft-registry service.
Training and approved evaluations remain separate platform workloads. This does
not qualify every additional HTTP endpoint shipped by the full MLflow package;
full server/image qualification remains a release gate.

The qualification image's current environment contains the full MLflow 3.18.0
package, with all wheels hash-locked; the previous environment only needs the
tracking/registry libraries. It applies the existing hash-checked NumPy 2.5.5 test
dataset exclusion while retaining notices. This is still a CI-only image, not a
complete redistribution/license approval.

The fixture also launches the actual HTTP server on private loopback port 55450
using only the DML runtime URI, with jobs/scorers disabled and no inherited
schema-owner or PostgreSQL administrator credentials. Within 45 seconds it must
read the seeded run and registry provenance. It then creates a separate public
experiment/run, writes a parameter through HTTP and reads it back. Responses are
bounded to 1 MiB with a three-second socket timeout, and the CLI/worker process
group is terminated during cleanup. All phases fit the original 480-second limit.
Artifact serving uses the bounded S3 fixture described below. OIDC, TLS ingress,
production object storage, rootless container serving and every additional MLflow HTTP API still require
separate qualification.

The HTTP fixture drops to UID/GID **1000**, matching the chart, with no
supplementary groups and umask 077. It receives a private temporary home and a
read-only CA copy; PostgreSQL's private files remain owned by a different OS user.
The chart sets HOME/TMPDIR to its `/tmp` volume and disables bytecode writes so a
provider image's root home is not an implicit requirement. This qualifies the
server process as an unprivileged user; the live container's read-only filesystem,
seccomp, storage encryption and network policy remain separate deployment gates.

The extended artifact check uses the same HTTP server in `--serve-artifacts` mode
and supplies the optional S3 SDK through `s3.lock`: boto3/botocore 1.44.19,
s3transfer 0.19.3 and jmespath 1.1.0 (Apache-2.0/MIT declarations; notices retained).
Existing dependency versions remain constrained by `current.lock`. A bounded
loopback HTTPS wire fixture accepts only the public fixture bucket/prefix and
validates SigV4 independently with HMAC, timestamp and payload checks. HTTP upload
and download must preserve the public fixture bytes, create exactly one object,
and issue signed S3 PUT/GET requests without rejected wire requests. Artifact
responses are limited to 32 KiB and five-second socket timeouts. The fixture checks
fixed-length and chunked transfer boundaries, including CRC32 trailers used by the
SDK. This exercises actual MLflow/S3 SDK transport; it is not a real object-store
implementation or qualification of Cozystack bucket IAM, durability, backup,
credential rotation or production redistribution licensing.

The tracking/registry chart explicitly sets `MLFLOW_ENABLE_AI_GATEWAY=false` and
`MLFLOW_ENABLE_REMOTE_ASSISTANT=false`. The embedded MLflow gateway must not create
an additional model access path outside the platform gateway. Qualification sends
actual HTTP model-discovery and chat requests to its FastAPI routes and requires
an explicit 501 disabled response, while tracking/registry and artifacts continue
to work. The remote-assistant flag retains the upstream prohibition for forwarded
requests; it is not an assertion that every MLflow API has been reviewed or that
localhost assistant functionality is removed.

## API-only qualification image

The qualification image deliberately excludes the compiled MLflow UI. Its tested
contract is tracking, draft registry and artifact APIs; it is **not a deployable
MLflow UI image**. The full wheel's Apache-2.0 metadata does not establish the
licenses of bundled JavaScript, fonts and documentation. In particular, upstream
[Codicons distinguishes MIT code from CC-BY-4.0 content](https://microsoft.github.io/vscode-codicons/),
and [Monaco 0.52.2 notices](https://github.com/microsoft/monaco-editor/blob/v0.52.2/ThirdPartyNotices.txt)
include separately licensed material. The complete production UI remains a release gate.

`images/workbench-mlflow/qualify_ui.py` requires MLflow 3.18.0 and the exact compiled
tree manifest hash `965c4a75fc914ab7e4a713cdf808f3dc2597614c35a18c10ad48450ba25d2c47`:
426 files, 27,445,774 bytes. Added, missing or modified files, symlinks, unsupported
file types and inventory overflow fail before removal. The script runs only in an
isolated build with no application writers. It first preserves all 101 UI notice
files and a manifest of removed paths/sizes/hashes beneath
`/usr/share/cozyai/mlflow-ui-exclusion`, then removes `mlflow/server/js/build`.
Python runtime files and the distribution's original license remain unchanged.
Installation and exclusion run in the same Docker layer, so removed UI and NumPy
fixture assets are not retained in an earlier image layer. The rollback environment
uses `mlflow-skinny`, which does not contain the compiled UI.
An existing receipt causes failure rather than silently approving a repeated build.

CI runs the exclusion boundary tests during image build, then the existing offline
480-second fixture. The HTTP root must show the upstream missing-UI diagnostic (bounded to 4 KiB,
without script/link elements); `index.html` and the excluded font URL return 404,
while tracking/registry, gateway denial, signed TLS S3 and credential retirement
continue passing. In a workshop venv, run the exclusion once before the fixture;
reinstall the exact pinned wheel into a fresh build environment to repeat exclusion.
This narrow transformation is not a license approval for the remaining image,
OS packages, Python dependencies or a future production UI.
