# MLflow migration session and rollback qualification

The organization chart requires a digest-pinned image containing MLflow **3.6.0**,
SQLAlchemy **2.0.44** and Alembic **1.17.2** for its migration initializer. Other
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
stock MLflow 3.6.0 `env.py` opens a second connection even when given a shared
connection, so it is not used. A `do_connect` listener forbids a second database
connection for this engine, including reconnection after invalidation/rollback.
The lock survives commits and Alembic autocommit blocks. Losing its session stops
DDL on that same backend; it cannot continue on a replacement session without the
lock. NullPool closes the session and releases the lock when the operation ends.

An empty dedicated database is bootstrapped with MLflow's initial table metadata
on the locked session, then upgraded. An exact initial-table set can be retried
before the first upgrade. Existing versioned databases must be at
`bf29a5ff90ea`, the shared schema head of the qualified 3.5.0 and 3.6.0 versions.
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
WORKBENCH_MLFLOW_PYTHON=/private/mlflow-3.6/bin/python \
WORKBENCH_MLFLOW_PREVIOUS_PYTHON=/private/mlflow-3.5/bin/python \
timeout 480 sh tests/e2e/mlflow-migration/fixture.sh
```

The CI-only `Dockerfile.workbench-mlflow-qualification` pins the PostgreSQL base
image and both CPython 3.13 Linux amd64 wheel sets with hashes. CI runs it with
`--network=none --cpus=2 --memory=2g`. It is not published as a runtime image.

The fixture checks that active DDL and the advisory lock have the **same backend
PID**, while a competing connection cannot acquire the lock. It terminates that
backend during ordinary DDL and autocommit, checks rollback/committed-prefix
behavior, and tests that invalidation plus rollback cannot reconnect. It seeds
public runs/metrics/parameters/tags and a registry version with MLflow 3.5.0,
backs up the database, runs concurrent 3.6.0 initializers within 60 seconds,
verifies exact record equivalence and retry idempotency, restores the backup to
another database and reads it with 3.5.0. It also initializes a fresh database and
writes/reads tracking and registry records with 3.6.0.

The two MLflow versions share a schema head: their transition proves data/API
compatibility and initialization serialization, not execution of a new revision.
Fresh initialization and synthetic DDL/autocommit fixtures exercise migration SQL
and failure handling separately. The complete fixture has a 480-second bound.
No S3 bytes, Cozystack backups, OIDC, AppCluster failover, large customer database,
RPO/RTO or future migration revision is qualified by these tests. Live acceptance
uses the separate recovery/approval drivers and remains NOT RUN without a fixture.
