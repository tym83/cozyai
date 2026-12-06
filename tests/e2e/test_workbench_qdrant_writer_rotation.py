import copy
import io
import json
import ssl
import unittest
import urllib.error
from unittest.mock import MagicMock, Mock, patch

import workbench_qdrant_writer_rotation as driver
import workbench_qdrant_recovery as recovery
import test_workbench_qdrant_recovery as recovery_tests


def fixture():
    config = recovery_tests.QdrantRecoveryTests().config()
    config = {key: config[key] for key in ('fixture', 'tenant', 'knowledge_base', 'collection', 'dimensions', 'points')}
    config.update(collection='workbench_e2e_rotation', peers=['https://peer1.example', 'https://peer2.example', 'https://peer3.example'],
                  old_key_file='old', new_key_file='new', reader_key_file='reader', cert_file='client.crt', client_key_file='client.key',
                  proof_point_id='00000000-0000-4000-8000-000000000001')
    values = recovery_tests.QdrantRecoveryTests().responses()[:3]
    values[2]['points'][0]['vector'] = [1, 0]
    iterator = iter(values)
    snapshot = recovery.snapshot(config, 'source', lambda *_args: next(iterator))
    probe = driver.Probe.__new__(driver.Probe)
    probe.config = driver.validate(config)
    probe.keys = {'old': 'old-material', 'new': 'new-material', 'reader': 'reader-material'}
    probe.proof_id, probe.proof, probe.expected = config['proof_point_id'], None, {}
    probe.snapshot = None
    probe.attempts = probe.completed = probe.reader_snapshots = 0
    return config, probe, snapshot


