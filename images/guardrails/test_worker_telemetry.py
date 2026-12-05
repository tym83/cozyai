import importlib.util
import os
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest.mock import patch

from worker_telemetry import Telemetry


class TelemetryTests(unittest.TestCase):
    def test_disabled(self):
        with patch.dict(os.environ, {"OTEL_EXPORTER_OTLP_ENDPOINT": "", "OTEL_SDK_DISABLED": "false"}):
            telemetry = Telemetry()
            with telemetry.request():
                pass
            telemetry.close()
            self.assertFalse(telemetry.enabled)

    @unittest.skipUnless(importlib.util.find_spec("opentelemetry") is not None, "SDK installed in image/CI")
    def test_three_signals_without_content(self):
        received = {}

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                received.setdefault(self.path, []).append(self.rfile.read(int(self.headers["Content-Length"])))
                self.send_response(200)
                self.send_header("Content-Type", "application/x-protobuf")
                self.end_headers()

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with patch.dict(os.environ, {"OTEL_EXPORTER_OTLP_ENDPOINT": f"http://127.0.0.1:{server.server_port}", "OTEL_SDK_DISABLED": "false"}):
                telemetry = Telemetry()
                try:
                    with self.assertRaisesRegex(ValueError, "secret-prompt"):
                        with telemetry.request():
                            raise ValueError("secret-prompt")
                finally:
                    telemetry.close()
                    telemetry.close()
            for signal in ("metrics", "traces", "logs"):
                payload = b"".join(received["/v1/" + signal])
                self.assertIn(b"cozyai-guardrails-worker", payload)
                self.assertNotIn(b"secret-prompt", payload)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()
