import copy
import unittest

import workbench_notebook_idle as driver


def fixture():
    config = {'context': 'fixture-appcluster', 'namespace': 'tenant-workbench-e2e-bank',
              'pod': 'jupyter-alice', 'container': 'notebook', 'image': 'registry/notebook@sha256:' + 'a' * 64,
              'gpu_resource': 'nvidia.com/gpu', 'gpu_count': 1, 'node_selector': {'gpu-class': 'fixture'},
              'storage_class': 'encrypted', 'idle_seconds': 60}
    pod = {'metadata': {'name': config['pod'], 'namespace': config['namespace'], 'uid': 'pod-uid',
                        'labels': {'ai.aenix.io/tenant': config['namespace'], 'ai.aenix.io/managed': 'true',
                                   'ai.aenix.io/product': 'gpupod'}},
           'spec': {'automountServiceAccountToken': False, 'nodeName': 'gpu-node', 'nodeSelector': config['node_selector'],
                    'containers': [{'name': 'notebook', 'image': config['image'],
                                    'resources': {'requests': {'nvidia.com/gpu': '1'}, 'limits': {'nvidia.com/gpu': '1'}}}],
                    'volumes': [{'name': 'home', 'persistentVolumeClaim': {'claimName': 'home-alice'}}]},
           'status': {'phase': 'Running', 'conditions': [{'type': 'Ready', 'status': 'True'}]}}
    node = {'metadata': {'name': 'gpu-node', 'uid': 'node-uid', 'labels': config['node_selector']},
            'status': {'conditions': [{'type': 'Ready', 'status': 'True'}]}}
    claim = {'metadata': {'name': 'home-alice', 'namespace': config['namespace'], 'uid': 'claim-uid'},
             'spec': {'storageClassName': 'encrypted'}, 'status': {'phase': 'Bound'}}
    return config, pod, node, claim


class NotebookIdleTests(unittest.TestCase):
    def test_ready_profile_and_retained_pvc_removal(self):
        config, pod, node, claim = fixture()
        current, calls = [0.0], [0]
        def get(resource, _name):
            if resource == 'node': return copy.deepcopy(node)
            if resource == 'pvc': return copy.deepcopy(claim)
            calls[0] += 1
            result = copy.deepcopy(pod)
            if calls[0] == 3:
                result['metadata']['deletionTimestamp'] = 'fixture'
                result['status']['phase'] = 'Succeeded'
            return None if calls[0] > 3 else result
        result = driver.exercise(config, get, clock=lambda: current[0], pause=lambda seconds: current.__setitem__(0, current[0] + seconds))
        self.assertTrue(result['passed'])
        self.assertEqual(result['retained_pvcs'], 1)
        self.assertEqual(result['deadline_seconds'], 180)
        self.assertEqual(result['writes'], 0)
        self.assertEqual(result['consecutive_absent_observations'], 2)

    def test_bad_placement_rejected(self):
        for mode in ('gpu', 'image', 'selector', 'node-label', 'node-ready', 'pod-ready', 'pvc', 'identity', 'token'):
            with self.subTest(mode=mode):
                config, pod, node, claim = fixture()
                # Fixture selectors initially share a dict; detach actual observed data.
                pod, node = copy.deepcopy(pod), copy.deepcopy(node)
                if mode == 'gpu': pod['spec']['containers'][0]['resources']['limits']['nvidia.com/gpu'] = '2'
                elif mode == 'image': pod['spec']['containers'][0]['image'] = 'mutable:latest'
                elif mode == 'selector': pod['spec']['nodeSelector']['gpu-class'] = 'other'
                elif mode == 'node-label': node['metadata']['labels']['gpu-class'] = 'other'
                elif mode == 'node-ready': node['status']['conditions'] = []
                elif mode == 'pod-ready': pod['status']['conditions'] = []
                elif mode == 'pvc': claim['spec']['storageClassName'] = 'plain'
                elif mode == 'identity': pod['metadata']['labels']['ai.aenix.io/tenant'] = 'foreign'
                elif mode == 'token': pod['spec']['automountServiceAccountToken'] = True
                with self.assertRaises(AssertionError):
                    driver.placement(config, pod, node, {'home-alice': claim})

    def test_outage_replacement_loss_and_deadline_cannot_pass(self):
        for mode in ('pod-replaced', 'pod-failed', 'evicted', 'node-lost', 'pvc-lost', 'pvc-replaced', 'timeout', 'reappeared', 'api-error'):
            with self.subTest(mode=mode):
                config, pod, node, claim = fixture()
                current, pod_reads = [0.0], [0]
                def get(resource, _name):
                    if resource == 'node':
                        result = copy.deepcopy(node)
                        if mode == 'node-lost' and pod_reads[0] > 1: result['status']['conditions'] = []
                        return result
                    if resource == 'pvc':
                        if mode == 'pvc-lost' and pod_reads[0] > 1: return None
                        result = copy.deepcopy(claim)
                        if mode == 'pvc-replaced' and pod_reads[0] > 1: result['metadata']['uid'] = 'other'
                        return result
                    pod_reads[0] += 1
                    result = copy.deepcopy(pod)
                    if pod_reads[0] == 1: return result
                    if mode == 'api-error': raise OSError('API unavailable')
                    if mode == 'reappeared': return None if pod_reads[0] == 2 else result
                    if mode == 'pod-replaced': result['metadata']['uid'] = 'other'
                    elif mode == 'pod-failed': result['status']['phase'] = 'Failed'
                    elif mode == 'evicted': result['status']['reason'] = 'Evicted'
                    elif mode != 'timeout': return None
                    return result
                with self.assertRaises((AssertionError, TimeoutError, OSError)):
                    driver.exercise(config, get, clock=lambda: current[0], pause=lambda seconds: current.__setitem__(0, current[0] + seconds))

    def test_configuration_is_fixture_only_and_bounded(self):
        for key, value in (('namespace', 'tenant-bank'), ('image', 'image:latest'), ('gpu_count', True),
                           ('gpu_count', 9), ('idle_seconds', 0), ('node_selector', {}), ('extra', 'field')):
            config, *_ = fixture()
            config[key] = value
            with self.assertRaises(ValueError): driver.validate(config)
