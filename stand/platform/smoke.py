#!/usr/bin/env python3
"""Check every backend from root ingress, then check verified public HTTPS."""
import argparse
import json
import os
import subprocess
import sys
import urllib.request

KUBECTL = ['kubectl', '--kubeconfig', os.path.expanduser('~/workshop.txt'),
           '--context', 'admin@workshop', '--request-timeout=20s']


def valid_body(raw, component):
    try:
        value = json.loads(raw)
    except (ValueError, TypeError):
        return False
    return isinstance(value, dict) and value.get('component') == component and value.get('status') == 'ok'


def kube(namespace, *args):
    # Root access is exclusively the lead-authorized ingress reachability probe.
    if namespace not in ('cozy-ai', 'tenant-root'):
        raise ValueError('namespace outside smoke allowlist')
    return subprocess.check_output(KUBECTL + ['-n', namespace] + list(args), timeout=30)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--components', nargs='+', default=['serverless', 'meter', 'gateway'])
    parser.add_argument('--output')
    args = parser.parse_args()
    controllers = json.loads(kube('tenant-root', 'get', '--raw', '/api/v1/namespaces/tenant-root/pods?labelSelector=cozystack.io%2Fservice%3Dingress'))['items']
    if not controllers:
        raise RuntimeError('No root ingress controllers found')
    observations = []
    for component in args.components:
        pods = json.loads(kube('cozy-ai', 'get', '--raw', '/api/v1/namespaces/cozy-ai/pods?labelSelector=app.kubernetes.io%2Fname%3Dcozyai-' + component))['items']
        if not pods:
            raise RuntimeError('No pods for ' + component)
        for controller in controllers:
            for pod in pods:
                address = pod.get('status', {}).get('podIP')
                if not address:
                    raise RuntimeError('Unscheduled backend ' + pod['metadata']['name'])
                raw = kube('tenant-root', 'exec', controller['metadata']['name'], '--',
                           'curl', '--fail', '--silent', '--show-error', '--max-time', '10',
                           'http://' + address + ':8081/healthz')
                observations.append({'component': component, 'from': controller['metadata']['name'],
                                     'backend': pod['metadata']['name'], 'identityValid': valid_body(raw, component)})
        with urllib.request.urlopen('https://ai.workshop.aenix.io/healthz/' + component, timeout=20) as response:
            observations.append({'component': component, 'from': 'public-https',
                                 'identityValid': response.status == 200 and valid_body(response.read(4096), component)})
    text = json.dumps(observations, indent=2) + '\n'
    if args.output:
        with open(args.output, 'w') as output:
            output.write(text)
    print(text)
    return 0 if observations and all(o['identityValid'] for o in observations) else 1


if __name__ == '__main__':
    sys.exit(main())
