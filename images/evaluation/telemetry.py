"""Opt-in, metadata-only OTLP telemetry for the workload evaluation process."""
import os
import time


def run(function):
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
    resource = Resource.create({"service.name": "cozyai-evaluation"})
    traces = TracerProvider(resource=resource)
    traces.add_span_processor(BatchSpanProcessor(OTLPSpanExporter()))
    metrics = MeterProvider(resource=resource, metric_readers=[PeriodicExportingMetricReader(OTLPMetricExporter())])
    logs = LoggerProvider(resource=resource)
    logs.add_log_record_processor(BatchLogRecordProcessor(OTLPLogExporter()))
    duration = metrics.get_meter("cozyai").create_histogram("cozyai.evaluation.duration", unit="s")
    start = time.monotonic()
    try:
        # Exceptions may contain evaluated content: never auto-record them.
        with traces.get_tracer("cozyai").start_as_current_span("evaluation.run", record_exception=False, set_status_on_exception=False):
            logs.get_logger("cozyai").emit(LogRecord(body="evaluation started", severity_text="INFO"))
            return function()
    finally:
        duration.record(time.monotonic() - start)
        logs.get_logger("cozyai").emit(LogRecord(body="evaluation finished", severity_text="INFO"))
        metrics.shutdown()
        logs.shutdown()
        traces.shutdown()
