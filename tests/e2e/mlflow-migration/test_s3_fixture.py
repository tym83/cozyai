"""Negative boundaries for the disposable wire fixture; SDK signing is independent."""
import io
import unittest
import pathlib
import subprocess
import tempfile

import boto3
from botocore.config import Config

from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from botocore.exceptions import SSLError

from s3_fixture import ACCESS_KEY, SECRET_KEY, BUCKET, authorize, chunks, fixture


class S3WireTests(unittest.TestCase):
    def test_actual_sdk_tls_upload_and_download(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            cert, key = root/'ca.crt', root/'server.key'
            subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
                            '-subj', '/CN=localhost', '-addext', 'subjectAltName=IP:127.0.0.1',
                            '-keyout', str(key), '-out', str(cert)], check=True,
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
            with fixture(cert, key) as (objects, calls, failures):
                untrusted = boto3.client('s3', endpoint_url='https://127.0.0.1:55451', verify=True,
                                         region_name='us-east-1', aws_access_key_id=ACCESS_KEY,
                                         aws_secret_access_key=SECRET_KEY,
                                         config=Config(retries={'max_attempts': 0}, connect_timeout=1, read_timeout=3))
                try:
                    with self.assertRaises(SSLError):
                        untrusted.head_object(Bucket=BUCKET, Key='artifacts/fixture.bin')
                finally:
                    untrusted.close()
                self.assertFalse(calls, 'untrusted TLS must fail before an HTTP operation')
                client = boto3.client('s3', endpoint_url='https://127.0.0.1:55451', verify=str(cert),
                                      region_name='us-east-1', aws_access_key_id=ACCESS_KEY,
                                      aws_secret_access_key=SECRET_KEY,
                                      config=Config(signature_version='s3v4', retries={'max_attempts': 0},
                                                    connect_timeout=1, read_timeout=3))
                payload = b'public fixture SDK bytes'
                source, target = root/'source.bin', root/'target.bin'
                source.write_bytes(payload)
                try:
                    client.upload_file(str(source), BUCKET, 'artifacts/fixture.bin')
                    client.download_file(BUCKET, 'artifacts/fixture.bin', str(target))
                except Exception:
                    raise AssertionError('SDK fixture failed at fixed phases: ' + repr(failures)) from None
                finally:
                    client.close()
                self.assertEqual(target.read_bytes(), payload)
                self.assertEqual(objects, {'artifacts/fixture.bin': payload})
                self.assertFalse(failures)
                self.assertTrue({'PUT', 'HEAD', 'GET'} <= set(calls))

    def signed(self, payload=b'public fixture'):
        request = AWSRequest(method='PUT', url='https://127.0.0.1:55451/workbench-e2e-artifacts/artifacts/fixture.bin', data=payload)
        request.headers['Host'] = '127.0.0.1:55451'
        SigV4Auth(Credentials(ACCESS_KEY, SECRET_KEY), 's3', 'us-east-1').add_auth(request)
        return request

    def test_sdk_signed_request_and_corruption(self):
        request = self.signed()
        path = '/workbench-e2e-artifacts/artifacts/fixture.bin'
        authorize('PUT', path, request.headers, b'public fixture')
        for method, target, body in [('GET', path, b'public fixture'), ('PUT', path + 'other', b'public fixture'),
                                      ('PUT', path, b'corrupt fixture')]:
            with self.assertRaises(ValueError):
                authorize(method, target, request.headers, body)
        for field, value in [('Authorization', request.headers['Authorization'].replace(ACCESS_KEY, 'wrong')),
                             ('X-Amz-Date', '20000101T000000Z'), ('Host', 'foreign.example')]:
            changed = dict(request.headers)
            changed[field] = value
            with self.assertRaises(ValueError):
                authorize('PUT', path, changed, b'public fixture')

    def test_chunks_are_bounded_complete_and_trailers_are_separate(self):
        self.assertEqual(chunks(io.BytesIO(b'3\r\nabc\r\n2\r\nde\r\n0\r\nx-fixture: yes\r\n\r\n')),
                         (b'abcde', {'x-fixture': 'yes'}))
        for wire in (b'8001\r\n', b'-1\r\n', b'3\r\nab', b'3\r\nabc\n', b'0\r\n', b'bad\n'):
            with self.assertRaises(ValueError):
                chunks(io.BytesIO(wire))


if __name__ == '__main__':
    unittest.main()
