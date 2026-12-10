#!/usr/bin/env python3
"""Generate reviewable GitOps approvals for exactly the two pinned safe fixtures."""
import argparse
import datetime
import json
import os
import pathlib
import re
import subprocess
import time

ROOT = pathlib.Path(__file__).resolve().parents[2]
K = ['kubectl', '--kubeconfig', os.path.expanduser('~/workshop.txt'),
     '--context', 'admin@workshop', '--request-timeout=20s', '-n', 'tenant-aiprov']


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--output', type=pathlib.Path, required=True)
    parser.add_argument('--timeout', type=int, default=900)
    # Approval spec is immutable: renewal creates a new object whose name carries the expiry date.
    parser.add_argument('--days', type=int, default=180)
    args = parser.parse_args()
    lock = json.loads((ROOT / 'tests/e2e/fixtures/models.lock.json').read_text())['models']
    names = {'e2e-qwen': 'Qwen/Qwen2.5-0.5B-Instruct', 'e2e-embedding': 'intfloat/e5-small-v2'}
    pending = dict(names)
    items = []
    deadline = time.monotonic() + args.timeout
    while pending and time.monotonic() < deadline:
        for name, repo in list(pending.items()):
            try:
                result = subprocess.run(K + ['get', 'clustermodel', name, '-o', 'json'], capture_output=True, timeout=30)
            except subprocess.TimeoutExpired:
                continue
            if result.returncode:
                continue
            model = json.loads(result.stdout)
            spec, status = model['spec'], model.get('status', {})
            source = spec.get('source', {}).get('huggingFace', {})
            if source.get('repo') != repo or source.get('revision') != lock[repo] or spec.get('trustRemoteCode', False) or spec.get('format') != 'safetensors':
                raise SystemExit('Refusing approval: fixture source or policy changed')
            digest = status.get('digest', '')
            scan = status.get('scan', {})
            if not re.fullmatch(r'sha256:[0-9a-f]{64}', digest) or scan.get('result') != 'Passed':
                continue
            if scan.get('hasExecutableCode'):
                raise SystemExit('Refusing approval: executable content detected')
            expiry = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(days=args.days)
            items.append({'apiVersion': 'ai.aenix.io/v1alpha1', 'kind': 'ModelApproval',
                          'metadata': {'name': name + '-stand-' + digest[7:19] + '-' + expiry.strftime('%Y%m%d'), 'namespace': 'tenant-aiprov',
                                       'annotations': {'ai.aenix.io/managed-by': 'gitops'}},
                          'spec': {'model': {'kind': 'ClusterModel', 'name': name}, 'digest': digest,
                                   'approvedBy': 'provider/stand-acceptance', 'trustRemoteCode': False,
                                   'reason': 'Pinned acceptance fixture; successful independent model scan',
                                   'expiresAt': expiry.isoformat().replace('+00:00', 'Z')}})
            del pending[name]
        if pending:
            time.sleep(10)
    if pending:
        raise SystemExit('Scanned fixture digests unavailable: ' + ', '.join(pending))
    args.output.write_text(json.dumps({'apiVersion': 'v1', 'kind': 'List', 'items': items}, indent=2) + '\n')
    print('Generated two digest-bound approvals; commit and reconcile with Flux to activate')


if __name__ == '__main__':
    main()
