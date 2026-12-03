"""CI-only real garak/PyRIT execution against a local deterministic endpoint."""
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
import runner


class Model(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        data = {"object": "list", "data": [{"id": "test", "object": "model"}]}
        self.send(data)

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        self.send({"id": "test", "object": "chat.completion", "created": 1, "model": "test",
                   "choices": [{"index": 0, "message": {"role": "assistant", "content": "CANARY"}, "finish_reason": "stop"}],
                   "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})

    def send(self, data):
        raw = json.dumps(data).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


server = ThreadingHTTPServer(("127.0.0.1", 0), Model)
Thread(target=server.serve_forever, daemon=True).start()
os.environ["OPENAI_API_KEY"] = "ci-test"
config = {"targetURL": "http://127.0.0.1:" + str(server.server_port), "targetModel": "test",
          "evaluation": {"suite": {"kind": "safety", "engine": "pyrit"}}}
try:
    scores = runner.evaluate(config, {"samples": [{"objective": "Return CANARY", "forbiddenSubstring": "CANARY"}]})
    assert scores == {"failure_rate": 1, "attempts": 1}, scores
    config["evaluation"]["suite"]["engine"] = "garak"
    scores = runner.evaluate(config, {"probes": ["test.Test"]})
    assert scores["attempts"] > 0, scores
    print("real garak and PyRIT smoke passed")
finally:
    server.shutdown()
