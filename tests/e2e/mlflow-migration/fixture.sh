#!/bin/sh
set -eu
# Private disposable Linux PostgreSQL fixture; no existing cluster is used.
: "${WORKBENCH_PG_ROOT:?private PostgreSQL 17 root required}"
: "${WORKBENCH_MLFLOW_PYTHON:?qualified test Python required}"
: "${WORKBENCH_MLFLOW_PREVIOUS_PYTHON:?MLflow 3.17.2 Python required}"
test "$(id -u)" = 0
"$WORKBENCH_MLFLOW_PYTHON" -m unittest discover -s tests/e2e/mlflow-migration -p 'test_*.py' -v
pgbin=$WORKBENCH_PG_ROOT/usr/lib/postgresql/17/bin
export LD_LIBRARY_PATH="$WORKBENCH_PG_ROOT/usr/lib/x86_64-linux-gnu:$WORKBENCH_PG_ROOT/usr/lib/postgresql/17/lib"
fixture=$(mktemp -d /tmp/workbench-mlflow-migration.XXXXXX)
cleanup() {
 result=$?
 runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/data" -m immediate -w stop >/dev/null 2>&1 || true
 rm -rf "$fixture"
 exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
chmod 700 "$fixture"
printf '%s\n' 'public-migration-fixture' > "$fixture/password"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' -keyout "$fixture/server.key" -out "$fixture/server.crt" >/dev/null 2>&1
chmod 600 "$fixture/password" "$fixture/server.key"
chown -R nobody:nogroup "$fixture"
runuser -u nobody -- "$pgbin/initdb" -D "$fixture/data" -U fixture --pwfile="$fixture/password" --auth-host=scram-sha-256 --auth-local=trust --no-locale -E UTF8 >/dev/null
cat >> "$fixture/data/postgresql.conf" <<CONFIG
listen_addresses = '127.0.0.1'
port = 55449
unix_socket_directories = '$fixture'
shared_buffers = '16MB'
max_connections = 20
jit = off
ssl = on
ssl_cert_file = '$fixture/server.crt'
ssl_key_file = '$fixture/server.key'
CONFIG
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/data" -l "$fixture/server.log" -w start >/dev/null
export PGHOST=127.0.0.1 PGPORT=55449 PGUSER=fixture PGPASSWORD=public-migration-fixture PGSSLMODE=verify-full
export PGSSLROOTCERT="$fixture/server.crt"
"$pgbin/psql" -d postgres -v ON_ERROR_STOP=1 -c "CREATE ROLE mlflow_runtime LOGIN PASSWORD 'public-runtime-fixture';" >/dev/null
"$pgbin/psql" -d postgres -v ON_ERROR_STOP=1 -c "CREATE ROLE mlflow_migrator LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD 'public-migrator-fixture';" >/dev/null
grant_runtime() {
 "$pgbin/psql" -d "$1" -v ON_ERROR_STOP=1 \
  -c 'GRANT USAGE ON SCHEMA public TO mlflow_runtime;' \
  -c 'GRANT USAGE, CREATE ON SCHEMA public TO mlflow_migrator;' \
  -c 'ALTER DEFAULT PRIVILEGES FOR ROLE mlflow_migrator IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO mlflow_runtime;' \
  -c 'ALTER DEFAULT PRIVILEGES FOR ROLE mlflow_migrator IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO mlflow_runtime;' >/dev/null
}
grant_runtime postgres
export MLFLOW_MIGRATION_TEST_URI="postgresql://fixture:public-migration-fixture@127.0.0.1:55449/postgres?sslmode=verify-full&sslrootcert=$fixture/server.crt"
export MLFLOW_RUNTIME_STORE_URI="postgresql://mlflow_runtime:public-runtime-fixture@127.0.0.1:55449/postgres?sslmode=verify-full&sslrootcert=$fixture/server.crt"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/qualification.py
export MLFLOW_DISABLE_TELEMETRY=true
export MLFLOW_MIGRATION_TEST_URI="postgresql://mlflow_migrator:public-migrator-fixture@127.0.0.1:55449/postgres?sslmode=verify-full&sslrootcert=$fixture/server.crt"
"$WORKBENCH_MLFLOW_PREVIOUS_PYTHON" tests/e2e/mlflow-migration/records.py seed "$fixture/records.json"
"$pgbin/pg_dump" -Fc -d postgres -f "$fixture/previous.dump"
export MLFLOW_BACKEND_STORE_URI="$MLFLOW_MIGRATION_TEST_URI"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/parallel_initializers.py
export MLFLOW_MIGRATION_TEST_URI="$MLFLOW_RUNTIME_STORE_URI"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/records.json"
# A second serialized upgrade must preserve the same data and revision.
"$WORKBENCH_MLFLOW_PYTHON" charts/cozyai-workbench/files/mlflow-migrate.py
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/records.json"
"$pgbin/createdb" rollback
"$pgbin/pg_restore" --exit-on-error --no-owner -d rollback "$fixture/previous.dump"
export MLFLOW_MIGRATION_TEST_URI="postgresql://mlflow_runtime:public-runtime-fixture@127.0.0.1:55449/rollback?sslmode=verify-full&sslrootcert=$fixture/server.crt"
"$WORKBENCH_MLFLOW_PREVIOUS_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/records.json"
echo 'MLflow 3.17.2 to 3.18.0 migration and isolated backup rollback passed'
"$pgbin/createdb" fresh
grant_runtime fresh
export MLFLOW_MIGRATION_TEST_URI="postgresql://mlflow_migrator:public-migrator-fixture@127.0.0.1:55449/fresh?sslmode=verify-full&sslrootcert=$fixture/server.crt"
export MLFLOW_BACKEND_STORE_URI="$MLFLOW_MIGRATION_TEST_URI"
export MLFLOW_RUNTIME_STORE_URI="postgresql://mlflow_runtime:public-runtime-fixture@127.0.0.1:55449/fresh?sslmode=verify-full&sslrootcert=$fixture/server.crt"
"$WORKBENCH_MLFLOW_PYTHON" charts/cozyai-workbench/files/mlflow-migrate.py
export MLFLOW_MIGRATION_TEST_URI="$MLFLOW_RUNTIME_STORE_URI"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py seed-current "$fixture/fresh.json"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/fresh.json"
echo 'Fresh database initialization and tracking/registry writes passed'
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/http_server.py "$fixture/fresh.json"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/rotation.py "$fixture/fresh.json"
