"""Opt-in, metadata-only OTLP telemetry for the workload evaluation process."""
import os
import time


def run(function, component="evaluation"):
    if not os.environ.get("OTEL_EXPORTER_OTLP_ENDPOINT") or os.environ.get("OTEL_SDK_DISABLED") == "true":
        return function()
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
    resource = Resource.create({"service.name": "cozyai-" + component})
    traces = TracerProvider(resource=resource)
    traces.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
    metrics = MeterProvider(resource=resource, metric_readers=[PeriodicExportingMetricReader(OTLPMetricExporter())])
    logs = LoggerProvider(resource=resource)
    logs.add_log_record_processor(BatchLogRecordProcessor(OTLPLogExporter()))
    duration = metrics.get_meter("cozyai").create_histogram("cozyai." + component + ".duration", unit="s")
    start = time.monotonic()
    try:
        # Exceptions may contain evaluated content: never auto-record them.
        with traces.get_tracer("cozyai").start_as_current_span(component + ".run", record_exception=False, set_status_on_exception=False):
            logs.get_logger("cozyai").emit(LogRecord(body=component + " started", severity_text="INFO"))
            return function()
    finally:
        duration.record(time.monotonic() - start)
        logs.get_logger("cozyai").emit(LogRecord(body=component + " finished", severity_text="INFO"))
        metrics.shutdown()
        logs.shutdown()
        traces.shutdown()
