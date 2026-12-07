#!/usr/bin/env python3
"""Observe retirement of a frozen Qdrant mTLS client identity; never mutate peers."""
import argparse
import datetime
import hashlib
import json
import os
import re
import signal
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.request

from workbench import NoRedirect
from workbench_mlflow_recovery import deadline, private_file
import workbench_qdrant_rotation as rotation

# Local server-certificate verification failures never belong to this set.
CLIENT_REJECTIONS = {'TLSV1_ALERT_UNKNOWN_CA', 'SSLV3_ALERT_BAD_CERTIFICATE',
                     'SSLV3_ALERT_CERTIFICATE_UNKNOWN', 'TLSV1_ALERT_ACCESS_DENIED',
                     'TLSV13_ALERT_CERTIFICATE_REQUIRED'}


def valid_certificates(pem, now):
    blocks = re.findall(rb'-----BEGIN CERTIFICATE-----\s+[A-Za-z0-9+/=\s]+?-----END CERTIFICATE-----', pem)
    if not blocks or re.sub(rb'\s+', b'', b''.join(blocks)) != re.sub(rb'\s+', b'', pem):
        raise ValueError('certificate-only PEM required')
    fingerprints = []
    for block in blocks:
        result = subprocess.run(['openssl', 'x509', '-noout', '-startdate', '-enddate'],
                                input=block, capture_output=True, check=True, timeout=5,
                                env={**os.environ, 'LC_ALL': 'C'})
        if len(result.stdout) > 512:
            raise ValueError('invalid certificate dates')
        values = dict(line.split('=', 1) for line in result.stdout.decode('ascii').splitlines())
        dates = [datetime.datetime.strptime(values[key], '%b %d %H:%M:%S %Y %Z')
                 .replace(tzinfo=datetime.timezone.utc).timestamp() for key in ('notBefore', 'notAfter')]
        if dates[0] > now or dates[1] - now < 960:
            raise ValueError('certificate must remain valid throughout the drill')
        fingerprints.append(hashlib.sha256(ssl.PEM_cert_to_DER_cert(block.decode('ascii'))).hexdigest())
    if len(set(fingerprints)) != len(fingerprints):
        raise ValueError('duplicate certificate in PEM')
    return fingerprints


def validate(config):
    common = {'fixture', 'tenant', 'knowledge_base', 'collection', 'dimensions', 'points', 'peers'}
    files = {'api_key_file', 'ca_file', 'old_cert_file', 'old_client_key_file', 'new_cert_file', 'new_client_key_file'}
    if set(config) != common | files or any(not isinstance(config[key], str) or not 0 < len(config[key]) <= 2048 for key in files):
        raise ValueError('invalid TLS rotation configuration')
    projected = {key: config[key] for key in common}
    projected.update(old_key_file=config['api_key_file'], new_key_file=config['api_key_file'],
                     cert_file=config['old_cert_file'], client_key_file=config['old_client_key_file'], ca_file=config['ca_file'])
    return rotation.validate(projected)


class Probe(rotation.Probe):
    def __init__(self, config):
        self.config = validate(config)
        key = private_file(config['api_key_file'], 8192).decode().strip()
        if not key or any(ord(char) < 33 or ord(char) > 126 for char in key):
            raise ValueError('valid unchanged API key required')
        self.keys = {'old': key, 'new': key}
        ca = private_file(config['ca_file'], 32768)
        now = time.time()
        valid_certificates(ca, now)
        fingerprints, self.openers = {}, {}
        for kind in ('old', 'new'):
            certificate = private_file(config[kind + '_cert_file'], 32768)
            private_key = private_file(config[kind + '_client_key_file'], 32768)
            chain = valid_certificates(certificate, now)
            if len(chain) < 2:
                raise ValueError('complete client certificate chain including root required')
            fingerprints[kind] = chain[0]
            context = ssl.create_default_context(cadata=ca.decode('ascii'))
            context.minimum_version = ssl.TLSVersion.TLSv1_2
            # Freeze bytes without spilling private keys to disk. OpenSSL's
            # filename API reads Linux memory-backed descriptors through procfs.
            descriptors = []
            try:
                for data in (certificate, private_key):
                    descriptor = os.memfd_create('workbench-tls-identity', flags=os.MFD_CLOEXEC)
                    descriptors.append(descriptor)
                    os.fchmod(descriptor, 0o600)
                    with os.fdopen(os.dup(descriptor), 'wb') as handle:
                        handle.write(data)
                    os.lseek(descriptor, 0, os.SEEK_SET)
                context.load_cert_chain(*(f'/proc/self/fd/{descriptor}' for descriptor in descriptors))
            finally:
                for descriptor in descriptors:
                    os.close(descriptor)
            self.openers[kind] = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect(),
                                                           urllib.request.HTTPSHandler(context=context))
        if fingerprints['old'] == fingerprints['new']:
            raise ValueError('distinct client certificates required')

    def open_request(self, kind, request):
        return self.openers[kind].open(request, timeout=15)

    def read(self, peer, kind, suffix, body):
        try:
            result = super().read(peer, kind, suffix, body)
        except (ssl.SSLError, urllib.error.URLError) as error:
            cause = error.reason if isinstance(error, urllib.error.URLError) else error
            if isinstance(cause, ssl.SSLError) and getattr(cause, 'reason', None) in CLIENT_REJECTIONS:
                return None
            raise
        if result is None:
            raise ValueError('API-key denial cannot prove TLS identity retirement')
        return result


def main():
    flags = argparse.ArgumentParser(description=__doc__)
    flags.add_argument('--config', required=True)
    options = flags.parse_args()
    signal.signal(signal.SIGALRM, deadline)
    signal.alarm(900)
    try:
        config = json.loads(private_file(options.config, 65536))
        probe = Probe(config)
        def emit(value):
            print(json.dumps({**value, 'scenario': 'S3-Qdrant-client-TLS-rotation'}), flush=True)
        result = rotation.exercise(probe.config, probe, ready=emit)
        result.pop('certificate_and_encryption_key_rotation')
        result.update(scenario='S3-Qdrant-client-TLS-rotation', api_and_storage_key_rotation='not_tested',
                      certificate_validity_margin_seconds=960)
        print(json.dumps(result))
    except Exception:
        print(json.dumps({'scenario': 'S3-Qdrant-client-TLS-rotation', 'passed': False}), file=sys.stderr)
        return 1
    finally:
        signal.alarm(0)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
