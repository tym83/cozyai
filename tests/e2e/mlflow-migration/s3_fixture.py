"""Bounded loopback S3 wire fixture, not a storage service or S3 qualification."""
import base64
import contextlib
import datetime
import hashlib
import hmac
import http.server
import io
import ssl
import threading
import urllib.parse
import xml.etree.ElementTree as ET
import zlib

ACCESS_KEY = 'workbench-public-fixture'
SECRET_KEY = 'workbench-public-fixture-secret'
BUCKET = 'workbench-e2e-artifacts'
LIMIT = 32768


def chunks(stream):
    result = bytearray()
    trailers = {}
    while True:
        line = stream.readline(128)
        if not line.endswith(b'\r\n'):
            raise ValueError('invalid chunk')
        size = int(line.strip(), 16)
        if size == 0:
            while True:
                line = stream.readline(256)
                if line == b'\r\n':
                    return bytes(result), trailers
                if not line.endswith(b'\r\n') or len(trailers) >= 4:
                    raise ValueError('invalid trailer')
                key, value = line.decode('ascii').strip().split(':', 1)
                trailers[key.lower()] = value.strip()
        if size < 0 or len(result) + size > LIMIT:
            raise ValueError('oversized chunk')
        value = stream.read(size)
        if len(value) != size or stream.read(2) != b'\r\n':
            raise ValueError('incomplete chunk')
        result.extend(value)


def authorize(method, path, headers, payload):
    """Check SigV4 independently using only the fixture's public signing key."""
    entries = list(headers.items())
    headers = {name.lower(): value for name, value in entries}
    if len(headers) != len(entries):
        raise ValueError('ambiguous headers')
    kind, fields = headers['authorization'].split(' ', 1)
    if kind != 'AWS4-HMAC-SHA256':
        raise ValueError('signature required')
    parts = dict(field.strip().split('=', 1) for field in fields.split(','))
    if set(parts) != {'Credential', 'SignedHeaders', 'Signature'}:
        raise ValueError('invalid signature fields')
    key, date, region, service, end = parts['Credential'].split('/')
    if (key, region, service, end) != (ACCESS_KEY, 'us-east-1', 's3', 'aws4_request'):
        raise ValueError('wrong signing scope')
    timestamp = headers['x-amz-date']
    moment = datetime.datetime.strptime(timestamp, '%Y%m%dT%H%M%SZ').replace(tzinfo=datetime.timezone.utc)
    if timestamp[:8] != date or abs((datetime.datetime.now(datetime.timezone.utc) - moment).total_seconds()) > 60:
        raise ValueError('stale request')
    signed = parts['SignedHeaders'].split(';')
    if signed != sorted(set(signed)) or not {'host', 'x-amz-date'} <= set(signed):
        raise ValueError('required signed headers absent')
    canonical_headers = ''.join(name + ':' + ' '.join(headers[name].split()) + '\n' for name in signed)
    url = urllib.parse.urlsplit(path)
    pairs = urllib.parse.parse_qsl(url.query, keep_blank_values=True)
    query = '&'.join(sorted(urllib.parse.quote(k, safe='-_.~') + '=' + urllib.parse.quote(v, safe='-_.~') for k, v in pairs))
    digest = headers.get('x-amz-content-sha256', hashlib.sha256(payload).hexdigest())
    if digest not in ('UNSIGNED-PAYLOAD', 'STREAMING-UNSIGNED-PAYLOAD-TRAILER') and digest != hashlib.sha256(payload).hexdigest():
        raise ValueError('payload hash mismatch')
    canonical = '\n'.join([method, url.path, query, canonical_headers, parts['SignedHeaders'], digest])
    scope = '/'.join([date, region, service, end])
    string = '\n'.join([kind, timestamp, scope, hashlib.sha256(canonical.encode()).hexdigest()])
    signing = ('AWS4' + SECRET_KEY).encode()
    for component in (date, region, service, end):
        signing = hmac.new(signing, component.encode(), hashlib.sha256).digest()
    expected = hmac.new(signing, string.encode(), hashlib.sha256).hexdigest()
    if not hmac.compare_digest(expected, parts['Signature']):
        raise ValueError('invalid signature')


