// Package telemetry provides opt-in OTLP/HTTP telemetry. It never records
// request headers, URLs, query strings, bodies or model content.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/felixge/httpsnoop"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/tym83/cozyai/internal/version"
)

// Init is disabled unless OTEL_EXPORTER_OTLP_ENDPOINT is explicitly configured.
// TLS, custom roots, authentication and timeouts use standard OTEL variables.
func Init(ctx context.Context, service string) (func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" || os.Getenv("OTEL_SDK_DISABLED") == "true" {
		return noop, nil
	}
	res, err := resource.New(ctx, resource.WithFromEnv(), resource.WithAttributes(attribute.String("service.name", "cozyai-"+service), attribute.String("service.version", version.Version)))
	if err != nil {
		return nil, fmt.Errorf("create telemetry resource: %w", err)
	}
	traceTLS, err := exporterTLS("TRACES")
	if err != nil {
		return nil, err
	}
	metricTLS, err := exporterTLS("METRICS")
	if err != nil {
		return nil, err
	}
	logTLS, err := exporterTLS("LOGS")
	if err != nil {
		return nil, err
	}
	te, err := otlptracehttp.New(ctx, otlptracehttp.WithTLSClientConfig(traceTLS))
	if err != nil {
		return nil, fmt.Errorf("create trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithBatcher(te))
	me, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithTLSClientConfig(metricTLS))
	if err != nil {
		_ = tp.Shutdown(ctx)
		return nil, fmt.Errorf("create metric exporter: %w", err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(sdkmetric.NewPeriodicReader(me, sdkmetric.WithInterval(15*time.Second))))
	le, err := otlploghttp.New(ctx, otlploghttp.WithTLSClientConfig(logTLS))
	if err != nil {
		_ = tp.Shutdown(ctx)
		_ = mp.Shutdown(ctx)
		return nil, fmt.Errorf("create log exporter: %w", err)
	}
	lp := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewBatchProcessor(le)))
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	slog.SetDefault(slog.New(&fanout{local: slog.NewJSONHandler(os.Stderr, nil), remote: otelslog.NewHandler("cozyai", otelslog.WithLoggerProvider(lp))}))
	meter := mp.Meter("cozyai.runtime")
	goroutines, _ := meter.Int64ObservableGauge("cozyai.runtime.goroutines")
	memory, _ := meter.Int64ObservableGauge("cozyai.runtime.heap.bytes")
	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		o.ObserveInt64(goroutines, int64(runtime.NumGoroutine()))
		heap := min(m.HeapAlloc, uint64(math.MaxInt64))
		o.ObserveInt64(memory, int64(heap))
		return nil
	}, goroutines, memory)
	shutdown := func(ctx context.Context) error {
		return errors.Join(lp.Shutdown(ctx), mp.Shutdown(ctx), tp.Shutdown(ctx))
	}
	if err != nil {
		_ = shutdown(ctx)
		return nil, fmt.Errorf("register runtime metrics: %w", err)
	}
	_, span := otel.Tracer("cozyai.lifecycle").Start(ctx, "component.start")
	span.End()
	logger := slog.Default()
	logger.InfoContext(ctx, "component started", "component", service)
	return shutdown, nil
}

// Start initializes process telemetry and returns a bounded shutdown function.
// Entrypoints decide how to report startup errors and choose their exit status.
func Start(service string) (func(), error) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	shutdown, err := Init(context.Background(), service)
	if err != nil {
		return nil, fmt.Errorf("initialize %s telemetry: %w", service, err)
	}
	logger := slog.Default()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := shutdown(ctx); err != nil {
			logger.ErrorContext(ctx, "telemetry shutdown failed", "error", err)
		}
	}, nil
}

type fanout struct{ local, remote slog.Handler }

func (h *fanout) Enabled(ctx context.Context, l slog.Level) bool {
	return h.local.Enabled(ctx, l) || h.remote.Enabled(ctx, l)
}

func (h *fanout) Handle(ctx context.Context, r slog.Record) error {
	var a, b error
	if h.local.Enabled(ctx, r.Level) {
		a = h.local.Handle(ctx, r.Clone())
	}
	if h.remote.Enabled(ctx, r.Level) {
		b = h.remote.Handle(ctx, r.Clone())
	}
	return errors.Join(a, b)
}

func (h *fanout) WithAttrs(a []slog.Attr) slog.Handler {
	return &fanout{h.local.WithAttrs(a), h.remote.WithAttrs(a)}
}

func (h *fanout) WithGroup(g string) slog.Handler {
	return &fanout{h.local.WithGroup(g), h.remote.WithGroup(g)}
}

// HTTP preserves Flusher/Hijacker and other optional writer interfaces.
func HTTP(operation string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := otel.Tracer("cozyai.http").Start(ctx, operation)
		defer span.End()
		result := httpsnoop.CaptureMetrics(next, w, r.WithContext(ctx))
		attrs := []attribute.KeyValue{attribute.String("operation", operation), attribute.Int("http.response.status_code", result.Code)}
		span.SetAttributes(attrs...)
		if result.Code >= 500 {
			span.SetStatus(codes.Error, "server error")
		}
		h, _ := otel.Meter("cozyai.http").Float64Histogram("cozyai.http.duration", metric.WithUnit("s"))
		h.Record(ctx, result.Duration.Seconds(), metric.WithAttributes(attrs...))
	})
}
