import http.server
import json
import os
import pathlib
import ssl
import subprocess
import tempfile
import threading
import time
import unittest
import urllib.error
from unittest.mock import Mock, patch

import workbench_qdrant_tls_rotation as driver
import test_workbench_qdrant_recovery as recovery_tests


def command(*args):
    subprocess.run(['openssl', *args], check=True, capture_output=True, timeout=10)


class TLSRotationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.directory = tempfile.TemporaryDirectory()
        cls.root = pathlib.Path(cls.directory.name)
        (cls.root / 'extensions').write_text('basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=clientAuth,serverAuth\nsubjectAltName=DNS:localhost,IP:127.0.0.1\nsubjectKeyIdentifier=hash\nauthorityKeyIdentifier=keyid:always\n')
        for kind in ('old', 'new'):
            prefix = str(cls.root / kind)
            command('req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes',
                    '-days', '2', '-subj', '/CN=' + kind + '-fixture-ca', '-addext', 'basicConstraints=critical,CA:TRUE',
                    '-addext', 'keyUsage=critical,keyCertSign,cRLSign',
                    '-keyout', prefix + '-ca.key', '-out', prefix + '-ca.crt')
            command('req', '-new', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes',
                    '-subj', '/CN=localhost', '-keyout', prefix + '.key', '-out', prefix + '.csr')
            command('x509', '-req', '-in', prefix + '.csr', '-CA', prefix + '-ca.crt', '-CAkey', prefix + '-ca.key',
                    '-set_serial', '2', '-days', '2', '-extfile', str(cls.root / 'extensions'), '-out', prefix + '.crt')
            (cls.root / (kind + '-chain.crt')).write_bytes((cls.root / (kind + '.crt')).read_bytes() + (cls.root / (kind + '-ca.crt')).read_bytes())
        (cls.root / 'server-trust.crt').write_bytes((cls.root / 'old-ca.crt').read_bytes() + (cls.root / 'new-ca.crt').read_bytes())
        (cls.root / 'api-key').write_text('fixture-reader-key')
        for path in cls.root.iterdir(): path.chmod(0o600)

    @classmethod
    def tearDownClass(cls):
        cls.directory.cleanup()

    def config(self, peer='https://localhost:6333'):
        fixture = recovery_tests.QdrantRecoveryTests().config()
        config = {key: fixture[key] for key in ('fixture', 'tenant', 'knowledge_base', 'collection', 'points', 'dimensions')}
        config.update(peers=[peer, 'https://peer2.example', 'https://peer3.example'],
                      api_key_file=str(self.root / 'api-key'), ca_file=str(self.root / 'server-trust.crt'))
        for kind in ('old', 'new'):
            config[kind + '_cert_file'] = str(self.root / (kind + '-chain.crt'))
            config[kind + '_client_key_file'] = str(self.root / (kind + '.key'))
        return config

    def test_real_mutual_tls_handover_and_auth_denial_separation(self):
        fixture = recovery_tests.QdrantRecoveryTests()
        responses = [{"status": "enabled", "peer_id": 1, "peers": {"1": {}, "2": {}, "3": {}}}] + fixture.responses()[:3]
        paths = ['/cluster', '/collections/kb_fixture', '/collections/kb_fixture/points/count?consistency=all',
                 '/collections/kb_fixture/points/scroll?consistency=all']
        contexts = {}
        for kind in ('old', 'new'):
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(self.root / (kind + '-chain.crt'), self.root / (kind + '.key'))
            context.load_verify_locations(self.root / (kind + '-ca.crt'))
            context.verify_mode = ssl.CERT_REQUIRED
            contexts[kind] = context
        class Server(http.server.ThreadingHTTPServer):
            context = contexts['old']
            auth_status = 200
            def get_request(self):
                sock, address = super().get_request()
                try: return self.context.wrap_socket(sock, server_side=True), address
                except Exception:
                    sock.close()
                    raise
        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.rfile.read(int(self.headers.get('Content-Length', '0')))
                status = self.server.auth_status if self.headers.get('api-key') == 'fixture-reader-key' else 401
                payload = json.dumps({'status': 'ok', 'result': responses[paths.index(self.path)]}).encode()
                self.send_response(status)
                self.send_header('Content-Length', str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)
            do_POST = do_GET
            def log_message(self, *_args): pass
        server = Server(('127.0.0.1', 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        originals = {}
        try:
            config = self.config('https://127.0.0.1:' + str(server.server_port))
            probe = driver.Probe(config)
            peer = config['peers'][0]
            self.assertEqual(probe(peer, 'old')['state'], 'allowed')
            self.assertEqual(probe(peer, 'new'), {'state': 'denied'})
            # Replace the actual projected files after loading, including trust
            # and key material. The old probe must retain its original identity.
            for source, replacement in (('old_cert_file', pathlib.Path(config['new_cert_file']).read_bytes()),
                                        ('old_client_key_file', pathlib.Path(config['new_client_key_file']).read_bytes()),
                                        ('ca_file', b'invalid replacement trust'), ('api_key_file', b'replaced-key')):
                path = pathlib.Path(config[source])
                originals[path] = path.read_bytes()
                path.write_bytes(replacement)
            self.assertEqual(probe(peer, 'old')['state'], 'allowed')
            server.context = contexts['new']
            self.assertEqual(probe(peer, 'old'), {'state': 'denied'})
            self.assertEqual(probe(peer, 'new')['state'], 'allowed')
            server.auth_status = 401
            with self.assertRaises(ValueError): probe(peer, 'new')
        finally:
            for path, data in originals.items(): path.write_bytes(data)
            server.shutdown()
            server.server_close()
            thread.join(timeout=5)

    def test_certificate_validity_and_configuration_boundaries(self):
        pem = (self.root / 'old-chain.crt').read_bytes()
        self.assertEqual(len(driver.valid_certificates(pem, time.time())), 2)
        for invalid, now in ((pem, 0), (pem, time.time() + 3 * 86400), (b'not-pem', time.time()),
                             (pem + b'private-key-material', time.time()), (pem + pem, time.time())):
            with self.assertRaises(ValueError): driver.valid_certificates(invalid, now)
        config = self.config()
        config['new_cert_file'] = config['old_cert_file']
        config['new_client_key_file'] = config['old_client_key_file']
        with self.assertRaises(ValueError): driver.Probe(config)
        for mutate in (lambda c: c.update(api_key_file=''), lambda c: c.update(unexpected=True),
                       lambda c: c.update(peers=c['peers'][:2])):
            config = self.config()
            mutate(config)
            with self.assertRaises(ValueError): driver.validate(config)

    def test_server_trust_error_cannot_be_certificate_retirement(self):
        probe = driver.Probe.__new__(driver.Probe)
        probe.config = driver.validate(self.config())
        probe.keys = {'old': 'fixture-reader-key'}
        opener = Mock()
        probe.openers = {'old': opener}
        opener.open.side_effect = urllib.error.URLError(ssl.SSLCertVerificationError('untrusted server'))
        with self.assertRaises(urllib.error.URLError): probe(probe.config['peers'][0], 'old')

    def test_memory_descriptors_close_on_identity_load_failure(self):
        config = self.config()
        config['new_client_key_file'] = config['old_client_key_file']
        created = []
        original = os.memfd_create
        def create(*args, **kwargs):
            descriptor = original(*args, **kwargs)
            created.append(descriptor)
            return descriptor
        with patch.object(driver.os, 'memfd_create', side_effect=create), self.assertRaises(ssl.SSLError):
            driver.Probe(config)
        self.assertEqual(len(created), 4)
        for descriptor in created:
            with self.assertRaises(OSError): os.fstat(descriptor)
