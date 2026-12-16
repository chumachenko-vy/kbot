package cmd

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// instrumentationName identifies kbot as the source of its spans and metrics.
const instrumentationName = "github.com/chumachenko-vy/kbot"

// setupTelemetry configures OpenTelemetry traces and metrics export over OTLP/HTTP.
//
// Everything is driven by the standard OTEL_* environment variables:
//
//	OTEL_EXPORTER_OTLP_ENDPOINT  where to send data, e.g. http://collector:4318
//	OTEL_SERVICE_NAME            service.name resource attribute, e.g. kbot
//	OTEL_RESOURCE_ATTRIBUTES     extra resource attributes, e.g. deployment.environment.name=dev
//
// If OTEL_EXPORTER_OTLP_ENDPOINT is empty, export is disabled and the bot runs as before.
// The returned function flushes buffered data and must be called on shutdown.
func setupTelemetry(ctx context.Context) (func(context.Context) error, error) {
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		slog.Warn("OTEL_EXPORTER_OTLP_ENDPOINT is not set, telemetry export is disabled")
		return func(context.Context) error { return nil }, nil
	}

	// Resource: attributes attached to every span and metric (who produced the data).
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithHost(),
		resource.WithAttributes(attribute.String("service.version", appVersion)),
	)
	if err != nil {
		slog.Warn("partial OpenTelemetry resource", "error", err)
	}

	// Traces: spans are batched in memory and sent in the background.
	traceExporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)

	// W3C Trace Context: lets the trace continue across services if kbot ever calls one.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))

	// Metrics: aggregated in memory and pushed every 15 seconds.
	// Measurements recorded inside a sampled span carry its trace_id as an exemplar.
	metricExporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, err
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExporter,
			sdkmetric.WithInterval(15*time.Second))),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(mp)

	shutdown := func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}
	return shutdown, nil
}

// traceHandler is a slog.Handler that adds trace_id and span_id of the
// current span to every log record. This is what links a log line to its trace.
type traceHandler struct {
	slog.Handler
}

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.Handler.Handle(ctx, r)
}

func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{h.Handler.WithAttrs(attrs)}
}

func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{h.Handler.WithGroup(name)}
}

// newLogger returns a JSON logger that writes to stdout.
// Fluent Bit collects stdout, parses the JSON and forwards trace_id with the log.
func newLogger() *slog.Logger {
	return slog.New(traceHandler{slog.NewJSONHandler(os.Stdout, nil)})
}