@contextlib.contextmanager
def fixture(certificate, key):
    objects, calls, failures = {}, [], []

    class Handler(http.server.BaseHTTPRequestHandler):
        # boto3 waits for 100 Continue before sending its chunked TLS body.
        protocol_version = 'HTTP/1.1'
        def log_message(self, *_args):
            pass

        def setup(self):
            super().setup()
            self.connection.settimeout(3)

        def handle_request(self):
            phase = 'transfer'
            try:
                if self.headers.get('Transfer-Encoding') == 'chunked':
                    phase = 'http_chunks'
                    body, _ = chunks(self.rfile)
                else:
                    size = int(self.headers.get('Content-Length', '0'))
                    if size < 0 or size > LIMIT:
                        raise ValueError('oversized request')
                    body = self.rfile.read(size)
                    if len(body) != size:
                        raise ValueError('incomplete request')
                if self.headers.get('Content-Encoding') == 'aws-chunked':
                    phase = 'aws_chunks'
                    body, trailer = chunks(io.BytesIO(body))
                    phase = 'checksum'
                    checksum = trailer.get('x-amz-checksum-crc32')
                    if checksum != base64.b64encode(zlib.crc32(body).to_bytes(4, 'big')).decode():
                        raise ValueError('checksum mismatch')
                phase = 'signature'
                authorize(self.command, self.path, self.headers, body)
                phase = 'scope'
                url = urllib.parse.urlsplit(self.path)
                prefix = '/' + BUCKET + '/'
                if url.path != '/' + BUCKET and not url.path.startswith(prefix):
                    raise ValueError('foreign bucket')
                path = urllib.parse.unquote(url.path.removeprefix(prefix))
                if url.path.startswith(prefix) and (not path.startswith('artifacts/') or '..' in path.split('/')):
                    raise ValueError('foreign prefix')
                calls.append(self.command)
                phase = 'operation'
                output = b''
                status = 200
                if self.command == 'PUT':
                    if url.query:
                        raise ValueError('multipart outside fixture')
                    objects[path] = body
                elif self.command == 'GET' and url.query:
                    query = urllib.parse.parse_qs(url.query)
                    root = ET.Element('ListBucketResult', xmlns='http://s3.amazonaws.com/doc/2006-03-01/')
                    ET.SubElement(root, 'IsTruncated').text = 'false'
                    for name, value in sorted(objects.items()):
                        if name.startswith(query.get('prefix', [''])[0]):
                            item = ET.SubElement(root, 'Contents')
                            ET.SubElement(item, 'Key').text = name
                            ET.SubElement(item, 'Size').text = str(len(value))
                            ET.SubElement(item, 'LastModified').text = '2026-01-01T00:00:00.000Z'
                    output = ET.tostring(root)
                elif self.command in ('GET', 'HEAD'):
                    output = objects.get(path)
                    if output is None:
                        status, output = 404, b''
                else:
                    raise ValueError('unsupported operation')
                self.send_response(status)
                self.send_header('Content-Length', str(len(output)))
                self.send_header('ETag', '"public-fixture-etag"')
                self.end_headers()
                if self.command != 'HEAD':
                    self.wfile.write(output)
            except Exception:
                failures.append(phase)
                self.send_response(403)
                self.send_header('Content-Length', '0')
                self.end_headers()

        do_PUT = do_GET = do_HEAD = handle_request

    class Server(http.server.ThreadingHTTPServer):
        def handle_error(self, _request, _address):
            failures.append('connection')

    server = Server(('127.0.0.1', 55451), Handler)
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(certificate, key)
    server.socket = context.wrap_socket(server.socket, server_side=True)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield objects, calls, failures
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)
        if thread.is_alive():
            raise AssertionError('S3 fixture did not stop')
