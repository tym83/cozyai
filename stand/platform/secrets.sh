#!/usr/bin/env bash
# Values stay in process memory and stdin, never argv, logs or files.
set -euo pipefail
set +x
DIR="$(cd "$(dirname "$0")" && pwd)"
python3 - "$DIR/../cp-kubectl.sh" <<'PY'
import base64, json, os, secrets, subprocess, sys, urllib.parse
k = ['kubectl', '--kubeconfig', os.path.expanduser('~/workshop.txt'),
     '--context', 'admin@workshop', '--request-timeout=30s']
def secret(ns, name, command=None):
    p = subprocess.run((command or k) + ['-n', ns, 'get', 'secret', name,
                           '--ignore-not-found', '-o', 'json'], capture_output=True)
    if p.returncode:
        raise SystemExit('Cannot read Secret ' + ns + '/' + name)
    return json.loads(p.stdout) if p.stdout.strip() else None
p = secret('tenant-aiprov', 'postgres-cozyai-credentials')
v = secret('tenant-aiprov', 'valkey-cozyai-auth')
if not p or not v:
    raise SystemExit('Stand data credentials are missing')
def decode(obj, key):
    return base64.b64decode(obj['data'][key]).decode()
password = urllib.parse.quote(decode(p, 'cozyai'), safe='')
values = {
    'COZYAI_PG_DSN': 'postgres://cozyai:' + password + '@postgres-cozyai-rw.tenant-aiprov.svc:5432/cozyai?sslmode=require',
    'COZYAI_VALKEY_ADDR': 'rfrm-valkey-cozyai.tenant-aiprov.svc:6379',
    'COZYAI_VALKEY_PASSWORD': decode(v, 'password'),
    'COZYAI_HMAC_KEY_ID': 'v1',
    'COZYAI_HMAC_SECRET': secrets.token_hex(32),
    'COZYAI_WORKER_HMAC_SECRET': secrets.token_hex(32),
    'COZYAI_WEBHOOK_SECRET': secrets.token_hex(32),
}
# Create, not apply: competing invocations never rotate live peppers.
def create_once(name, values, namespace='cozy-ai', command=None):
    if secret(namespace, name, command):
        print('Existing ' + name + ' retained')
        return
    obj = {'apiVersion':'v1', 'kind':'Secret', 'metadata':{
        'name':name, 'namespace':namespace}, 'stringData':values}
    r = subprocess.run((command or k) + ['create', '-f', '-'], input=json.dumps(obj).encode(), capture_output=True)
    if r.returncode:
        raise SystemExit('Secret creation failed; no credential output retained')
    print('Created ' + name)
if not secret('cozy-ai', 'cozyai-pod-access-ssh'):
    generated = subprocess.run(['openssl', 'genpkey', '-algorithm', 'ED25519'],
                               capture_output=True)
    if generated.returncode or not generated.stdout.startswith(b'-----BEGIN PRIVATE KEY-----'):
        raise SystemExit('Cannot generate SSH host identity')
    create_once('cozyai-pod-access-ssh', {'key': generated.stdout.decode()})
create_once('cozyai-serverless', values)
create_once('cozyai-meter', {'dsn':values['COZYAI_PG_DSN'], 'hmacKey':secrets.token_hex(32)})
# Preserve the legacy HMAC so deploying the rotated keyring never revokes keys.
legacy = secret('cozy-ai', 'cozyai-serverless')
create_once('cozyai-key-pepper', {'current':decode(legacy, 'COZYAI_HMAC_KEY_ID'),
    decode(legacy, 'COZYAI_HMAC_KEY_ID'):decode(legacy, 'COZYAI_HMAC_SECRET')})
create_once('cozyai-gateway-credentials', {
    'database-url':values['COZYAI_PG_DSN'],
    'valkey-url':'redis://:' + urllib.parse.quote(values['COZYAI_VALKEY_PASSWORD'], safe='') + '@rfrm-valkey-cozyai.tenant-aiprov.svc:6379/0'})
pepper = secret('cozy-ai', 'cozyai-key-pepper')
create_once('cozyai-sandbox-api', {
    'DATABASE_URL': values['COZYAI_PG_DSN'],
    'hmac-keys.json': json.dumps({key: encoded for key, encoded in pepper['data'].items() if key != 'current'})})
# Cozystack provisions the bucket; model acquisition stays inside the cluster.
bucket = secret('tenant-aiprov', 'bucket-cozyai-models-controller-credentials')
if bucket:
    credentials = {
        'AWS_ACCESS_KEY_ID': decode(bucket, 'accessKey'),
        'AWS_SECRET_ACCESS_KEY': decode(bucket, 'secretKey')}
    create_once('cozyai-model-bucket', credentials)
    create_once('cozyai-model-bucket', credentials, 'tenant-aiprov')
    for tenant in ('aicust1', 'aicust2'):
        command = [sys.argv[1], tenant]
        namespace = 'tenant-' + tenant
        obj = {'apiVersion':'v1', 'kind':'Namespace', 'metadata':{
            'name':namespace, 'labels':{'ai.aenix.io/managed':'true'}}}
        result = subprocess.run(command + ['apply', '--validate=false', '-f', '-'],
                                input=json.dumps(obj).encode(), capture_output=True)
        if result.returncode:
            raise SystemExit('Cannot prepare authorized model acquisition namespace')
        create_once('cozyai-model-bucket', credentials, namespace, command)
PY
