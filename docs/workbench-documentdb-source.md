# DocumentDB source preparation and gateway startup

LibreChat needs a Mongo-wire store with working transactions. The workbench
qualification candidate is DocumentDB 1.2-0, MIT, with its geospatial installation
dependency excluded. This is a maintained source transformation, **not** permission
to deploy the stock package (which requires PostGIS), and not a production image
or a complete LibreChat integration.

`images/workbench-documentdb/prepare.py` accepts only the archive for commit
`965b6e7ad1c49aefb983a412a3fea0ff637cd7f1` with SHA-256
`5257602e6f98043c099c5226a082ab502ed78b6c275410848e7795d6668a28ab`.
Before publishing a prepared tree it checks the MIT license, extension control
file, three geospatial index SQL files and the gateway worker source against
independent fixed hashes.
It removes only `postgis` from the control dependency list and replaces those
three SQL files with explicit exclusion comments. Those files define two spatial
operator classes and their eight family alterations. All other dependencies,
C sources, SQL and license notices remain unchanged. Geospatial support is outside
this variant's supported interface; it is not emulated.

Prepare in a build environment with Python 3.12 or newer:

```sh
curl --fail --location --proto '=https' --proto-redir '=https' \
  https://api.github.com/repos/documentdb/documentdb/tarball/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1 \
  --output documentdb-source.tar.gz
python3 images/workbench-documentdb/prepare.py \
  --archive documentdb-source.tar.gz --destination /work/documentdb-source
```

The destination must not exist. The archive is bounded to 128 MiB and verified
before extraction. Extraction uses Python's `data` filter in a temporary staging
directory; all edit inputs are checked before mutation. Failure leaves the final
destination unpublished. A changed archive requires review, even if the upstream
tag or version is unchanged. Never replace a hash simply to make a build pass.
The prepared tree includes `cozyai-source-receipt.json`, explicitly scoped to source
preparation and requiring subsequent runtime/image qualification.

Build the **core and main extension from this tree**, including their generated
SQL, against the same PostgreSQL/ICU ABI used by the runtime. Do not combine the
Ubuntu extension binary with a Debian PostgreSQL binary: the observed ICU 74/76
symbol mismatch prevents startup. Supply PostgreSQL server headers/PGXS, static
libbson, PCRE2, Intel decimal math and their pkg-config definitions in the reviewed
builder. Upstream's strict compiler warnings remain enabled. For example, with
`PG_CONFIG` pointing at the matching build environment:

```sh
make -C /work/documentdb-source/pg_documentdb_core -j2 PG_CONFIG="$PG_CONFIG" with_llvm=no
make -C /work/documentdb-source/pg_documentdb -j2 PG_CONFIG="$PG_CONFIG" with_llvm=no
```

Copy the generated extension SQL/control files and rebuilt shared libraries into
an isolated matching PostgreSQL runtime. Retain every applicable license notice.
Do not install a stock `postgresql-*-documentdb` package over this variant: its
control/SQL files and dependency closure would reintroduce the excluded dependency.
The tested development environment used PostgreSQL 17.12, ICU 76, libbson 1.30.4,
PCRE2 10.46 and Intel decimal 2.0u3; pg_cron 1.6.5 and pgvector 0.8.0 supplied the
other extension dependencies. This list is test evidence, not a locked production
image manifest or approval of all its transitive dependencies.

Release evidence must include creation of DocumentDB 1.2-0 with no PostGIS extension,
real SQL writes/rollback, TLS/SCRAM Mongo-wire commit/abort and the pinned
[LibreChat message contract](workbench-documentdb-contract.md). The native gateway
1.2 package supports local PostgreSQL via Unix socket trust/peer authentication;
its backend socket must be private to that gateway/runtime. Do not infer support
for a remote password-authenticated Cozystack Postgres connection from these tests.

The preparer has tests for drift, missing/nonregular files, retained license,
exact edits, destination overwrite refusal, staging cleanup and archive traversal.
Production packaging, complete dependency/license qualification, all LibreChat
models, concurrent isolation, HA/backup and encrypted/current-ACL history still
require their own implementation and acceptance. The source receipt cannot close
those gates.

