package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type Instruments struct {
	registry *prometheus.Registry
	http     *prometheus.HistogramVec
	stages   *prometheus.HistogramVec
	oldest   prometheus.Gauge
	tracer   trace.Tracer
	logger   *slog.Logger
}

func New(ctx context.Context, logger *slog.Logger, export bool) (*Instruments, func(context.Context) error, error) {
	shutdown := func(context.Context) error { return nil }
	if export {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, nil, err
		}
		provider := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter), sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "rhizome"))))
		otel.SetTracerProvider(provider)
		shutdown = provider.Shutdown
	}
	otel.SetTextMapPropagator(propagation.TraceContext{})
	m := &Instruments{
		registry: prometheus.NewRegistry(), tracer: otel.Tracer("rhizome"), logger: logger,
		http: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "rhizome_http_request_duration_seconds", Help: "API request latency and count by route and HTTP status.",
		}, []string{"route", "status"}),
		stages: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "rhizome_stage_duration_seconds", Help: "Workflow stage latency and count by outcome.",
		}, []string{"stage", "outcome"}),
		oldest: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "rhizome_oldest_due_operation_seconds", Help: "Age of the oldest due transaction at the last successful worker scan.",
		}),
	}
	m.registry.MustRegister(m.http, m.stages, m.oldest, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m, shutdown, nil
}

func (m *Instruments) Metrics() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

func (m *Instruments) OldestDue(age time.Duration) { m.oldest.Set(age.Seconds()) }

// TagOperation correlates independent HTTP and worker traces without using an
// operation identity as a metric label.
func TagOperation(ctx context.Context, id string) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("rhizome.operation.id", id))
}

// StartStep records only a bounded result class. Dependency errors can contain URLs,
// credentials, or signed calldata and must not become telemetry attributes.
func (m *Instruments) StartStep(ctx context.Context, name string) (context.Context, func(error)) {
	ctx, span := m.tracer.Start(ctx, name)
	start := time.Now()
	return ctx, func(err error) {
		result := "ok"
		if err != nil {
			result = "error"
			span.SetStatus(codes.Error, "stage failed")
		}
		m.stages.WithLabelValues(name, result).Observe(time.Since(start).Seconds())
		span.End()
	}
}

func (m *Instruments) Request(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := m.tracer.Start(ctx, "http.request", trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		r = r.WithContext(ctx)
		start := time.Now()
		record := &responseStatus{ResponseWriter: w}
		next.ServeHTTP(record, r)
		status := record.status
		if status == 0 {
			status = http.StatusOK
		}
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		elapsed := time.Since(start)
		m.http.WithLabelValues(route, strconv.Itoa(status)).Observe(elapsed.Seconds())
		span.SetName(route)
		span.SetAttributes(attribute.String("http.route", route), attribute.Int("http.response.status_code", status))
		if status >= 500 {
			span.SetStatus(codes.Error, "server error")
		}
		m.logger.InfoContext(ctx, "http request", "route", route, "status", status, "elapsed", elapsed, "trace_id", span.SpanContext().TraceID().String())
	})
}

type responseStatus struct {
	http.ResponseWriter
	status int
}

func (w *responseStatus) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseStatus) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *responseStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }
