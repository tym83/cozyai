#!/usr/bin/env python3
"""Read-only E6 placement/PVC/idle-removal observer for one dedicated notebook."""
import argparse
import json
import re
import signal
import subprocess
import sys
import time

from workbench_mlflow_recovery import deadline, private_file


def validate(config):
    fields = {'context', 'namespace', 'pod', 'container', 'image', 'gpu_resource',
              'gpu_count', 'node_selector', 'storage_class', 'idle_seconds'}
    if set(config) != fields:
        raise ValueError('invalid notebook observation configuration')
    for field in fields - {'gpu_count', 'idle_seconds', 'node_selector'}:
        if not isinstance(config[field], str) or not 0 < len(config[field]) <= 512:
            raise ValueError('bounded strings required')
    if (not re.fullmatch(r'tenant-workbench-e2e-[a-z0-9-]{1,40}', config['namespace'])
            or not re.fullmatch(r'[a-z0-9][a-z0-9.-]{0,252}', config['pod'])
            or not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,62}', config['container'])
            or not re.fullmatch(r'[^\s@]+@sha256:[a-f0-9]{64}', config['image'])
            or not re.fullmatch(r'[a-z0-9.-]+/[A-Za-z0-9_.-]+', config['gpu_resource'])
            or type(config['gpu_count']) is not int or not 1 <= config['gpu_count'] <= 8
            or type(config['idle_seconds']) is not int or not 60 <= config['idle_seconds'] <= 86400):
        raise ValueError('dedicated digest-pinned GPU fixture required')
    selector = config['node_selector']
    if (not isinstance(selector, dict) or not 1 <= len(selector) <= 32
            or any(not isinstance(key, str) or not isinstance(value, str)
                   or not key or len(key) > 253 or not value or len(value) > 63
                   for key, value in selector.items())):
        raise ValueError('bounded GPUClass node selector required')
    return config


def placement(config, pod, node, claims):
    metadata, spec = pod['metadata'], pod['spec']
    labels = metadata.get('labels', {})
    if (metadata['name'] != config['pod'] or metadata['namespace'] != config['namespace']
            or not metadata.get('uid') or metadata.get('deletionTimestamp')
            or labels.get('ai.aenix.io/tenant') != config['namespace']
            or labels.get('ai.aenix.io/managed') != 'true'
            or labels.get('ai.aenix.io/product') != 'gpupod'
            or spec.get('automountServiceAccountToken') is not False
            or pod.get('status', {}).get('phase') != 'Running'
            or not any(item.get('type') == 'Ready' and item.get('status') == 'True'
                       for item in pod['status'].get('conditions', []))):
        raise AssertionError('ready managed notebook baseline required')
    if (node['metadata']['name'] != spec.get('nodeName') or not node['metadata'].get('uid')
            or not any(item.get('type') == 'Ready' and item.get('status') == 'True'
                       for item in node.get('status', {}).get('conditions', []))):
        raise AssertionError('ready scheduled AppCluster node required')
    for key, value in config['node_selector'].items():
        if spec.get('nodeSelector', {}).get(key) != value or node['metadata'].get('labels', {}).get(key) != value:
            raise AssertionError('GPUClass placement mismatch')
    containers = spec['containers']
    selected = [item for item in containers if item['name'] == config['container']]
    if len(selected) != 1 or selected[0]['image'] != config['image']:
        raise AssertionError('pinned profile image mismatch')
    for item in containers + spec.get('initContainers', []):
        expected = config['gpu_count'] if item is selected[0] else 0
        for field in ('requests', 'limits'):
            value = item.get('resources', {}).get(field, {}).get(config['gpu_resource'], '0')
            if str(value) != str(expected):
                raise AssertionError('GPU resource request/limit mismatch')
    names = [item['persistentVolumeClaim']['claimName'] for item in spec.get('volumes', []) if 'persistentVolumeClaim' in item]
    if len(names) != 1 or set(claims) != set(names):
        raise AssertionError('one dedicated notebook PVC required')
    identities = {}
    for name, claim in claims.items():
        if (claim['metadata']['name'] != name or claim['metadata']['namespace'] != config['namespace']
                or not claim['metadata'].get('uid') or claim['metadata'].get('deletionTimestamp')
                or claim.get('status', {}).get('phase') != 'Bound'
                or claim['spec'].get('storageClassName') != config['storage_class']):
            raise AssertionError('bound encrypted-class PVC required')
        identities[name] = claim['metadata']['uid']
    return metadata['uid'], identities


