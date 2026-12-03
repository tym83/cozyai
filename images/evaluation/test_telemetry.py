import importlib.util
import json
import os
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest.mock import patch
import telemetry


@unittest.skipUnless(importlib.util.find_spec("opentelemetry") is not None, "SDK installed in image/CI")
class TelemetryExportTests(unittest.TestCase):
    def test_three_signals(self):
        received = {}

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                received[self.path] = self.rfile.read(int(self.headers["Content-Length"]))
                self.send_response(200)
                self.send_header("Content-Type", "application/x-protobuf")
                self.end_headers()

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with patch.dict(os.environ, {"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:" + str(server.server_port), "OTEL_SDK_DISABLED": "false"}):
                self.assertEqual(telemetry.run(lambda: 42), 42)
                self.assertEqual(telemetry.run(lambda: 43, component="downloader"), 43)
                self.assertEqual(telemetry.run(lambda: 44, component="redteam"), 44)
            for signal in ("metrics", "traces", "logs"):
                self.assertTrue(received["/v1/" + signal])
        finally:
            server.shutdown()
            server.server_close()
            thread.join()
