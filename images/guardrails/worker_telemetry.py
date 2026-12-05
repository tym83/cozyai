"""Opt-in OTLP signals with fixed names; never export inspected content."""
import os
import time
from contextlib import contextmanager


class Telemetry:
    def __init__(self):
        self.enabled = bool(os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT")) and os.environ.get("OTEL_SDK_DISABLED") != "true"
        if not self.enabled:
            return
        from opentelemetry._logs import LogRecord
        from opentelemetry.sdk.resources import Resource
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import BatchSpanProcessor
        from opentelemetry.sdk.metrics import MeterProvider
        from opentelemetry.sdk.metrics.export import PeriodicExportingMetricReader
        from opentelemetry.sdk._logs import LoggerProvider
        from opentelemetry.sdk._logs.export import BatchLogRecordProcessor
        from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
        from opentelemetry.exporter.otlp.proto.http.metric_exporter import OTLPMetricExporter
        from opentelemetry.exporter.otlp.proto.http._log_exporter import OTLPLogExporter
        resource = Resource.create({"service.name": "cozyai-guardrails-worker"})
        self.traces = TracerProvider(resource=resource)
        self.traces.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
        self.metrics = MeterProvider(resource=resource, metric_readers=[PeriodicExportingMetricReader(OTLPMetricExporter(), export_interval_millis=15000)])
        self.logs = LoggerProvider(resource=resource)
        self.logs.add_log_record_processor(BatchLogRecordProcessor(OTLPLogExporter()))
        self.tracer = self.traces.get_tracer("cozyai.guardrails.worker")
        self.logger = self.logs.get_logger("cozyai.guardrails.worker")
        self.record = LogRecord
        meter = self.metrics.get_meter("cozyai.guardrails.worker")
        self.duration = meter.create_histogram("cozyai.guardrails.worker.request.duration", unit="s")
        meter.create_counter("cozyai.guardrails.worker.starts").add(1)
        with self.tracer.start_as_current_span("component.start", record_exception=False, set_status_on_exception=False):
            self.logger.emit(LogRecord(body="guardrails worker started", severity_text="INFO"))

    @contextmanager
    def request(self):
        if not self.enabled:
            yield
            return
        start = time.monotonic()
        # Even exception text can contain a prompt, so automatic recording is off.
        with self.tracer.start_as_current_span("worker.request", record_exception=False, set_status_on_exception=False):
            try:
                yield
            finally:
                self.duration.record(time.monotonic() - start)
                self.logger.emit(self.record(body="worker request completed", severity_text="INFO"))

    def close(self):
        if not self.enabled:
            return
        self.enabled = False
        # Flush all providers, even if an earlier shutdown fails.
        try:
            self.metrics.shutdown(timeout_millis=10000)
        finally:
            try:
                self.logs.shutdown()
            finally:
                self.traces.shutdown()
