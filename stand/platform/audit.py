#!/usr/bin/env python3
"""Configure independent workload audit through the customer Flux releases."""
import json
import os
import subprocess

K = ['kubectl', '--kubeconfig', os.path.expanduser('~/workshop.txt'),
     '--context', 'admin@workshop', '--request-timeout=30s']
NAME = 'cozyai-e2e-audit'
POLICY = """apiVersion: audit.k8s.io/v1
kind: Policy
omitStages: [RequestReceived, ResponseStarted]
omitManagedFields: true
rules:
  - level: RequestResponse
    verbs: [create, update, patch, delete]
    resources:
      - group: ""
        resources: [pods, pods/status, nodes, nodes/status]
      - group: kubevirt.io
        resources: [virtualmachineinstances, virtualmachineinstances/status]
  - level: None
"""


def kube(namespace, args, value=None):
    if namespace not in ('tenant-aicust1', 'tenant-aicust2'):
        raise ValueError('audit namespace outside allowlist')
    return subprocess.check_output(K + ['-n', namespace] + args,
        input=None if value is None else json.dumps(value).encode(), timeout=60)


def configure(namespace):
    release = json.loads(kube(namespace, ['get', 'helmrelease', 'computeplane-cluster', '-o', 'json']))
    control = json.loads(kube(namespace, ['get', 'kamajicontrolplane', 'computeplane-cluster', '-o', 'json']))
    spec = control['spec']
    api = spec.get('apiServer', {})
    args = [a for a in api.get('extraArgs', []) if not a.startswith('--audit-')]
    existing_audit = [a for a in api.get('extraArgs', []) if a.startswith('--audit-')]
    desired_audit = ['--audit-log-path=-', '--audit-policy-file=/etc/cozyai-audit/policy.yaml',
                     '--audit-log-mode=blocking']
    if existing_audit and set(existing_audit) != set(desired_audit):
        raise RuntimeError('existing audit configuration differs; refusing to replace it')
    mounts = [m for m in api.get('extraVolumeMounts', []) if m['name'] != NAME]
    mounts.append({'name': NAME, 'mountPath': '/etc/cozyai-audit', 'readOnly': True})
    volumes = [v for v in spec.get('deployment', {}).get('extraVolumes', []) if v['name'] != NAME]
    volumes.append({'name': NAME, 'configMap': {'name': NAME}})
    operations = [
        {'op': 'add', 'path': '/spec/apiServer/extraArgs', 'value': args + desired_audit},
        {'op': 'add', 'path': '/spec/apiServer/extraVolumeMounts', 'value': mounts},
        {'op': 'add', 'path': '/spec/deployment/extraVolumes', 'value': volumes},
    ]
    # Validate against this stand's actual CRD before changing the Helm release.
    checked = json.loads(kube(namespace, ['patch', 'kamajicontrolplane', 'computeplane-cluster',
        '--type=json', '--dry-run=server', '-p', json.dumps(operations), '-o', 'json']))
    if checked['spec']['apiServer'].get('extraArgs') != args + desired_audit:
        raise RuntimeError('control-plane API pruned requested audit flags')
    config = {'apiVersion': 'v1', 'kind': 'ConfigMap',
        'metadata': {'name': NAME, 'namespace': namespace,
            'annotations': {'ai.aenix.io/managed-by': 'gitops'}},
        'data': {'policy.yaml': POLICY}}
    kube(namespace, ['apply', '--validate=false', '-f', '-'], config)
    # Use chart values: the chart's OIDC cleanup hook also writes extraArgs.
    # A post-renderer on only the KCP would be silently undone by that hook.
    previous = release['spec'].get('postRenderers', [])
    renderers = [r for r in previous if '/etc/cozyai-audit/policy.yaml' not in json.dumps(r)]
    values = release['spec'].get('values', {})
    before = json.dumps(values, sort_keys=True)
    api_values = values.setdefault('controlPlane', {}).setdefault('apiServer', {})
    api_values['extraArgs'] = args + desired_audit
    api_values['extraVolumeMounts'] = mounts
    extra = [v for v in api_values.get('extraVolumes', []) if v['name'] != NAME]
    extra.append({'name': NAME, 'configMap': {'name': NAME}})
    api_values['extraVolumes'] = extra
    if json.dumps(values, sort_keys=True) == before and renderers == previous:
        print(namespace + ': audit chart values already configured')
        return
    operations = [
        {'op': 'test', 'path': '/metadata/resourceVersion',
         'value': release['metadata']['resourceVersion']},
        {'op': 'add', 'path': '/spec/values', 'value': values},
    ]
    if renderers != previous:
        operations.append({'op': 'add', 'path': '/spec/postRenderers', 'value': renderers})
    kube(namespace, ['patch', 'helmrelease', 'computeplane-cluster',
        '--type=json', '-p', json.dumps(operations), '-o', 'name'])
    print(namespace + ': audit configuration handed to Flux')


if __name__ == '__main__':
    for tenant in ('tenant-aicust1', 'tenant-aicust2'):
        configure(tenant)
