#!/bin/sh
set -eu
# Private disposable Linux PostgreSQL fixture; no existing cluster is used.
: "${WORKBENCH_PG_ROOT:?private PostgreSQL 17 root required}"
: "${WORKBENCH_MLFLOW_PYTHON:?qualified test Python required}"
: "${WORKBENCH_MLFLOW_PREVIOUS_PYTHON:?MLflow 3.5.0 Python required}"
test "$(id -u)" = 0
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
export MLFLOW_MIGRATION_TEST_URI="postgresql://fixture:public-migration-fixture@127.0.0.1:55449/postgres?sslmode=verify-full&sslrootcert=$fixture/server.crt"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/qualification.py
export MLFLOW_DISABLE_TELEMETRY=true
"$WORKBENCH_MLFLOW_PREVIOUS_PYTHON" tests/e2e/mlflow-migration/records.py seed "$fixture/records.json"
export PGHOST=127.0.0.1 PGPORT=55449 PGUSER=fixture PGPASSWORD=public-migration-fixture PGSSLMODE=verify-full
export PGSSLROOTCERT="$fixture/server.crt"
"$pgbin/pg_dump" -Fc -d postgres -f "$fixture/previous.dump"
export MLFLOW_BACKEND_STORE_URI="$MLFLOW_MIGRATION_TEST_URI"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/parallel_initializers.py
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/records.json"
# A second serialized upgrade must preserve the same data and revision.
"$WORKBENCH_MLFLOW_PYTHON" charts/cozyai-workbench/files/mlflow-migrate.py
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/records.json"
"$pgbin/createdb" rollback
"$pgbin/pg_restore" --exit-on-error --no-owner -d rollback "$fixture/previous.dump"
export MLFLOW_MIGRATION_TEST_URI="postgresql://fixture:public-migration-fixture@127.0.0.1:55449/rollback?sslmode=verify-full&sslrootcert=$fixture/server.crt"
"$WORKBENCH_MLFLOW_PREVIOUS_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/records.json"
echo 'MLflow 3.5.0 to 3.6.0 migration and isolated backup rollback passed'
"$pgbin/createdb" fresh
export MLFLOW_MIGRATION_TEST_URI="postgresql://fixture:public-migration-fixture@127.0.0.1:55449/fresh?sslmode=verify-full&sslrootcert=$fixture/server.crt"
export MLFLOW_BACKEND_STORE_URI="$MLFLOW_MIGRATION_TEST_URI"
"$WORKBENCH_MLFLOW_PYTHON" charts/cozyai-workbench/files/mlflow-migrate.py
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py seed-current "$fixture/fresh.json"
"$WORKBENCH_MLFLOW_PYTHON" tests/e2e/mlflow-migration/records.py verify "$fixture/fresh.json"
echo 'Fresh database initialization and tracking/registry writes passed'