class WriterRotationTests(unittest.TestCase):
    def test_reader_must_be_distinct_and_frozen(self):
        for reader in (b'old-material', b'new-material', b'', b'reader-material'):
            config, *_ = fixture()
            with patch.object(driver.rotation, 'private_file', side_effect=[b'old-material', b'new-material', b'private-key']), \
                    patch.object(driver.rotation.ssl, 'create_default_context'), \
                    patch.object(driver.rotation.urllib.request, 'build_opener'), \
                    patch.object(driver, 'private_file', return_value=reader):
                if reader == b'reader-material':
                    probe = driver.Probe(config)
                    config['reader_key_file'] = 'changed-file'
                    self.assertEqual(probe.keys['reader'], 'reader-material')
                else:
                    with self.assertRaises(ValueError): driver.Probe(config)

    def test_rotation_checks_write_authority_reader_and_frozen_data(self):
        for mode in ('success', 'new-readonly', 'old-write-allowed', 'reader-denied', 'changed-acl'):
            with self.subTest(mode=mode):
                config, probe, snapshot = fixture()
                state = {'ready': False, 'time': 0, 'writes': 0}
                def read(_self, peer, kind):
                    current = copy.deepcopy(snapshot)
                    if state['ready'] and mode == 'reader-denied' and kind == 'reader': return {'state': 'denied'}
                    if state['ready'] and mode == 'changed-acl': current['points'][probe.proof_id]['payload']['groups'] = ['/other']
                    if kind != 'reader' and (kind == 'old') == state['ready']: return {'state': 'denied'}
                    return {'state': 'allowed', 'peer_id': config['peers'].index(peer) + 1,
                            'members': {'1', '2', '3'}, 'snapshot': current}
                def write(peer, kind):
                    self.assertEqual(probe.proof, {'id': probe.proof_id, **snapshot['points'][probe.proof_id]})
                    state['writes'] += 1
                    if mode == 'new-readonly' and kind == 'new': return 'denied'
                    if mode == 'old-write-allowed' and kind == 'old': return 'allowed'
                    return 'allowed' if (kind == 'new') == state['ready'] else 'denied'
                probe.write = Mock(side_effect=write)
                def run():
                    return driver.rotation.exercise(probe.config, probe, clock=lambda: state['time'],
                        pause=lambda _seconds: state.update(time=state['time'] + 300),
                        ready=lambda _value: state.update(ready=True))
                with patch.object(driver.rotation.Probe, '__call__', new=read):
                    if mode == 'success':
                        self.assertTrue(run()['passed'])
                        self.assertEqual(state['writes'], 18)
                        self.assertEqual(probe.reader_snapshots, 18)
                    else:
                        with self.assertRaises((AssertionError, TimeoutError)): run()
                        if mode in ('reader-denied', 'changed-acl'): self.assertEqual(state['writes'], 6)

    def test_write_transport_is_exact_bounded_and_requires_completion(self):
        config, probe, snapshot = fixture()
        probe.proof = {'id': probe.proof_id, **copy.deepcopy(snapshot['points'][probe.proof_id])}
        response = MagicMock()
        response.__enter__.return_value = response
        response.status = 200
        response.read.return_value = b'{"status":"ok","result":{"status":"completed","operation_id":0}}'
        probe.opener = Mock()
        probe.opener.open.return_value = response
        original = copy.deepcopy(probe.proof)
        self.assertEqual(probe.write(config['peers'][0], 'old'), 'allowed')
        request = probe.opener.open.call_args.args[0]
        self.assertEqual(request.get_method(), 'PUT')
        self.assertEqual(request.full_url, 'https://peer1.example/collections/workbench_e2e_rotation/points?wait=true&ordering=strong')
        self.assertEqual(request.get_header('Api-key'), 'old-material')
        self.assertEqual(json.loads(request.data), {'points': [original]})
        self.assertEqual(probe.proof, original)
        self.assertEqual(probe.opener.open.call_args.kwargs['timeout'], 15)
        response.read.assert_called_once_with(1024 * 1024 + 1)
        self.assertEqual((probe.attempts, probe.completed), (1, 1))
        response.read.return_value = b'{"status":"ok","result":{"status":"acknowledged","operation_id":1}}'
        with self.assertRaises(AssertionError): probe.write(config['peers'][0], 'old')
        self.assertEqual(probe.completed, 1)
        for status, expected in ((401, 'denied'), (403, 'denied'), (503, 'unavailable'), (500, None), (429, None)):
            body = io.BytesIO(b'private error')
            probe.opener.open.side_effect = urllib.error.HTTPError('https://peer.example', status, 'private', {}, body)
            if expected: self.assertEqual(probe.write(config['peers'][0], 'old'), expected)
            else:
                with self.assertRaises(ValueError): probe.write(config['peers'][0], 'old')
            self.assertTrue(body.closed)
        probe.opener.open.side_effect = urllib.error.URLError(ssl.SSLCertVerificationError('server trust'))
        with self.assertRaises(urllib.error.URLError): probe.write(config['peers'][0], 'old')
        probe.attempts = 1200
        probe.opener.reset_mock()
        with self.assertRaises(ValueError): probe.write(config['peers'][0], 'old')
        probe.opener.open.assert_not_called()

    def test_wrong_or_missing_proof_never_writes(self):
        for mode in ('missing', 'not-unit-basis'):
            config, probe, snapshot = fixture()
            if mode == 'missing': snapshot['points'].clear()
            else: snapshot['points'][probe.proof_id]['vector'] = [0.5, 0.5]
            probe.write = Mock()
            with patch.object(driver.rotation.Probe, '__call__', return_value={'state': 'allowed', 'snapshot': snapshot}):
                with self.assertRaises(AssertionError): probe(config['peers'][0], 'old')
            probe.write.assert_not_called()
        for key, value in (('collection', 'production'), ('proof_point_id', '../escape'), ('reader_key_file', '')):
            config, *_ = fixture()
            config[key] = value
            with self.assertRaises(ValueError): driver.validate(config)

    def test_new_peer_snapshot_drift_stops_before_write(self):
        config, probe, snapshot = fixture()
        first = {'state': 'allowed', 'peer_id': 1, 'members': {'1', '2', '3'}, 'snapshot': snapshot}
        second = copy.deepcopy(first)
        second['peer_id'] = 2
        second['snapshot']['params']['shard_number'] = 99
        probe.write = Mock(return_value='allowed')
        with patch.object(driver.rotation.Probe, '__call__', side_effect=[first, first, second]):
            self.assertEqual(probe(config['peers'][0], 'old')['state'], 'allowed')
            with self.assertRaises(AssertionError): probe(config['peers'][1], 'old')
        self.assertEqual(probe.write.call_count, 1)
