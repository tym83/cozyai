"""Provider-owned test receiver: verify tenant HMAC and fail the first delivery."""
import hashlib
import hmac
import http.server
import json
import os

observed = {}
key = bytes.fromhex(os.environ['SIGNING_KEY'])


class Receiver(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path == '/healthz':
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"component":"e2e-webhook","status":"ok"}')
            return
        if self.headers.get('Authorization') != 'Bearer ' + os.environ['EVIDENCE_TOKEN']:
            self.send_error(403)
            return
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(observed).encode())

    def do_POST(self):
        size = int(self.headers.get('Content-Length', '0'))
        if size > 1048576:
            self.send_error(413)
            return
        body = self.rfile.read(size)
        expected = 'sha256=' + hmac.new(key, body, hashlib.sha256).hexdigest()
        valid = hmac.compare_digest(expected, self.headers.get('X-CozyAI-Signature', ''))
        payload = json.loads(body)
        job = payload['id']
        value = observed.setdefault(job, {'attempts': 0, 'validSignature': True, 'bodyHashes': [], 'statuses': []})
        value['attempts'] += 1
        value['validSignature'] = value['validSignature'] and valid
        value['bodyHashes'].append(hashlib.sha256(body).hexdigest())
        value['statuses'].append(payload.get('status'))
        self.send_response(500 if value['attempts'] == 1 else 200)
        self.end_headers()


http.server.HTTPServer(('0.0.0.0', 8080), Receiver).serve_forever()
