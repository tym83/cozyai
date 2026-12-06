#!/bin/sh
set -eu
# Linux-only disposable local fixture. Never point at a live PostgreSQL data directory.
: "${WORKBENCH_PG_ROOT:?extracted private PostgreSQL 17 runtime required}"
: "${WORKBENCH_DOCDB_SOURCE:?prepared and compiled DocumentDB source required}"
: "${WORKBENCH_DOCDB_HOST_LIBRARY:?compiled prepared gateway-host library required}"
: "${WORKBENCH_PYTHON:?Python with PyMongo 4.20.2 required}"
: "${WORKBENCH_NODE_MODULES:?hash-locked documentdb contract node_modules required}"
test "$(id -u)" = 0
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$WORKBENCH_PG_ROOT
"$WORKBENCH_PYTHON" - <<'PYCODE'
import pymongo,socket
assert pymongo.version == '4.20.2', 'pinned PyMongo required'
sockets=[]
try:
 for port in (55439,55440,55441,55442):
  listener=socket.socket();sockets.append(listener)
  # A completed earlier fixture may leave TIME_WAIT sockets, not listeners.
  listener.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
  listener.bind(('127.0.0.1',port));listener.listen(1)
finally:
 for listener in sockets:listener.close()
PYCODE
pgbin=$root/usr/lib/postgresql/17/bin
export LD_LIBRARY_PATH="$root/usr/lib/x86_64-linux-gnu:$root/usr/lib/postgresql/17/lib"
cmp "$WORKBENCH_DOCDB_SOURCE/pg_documentdb/pg_documentdb.so" "$root/usr/lib/postgresql/17/lib/pg_documentdb.so"
cmp "$WORKBENCH_DOCDB_HOST_LIBRARY" "$root/usr/lib/postgresql/17/lib/pg_documentdb_gw_host.so"
fixture=$(mktemp -d /tmp/workbench-docdb-host.XXXXXX)
export DOCDB_FIXTURE="$fixture"
chmod 700 "$fixture"
chown nobody:nogroup "$fixture"
cleanup() {
 result=$?
 if [ "$result" != 0 ]; then
  for log in "$fixture/primary.log" "$fixture/standby.log"; do if [ -f "$log" ]; then tail -20 "$log"; fi; done
 fi
 for node in standby primary; do runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/$node" -m immediate -w stop >/dev/null 2>&1 || true; done
 rm -rf "$fixture"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
runuser -u nobody -- "$pgbin/initdb" -D "$fixture/primary" --auth=trust --no-locale -E UTF8 >/dev/null
cat >> "$fixture/primary/postgresql.conf" <<EOF
listen_addresses = '127.0.0.1'
port = 55439
unix_socket_directories = '$fixture'
shared_buffers = '16MB'
max_connections = 40
jit = off
shared_preload_libraries = 'pg_cron,pg_documentdb_core,pg_documentdb'
cron.database_name = 'postgres'
EOF
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/primary" -l "$fixture/primary.log" -w start >/dev/null
"$pgbin/psql" -h "$fixture" -p 55439 -U nobody -d postgres -v ON_ERROR_STOP=1 -c 'CREATE EXTENSION documentdb CASCADE;' -c "SELECT documentdb_api.create_user('{\"createUser\":\"fixture_user\",\"pwd\":\"public-fixture-password\",\"roles\":[{\"role\":\"readWriteAnyDatabase\",\"db\":\"admin\"},{\"role\":\"clusterAdmin\",\"db\":\"admin\"}]}');" >/dev/null
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/primary" -m fast -w stop >/dev/null
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' -keyout "$fixture/server.key" -out "$fixture/server.crt" >/dev/null 2>&1
python3 - <<'PY'
import json,os,pathlib
p=pathlib.Path(os.environ['DOCDB_FIXTURE'])
for node,pgport,gwport in [('primary',55439,55440),('standby',55441,55442)]:
 c={'NodeHostName':'localhost','BlockedRolePrefixes':['pg','documentdb','internal_role'],
 'PostgresHostName':str(p),'PostgresPort':pgport,'PostgresDatabase':'postgres',
 'PostgresSystemUser':'nobody','PostgresDataUser':'nobody','GatewayListenPort':gwport,
 'UseLocalHost':True,'EnforceTls':True,'EnableV2Runtime':True,'AsyncRuntimeWorkerThreads':1,
 'CertificateOptions':{'CertType':'PemFile','FilePath':str(p/'server.crt'),'KeyFilePath':str(p/'server.key')},
 'TelemetryOptions':{'Metrics':{'Enabled':False},'Tracing':{'Enabled':False}}}
 (p/(node+'.json')).write_text(json.dumps(c))
PY
chmod 600 "$fixture/server.key" "$fixture/primary.json" "$fixture/standby.json"
chown nobody:nogroup "$fixture/server.key" "$fixture/server.crt" "$fixture/primary.json" "$fixture/standby.json"
cat >> "$fixture/primary/postgresql.conf" <<EOF
shared_preload_libraries = 'pg_cron,pg_documentdb_core,pg_documentdb,pg_documentdb_gw_host'
documentdb_gateway.database = 'postgres'
documentdb_gateway.setup_configuration_file = '$fixture/primary.json'
EOF
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/primary" -l "$fixture/primary.log" -w start >/dev/null || { tail -25 "$fixture/primary.log"; exit 1; }
"$WORKBENCH_PYTHON" - <<'PY' || { tail -30 "$DOCDB_FIXTURE/primary.log"; exit 1; }
import os,time
from pymongo import MongoClient
from pymongo.errors import ConnectionFailure
with MongoClient('mongodb://127.0.0.1:55440/?directConnection=true&retryWrites=false',username='fixture_user',password='public-fixture-password',authSource='admin',authMechanism='SCRAM-SHA-256',tls=True,tlsCAFile=os.environ['DOCDB_FIXTURE']+'/server.crt',serverSelectionTimeoutMS=1000,connectTimeoutMS=1000,socketTimeoutMS=5000,maxPoolSize=2) as client:
 for attempt in range(20):
  try: client.admin.command('ping');break
  except ConnectionFailure:
   if attempt==19:raise
   time.sleep(1)
 c=client['workbench-e2e-host']['messages']
 c.insert_one({'_id':1,'text':'public committed fixture'})
 with client.start_session() as s:
  s.start_transaction();c.insert_one({'_id':2,'text':'public aborted fixture'},session=s);s.abort_transaction()
 assert c.count_documents({})==1
print('Primary native host TLS/SCRAM write and rollback passed',flush=True)
PY
runuser -u nobody -- "$pgbin/pg_basebackup" -h 127.0.0.1 -p 55439 -U nobody -D "$fixture/standby" -X stream -R --checkpoint=fast
cat >> "$fixture/standby/postgresql.conf" <<EOF
port = 55441
documentdb_gateway.setup_configuration_file = '$fixture/standby.json'
EOF
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/standby" -l "$fixture/standby.log" -w start >/dev/null || { tail -25 "$fixture/standby.log"; exit 1; }
"$pgbin/psql" -h "$fixture" -p 55441 -U nobody -d postgres -At -v ON_ERROR_STOP=1 -c 'SELECT pg_is_in_recovery();' > "$fixture/recovery"
test "$(cat "$fixture/recovery")" = t
python3 - <<'PY'
import socket,time
for _ in range(10):
 try:
  c=socket.create_connection(('127.0.0.1',55442),timeout=1)
 except ConnectionRefusedError:pass
 else:c.close();raise AssertionError('standby gateway must not listen')
 time.sleep(1)
print('Standby gateway absent for ten consecutive observations',flush=True)
PY
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/primary" -m fast -w stop >/dev/null
# pg_cron persists its local node port in replicated jobs. Production Pods use
# the same PostgreSQL port in separate network namespaces. This single-namespace
# fixture must hand the primary port over after fencing, without rewriting jobs.
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/standby" -m fast -w stop >/dev/null
printf '\nport = 55439\n' >> "$fixture/standby/postgresql.conf"
printf "\nprimary_conninfo = ''\n" >> "$fixture/standby/postgresql.auto.conf"
python3 - <<'PYPORT'
import json,os,pathlib
p=pathlib.Path(os.environ['DOCDB_FIXTURE'])/'standby.json'
value=json.loads(p.read_text());value['PostgresPort']=55439;p.write_text(json.dumps(value))
PYPORT
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/standby" -l "$fixture/standby.log" -w start >/dev/null
"$pgbin/psql" -h "$fixture" -p 55439 -U nobody -d postgres -At -v ON_ERROR_STOP=1 -c 'SELECT pg_is_in_recovery();' > "$fixture/recovery"
test "$(cat "$fixture/recovery")" = t
runuser -u nobody -- "$pgbin/pg_ctl" -D "$fixture/standby" -w promote >/dev/null
"$WORKBENCH_PYTHON" - <<'PY' || { tail -30 "$DOCDB_FIXTURE/standby.log"; exit 1; }
import os,time
from pymongo import MongoClient
from pymongo.errors import ConnectionFailure
with MongoClient('mongodb://127.0.0.1:55442/?directConnection=true&retryWrites=false',username='fixture_user',password='public-fixture-password',authSource='admin',authMechanism='SCRAM-SHA-256',tls=True,tlsCAFile=os.environ['DOCDB_FIXTURE']+'/server.crt',serverSelectionTimeoutMS=1000,connectTimeoutMS=1000,socketTimeoutMS=5000,maxPoolSize=2) as client:
 for attempt in range(20):
  try: client.admin.command('ping');break
  except ConnectionFailure:
   if attempt==19:raise
   time.sleep(1)
 c=client['workbench-e2e-host']['messages']
 assert c.count_documents({})==1 and c.find_one({'_id':1})['text']=='public committed fixture'
 assert c.find_one({'_id':2}) is None
 with client.start_session() as s:
  s.start_transaction();c.insert_one({'_id':3,'text':'public promoted fixture'},session=s);s.commit_transaction()
 assert c.count_documents({})==2
print('Promoted native host retained committed data, excluded rollback, committed a new transaction',flush=True)
PY
python3 - <<'PY'
import json,os,pathlib
p=pathlib.Path(os.environ['DOCDB_FIXTURE'])
for name,value in [('user','fixture_user'),('password','public-fixture-password')]:
 (p/name).write_text(value);(p/name).chmod(0o600)
config={'database':'workbench-e2e-mongoose','endpoint':'mongodb://127.0.0.1:55442','usernameFile':str(p/'user'),'passwordFile':str(p/'password'),'caFile':str(p/'server.crt')}
(p/'mongoose.json').write_text(json.dumps(config));(p/'mongoose.json').chmod(0o600)
PY
mkdir "$fixture/contract"
cp "$script_dir/config.mjs" "$script_dir/fetch-upstream.mjs" "$script_dir/probe.mjs" "$script_dir/refresh-probe.mjs" "$script_dir/refresh-loader.mjs" "$script_dir/package.json" "$fixture/contract/"
cd "$fixture/contract"
ln -s "$WORKBENCH_NODE_MODULES" node_modules
if [ -n "${WORKBENCH_LIBRECHAT_SCHEMA_DIR:-}" ]; then
 mkdir upstream
 cp -a "$WORKBENCH_LIBRECHAT_SCHEMA_DIR/." upstream/
else
 node fetch-upstream.mjs
fi
node --import tsx probe.mjs --config "$fixture/mongoose.json"
node --import tsx refresh-probe.mjs --config "$fixture/mongoose.json"