Sources: [pinned DocumentDB control file](https://github.com/documentdb/documentdb/blob/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1/pg_documentdb/documentdb.control),
[MIT license](https://github.com/documentdb/documentdb/blob/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1/LICENSE),
[gateway connection contract](https://github.com/documentdb/documentdb/blob/965b6e7ad1c49aefb983a412a3fea0ff637cd7f1/packaging/gateway/config/gateway.env).

## Gateway worker startup

The same reviewed preparer changes exactly one startup declaration in
`pg_documentdb_gw_host/src/bgworker.rs`: `ConsistentState` → `RecoveryFinished`.
The whole file SHA-256 is checked before editing, and zero/multiple declarations
fail before any source mutation. The source receipt records this policy.

This prevents the PostgreSQL-hosted Mongo-wire gateway from starting while the
local PostgreSQL instance is a hot standby. It does not stop a worker in response
to a subsequent state change or fence an old primary. The PostgreSQL operator
must still fence the old writer before promotion and route the gateway Service
to the primary. Never infer split-brain protection from this startup flag. See
[PostgreSQL 17 background worker startup semantics](https://www.postgresql.org/docs/17/bgworker.html).

Building this optional host requires the pinned Rust 1.97 toolchain (including
rustfmt for PGRX bindings), the upstream Cargo.lock and PGRX 0.16.0 against the
matching PostgreSQL 17 headers. Use `--locked --lib --no-default-features
--features pg17`; the upstream default is pg16. Preserve separate C compiler and
Clang bindgen include paths. This is an additional library build; the standalone
gateway DEB is not evidence that the PostgreSQL-hosted variant is installed.

The executable Linux-only local fixture is
`tests/e2e/documentdb/host_fixture.sh`. Run it in an isolated builder as root (it
starts PostgreSQL as `nobody`), never on a database host. It requires an extracted
private PostgreSQL 17 runtime with the prepared C extensions, pg_cron and pgvector
already installed, plus the prepared hosted-gateway library already installed as
`usr/lib/postgresql/17/lib/pg_documentdb_gw_host.so`. The driver checks library
identity, refuses occupied fixture ports, creates fresh `/tmp` data directories
and uses only public synthetic credentials/data. Supply absolute paths:

```sh
export WORKBENCH_PG_ROOT=/private-fixture/pg-root
export WORKBENCH_DOCDB_SOURCE=/private-fixture/compiled-documentdb-source
export WORKBENCH_DOCDB_HOST_LIBRARY=/private-fixture/libpg_documentdb_gw_host.so
export WORKBENCH_PYTHON=/private-fixture/pymongo-4.20.2/bin/python
export WORKBENCH_NODE_MODULES=/private-fixture/locked-contract/node_modules
# Node 24.12.0 on PATH; dependencies from tests/e2e/documentdb/package-lock.json.
timeout 240 sh tests/e2e/documentdb/host_fixture.sh
```

The fixture uses PostgreSQL ports 55439/55441 and gateway ports 55440/55442 on
loopback. It verifies ten one-second connection-refused standby observations,
stops the old primary, restarts the standby on the original PostgreSQL port,
then promotes it and checks retained data, transactions and the pinned Mongoose
contract. Port handover models identical PostgreSQL ports in separate production
Pod network namespaces: pg_cron persists its local port in replicated job rows.
Changing the promoted port without this handover makes index jobs connect to the
old port and correctly fails the unchanged 120-second Mongoose deadline. The
fixture never rewrites cron jobs to conceal that failure. It fetches only the
three immutable/hash-checked LibreChat schema/license files, stores contract files
inside its temporary directory, and cleans up both PostgreSQL instances. A hard
kill still requires operator cleanup. This controlled promotion is not an
AppCluster/operator failover, concurrent-load or split-brain acceptance result.

For an offline fixture, set `WORKBENCH_LIBRECHAT_SCHEMA_DIR` to a prepared directory
containing the three pinned upstream files. They are copied into the temporary
fixture and verified again before import; this suppresses the source download.
The qualification image uses this mode with network disabled.
