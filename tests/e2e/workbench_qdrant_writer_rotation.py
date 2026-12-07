#!/usr/bin/env python3
"""Rotate fixture writer keys with bounded identical-point upserts and reader checks."""
import argparse
import copy
import http.client
import json
import re
import signal
import sys
import urllib.error
import urllib.request
import uuid

from workbench_mlflow_recovery import deadline, private_file
import workbench_qdrant_rotation as rotation


def validate(config):
    if not {'reader_key_file', 'proof_point_id'} <= set(config):
        raise ValueError('reader and proof-point binding required')
    projected = {key: value for key, value in config.items() if key not in ('reader_key_file', 'proof_point_id')}
    rotation.validate(projected)
    if (not re.fullmatch(r'workbench_e2e_[a-z0-9_]{1,80}', config['collection'])
            or not isinstance(config['proof_point_id'], str)
            or str(uuid.UUID(config['proof_point_id'])) != config['proof_point_id']
            or not isinstance(config['reader_key_file'], str) or not 0 < len(config['reader_key_file']) <= 2048):
        raise ValueError('dedicated writer fixture required')
    return projected


class Probe(rotation.Probe):
    def __init__(self, config):
        super().__init__(validate(config))
        reader = private_file(config['reader_key_file'], 8192).decode().strip()
        if not reader or any(ord(char) < 33 or ord(char) > 126 for char in reader) or reader in self.keys.values():
            raise ValueError('distinct unchanged reader key required')
        self.keys['reader'] = reader
        self.proof_id = config['proof_point_id']
        self.proof = None
        self.snapshot = None
        self.expected = {}
        self.attempts = self.completed = self.reader_snapshots = 0

    def write(self, peer, kind):
        if peer not in self.config['peers'] or kind not in ('old', 'new') or self.proof is None or self.attempts >= 1200:
            raise ValueError('unapproved or excessive fixture write')
        payload = json.dumps({'points': [self.proof]}, allow_nan=False).encode()
        if len(payload) > 8 * 1024 * 1024:
            raise ValueError('oversized fixture write')
        request = urllib.request.Request(peer.rstrip('/') + '/collections/' + self.config['collection'] +
                                         '/points?wait=true&ordering=strong', data=payload, method='PUT',
                                         headers={'api-key': self.keys[kind], 'Content-Type': 'application/json'})
        self.attempts += 1
        try:
            with self.open_request(kind, request) as response:
                if response.status != 200:
                    raise ValueError('fixture write failed')
                raw = response.read(1024 * 1024 + 1)
                if len(raw) > 1024 * 1024:
                    raise ValueError('oversized write response')
        except urllib.error.HTTPError as error:
            status = error.code
            error.close()
            if status in (401, 403): return 'denied'
            if status == 503: return 'unavailable'
            raise ValueError('fixture write failed') from None
        except urllib.error.URLError as error:
            if isinstance(error.reason, (ConnectionRefusedError, ConnectionResetError, TimeoutError)):
                return 'unavailable'
            raise
        except (ConnectionRefusedError, ConnectionResetError, TimeoutError, http.client.RemoteDisconnected):
            return 'unavailable'
        value = json.loads(raw)
        result = value.get('result', {})
        if (value.get('status') != 'ok' or result.get('status') != 'completed'
                or type(result.get('operation_id')) is not int or result['operation_id'] < 0):
            raise AssertionError('completed write response required')
        self.completed += 1
        return 'allowed'

    def __call__(self, peer, kind):
        if kind not in ('old', 'new'):
            raise ValueError('writer identity required')
        reader = super().__call__(peer, 'reader')
        if reader['state'] == 'unavailable':
            return reader
        if reader['state'] != 'allowed':
            raise AssertionError('unchanged reader authorization failed')
        self.reader_snapshots += 1
        if self.snapshot is None:
            self.snapshot = copy.deepcopy(reader['snapshot'])
        if reader['snapshot'] != self.snapshot:
            raise AssertionError('fixture data changed across peers')
        if peer in self.expected and reader != self.expected[peer]:
            raise AssertionError('reader identity or fixture data changed')
        content = reader['snapshot']['points'].get(self.proof_id)
        if content is None or content['vector'] != [1] + [0] * (self.config['dimensions'] - 1):
            raise AssertionError('existing public unit-basis proof point required')
        candidate = {'id': self.proof_id, **content}
        if self.proof is None:
            self.proof = copy.deepcopy(candidate)
        if candidate != self.proof:
            raise AssertionError('proof payload or ACL changed')
        self.expected.setdefault(peer, copy.deepcopy(reader))
        observed = super().__call__(peer, kind)
        if observed['state'] == 'allowed' and observed != reader:
            raise AssertionError('writer and reader snapshots disagree')
        if observed['state'] == 'unavailable':
            return observed
        written = self.write(peer, kind)
        if written == 'unavailable':
            return {'state': 'unavailable'}
        if observed['state'] == 'allowed' and written == 'allowed':
            return observed
        if observed['state'] == 'denied' and written == 'denied':
            return {'state': 'denied'}
        return {'state': 'partial'}


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument('--config', required=True)
    options = flags.parse_args()
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(900)
    try:
        probe = Probe(json.loads(private_file(options.config, 65536)))
        def emit(value):
            print(json.dumps({**value, 'scenario': 'S3-Qdrant-writer-key-rotation'}), flush=True)
        result = rotation.exercise(probe.config, probe, ready=emit)
        result.pop('writes')
        result.update(scenario='S3-Qdrant-writer-key-rotation', write_attempts=probe.attempts,
                      completed_writes=probe.completed, reader_snapshots=probe.reader_snapshots,
                      new_or_deleted_points=0, acl_changes=0)
        print(json.dumps(result))
    except Exception:
        print(json.dumps({'scenario': 'S3-Qdrant-writer-key-rotation', 'passed': False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
