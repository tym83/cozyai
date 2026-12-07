#!/bin/sh
set -eu
# Disposable loopback PostgreSQL; never connects to an organization database.
: "${WORKBENCH_PG_ROOT:?private PostgreSQL 17 root required}"
test "$(id -u)" = 0
pgbin=$WORKBENCH_PG_ROOT/usr/lib/postgresql/17/bin
export LD_LIBRARY_PATH="$WORKBENCH_PG_ROOT/usr/lib/x86_64-linux-gnu:$WORKBENCH_PG_ROOT/usr/lib/postgresql/17/lib"
fixture=$(mktemp -d /tmp/workbench-history.XXXXXX)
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
printf '%s\n' 'public-history-fixture' > "$fixture/password"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' -keyout "$fixture/server.key" -out "$fixture/server.crt" >/dev/null 2>&1
chmod 600 "$fixture/password" "$fixture/server.key"
chown -R nobody:nogroup "$fixture"
runuser -u nobody -- "$pgbin/initdb" -D "$fixture/data" -U fixture --pwfile="$fixture/password" --auth-host=scram-sha-256 --auth-local=trust --no-locale -E UTF8 >/dev/null
cat >> "$fixture/data/postgresql.conf" <<CONFIG
listen_addresses = '127.0.0.1'
port = 55451
unix_socket_directories = '$fixture'
shared_buffers = '16MB'
max_connections = 20
jit = off
ssl = on
ssl_cert_file = '$fixture/server.crt'
ssl_key_file = '$fixture/server.key'
CONFIG
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/data" -l "$fixture/server.log" -w start >/dev/null
export COZYAI_TEST_PG_DSN="postgres://fixture:public-history-fixture@127.0.0.1:55451/postgres?sslmode=verify-full&sslrootcert=$fixture/server.crt"
export GOMAXPROCS=2 GOMEMLIMIT=384MiB GOFLAGS=-p=1
go test -count=1 -race ./internal/contentlog ./internal/workbench/history
go vet ./internal/contentlog ./internal/workbench/history