def exercise(config, get, clock=time.monotonic, pause=time.sleep, emit=lambda _value: None):
    validate(config)
    pod = get('pod', config['pod'])
    if not pod:
        raise AssertionError('initial notebook missing')
    claims = {item['persistentVolumeClaim']['claimName']: get('pvc', item['persistentVolumeClaim']['claimName'])
              for item in pod['spec'].get('volumes', []) if 'persistentVolumeClaim' in item}
    node = get('node', pod['spec']['nodeName'])
    identity, retained = placement(config, pod, node, claims)
    started = clock()
    limit = config['idle_seconds'] + 120
    absent = 0
    emit({'scenario': 'E6-notebook-idle', 'phase': 'placement_verified', 'deadline_seconds': limit})
    while clock() - started < limit:
        current = get('pod', config['pod'])
        current_node = get('node', pod['spec']['nodeName'])
        if (not current_node or current_node['metadata'].get('uid') != node['metadata']['uid']
                or not any(item.get('type') == 'Ready' and item.get('status') == 'True'
                           for item in current_node.get('status', {}).get('conditions', []))):
            raise AssertionError('node replacement or outage cannot prove idle removal')
        if current is None:
            for name, expected in retained.items():
                claim = get('pvc', name)
                if (not claim or claim['metadata'].get('uid') != expected
                        or claim['metadata'].get('deletionTimestamp')
                        or claim.get('status', {}).get('phase') != 'Bound'
                        or claim['spec'].get('storageClassName') != config['storage_class']):
                    raise AssertionError('notebook storage removed or replaced')
            elapsed = clock() - started
            if elapsed >= limit:
                raise TimeoutError('idle-removal deadline exceeded')
            absent += 1
            if absent < 2:
                pause(1)
                continue
            return {'scenario': 'E6-notebook-idle', 'passed': True, 'gpu_count': config['gpu_count'],
                    'removal_seconds': round(elapsed, 3), 'deadline_seconds': limit, 'retained_pvcs': len(retained),
                    'writes': 0, 'consecutive_absent_observations': absent,
                    'timer_origin': 'placement_verified_before_activity_stops',
                    'deletion_cause': 'requires_hub_audit_evidence',
                    'storage_encryption': 'requires_storage_provider_evidence'}
        if (absent or current['metadata'].get('uid') != identity
                or (current.get('status', {}).get('phase') in ('Failed', 'Succeeded')
                    and not current['metadata'].get('deletionTimestamp'))
                or current.get('status', {}).get('reason') in ('Evicted', 'NodeLost')
                or current['spec'] != pod['spec']):
            raise AssertionError('replacement, failed workload or changed notebook spec')
        pause(1)
    raise TimeoutError('idle-removal deadline exceeded')


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument('--config', required=True)
    options = flags.parse_args()
    try:
        config = validate(json.loads(private_file(options.config, 65536)))
        signal.signal(signal.SIGALRM, deadline)
        signal.alarm(config['idle_seconds'] + 130)
        def get(resource, name):
            if resource not in ('pod', 'pvc', 'node') or not re.fullmatch(r'[a-z0-9][a-z0-9.-]{0,252}', name):
                raise ValueError('invalid observation target')
            args = ['kubectl', '--context', config['context'], '--request-timeout=5s']
            if resource != 'node': args += ['--namespace', config['namespace']]
            result = subprocess.run(args + ['get', resource, name, '--ignore-not-found=true', '-o', 'json'],
                                    check=True, capture_output=True, timeout=10)
            if len(result.stdout) > 1024 * 1024: raise ValueError('oversized Kubernetes response')
            return json.loads(result.stdout) if result.stdout.strip() else None
        result = exercise(config, get, emit=lambda value: print(json.dumps(value), flush=True))
        print(json.dumps(result))
    except Exception:
        print(json.dumps({'scenario': 'E6-notebook-idle', 'passed': False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
