// Package telemetry sets up structured logs, OpenTelemetry traces and Prometheus metrics.
package telemetry

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"enterprise-rag-platform/backend/internal/config"
)

const scope = "enterprise-rag-platform"

func NewLogger(cfg config.Telemetry, env string, out io.Writer) zerolog.Logger {
	if out == nil {
		out = os.Stdout
	}
	if cfg.LogFormat == "console" {
		out = zerolog.ConsoleWriter{Out: out, TimeFormat: time.RFC3339}
	}
	level, err := zerolog.ParseLevel(cfg.LogLevel)
	if err != nil {
		level = zerolog.InfoLevel
	}
	zerolog.TimestampFunc = func() time.Time { return time.Now().UTC() }
	return zerolog.New(out).Level(level).With().Timestamp().Str("service", cfg.ServiceName).Str("env", env).Logger()
}

// StartTracing always records spans, so trace IDs exist, and exports them only when an endpoint is set.
func StartTracing(ctx context.Context, cfg config.Telemetry) (func(context.Context) error, error) {
	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", cfg.ServiceName))),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
	}
	if cfg.OTLPEndpoint != "" {
		exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(strings.TrimSuffix(cfg.OTLPEndpoint, "/")+"/v1/traces"), otlptracehttp.WithTimeout(5*time.Second))
		if err != nil {
			return nil, fmt.Errorf("create trace exporter: %w", err)
		}
		opts = append(opts, sdktrace.WithBatcher(exp))
	}
	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, nil
}

// Start opens a span. Attributes must be IDs, counts or scores, never document or question text.
func Start(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer(scope).Start(ctx, name, trace.WithAttributes(attrs...))
}

// End records the outcome. The error text is left out because it may quote user data.
func End(span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, "failed")
	}
	span.End()
}

func TraceID(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		return sc.TraceID().String()
	}
	return ""
}

// Inject and Extract carry the trace through the outbox and queue.
func Inject(ctx context.Context) string {
	c := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, c)
	return c["traceparent"]
}

func Extract(ctx context.Context, parent string) context.Context {
	return otel.GetTextMapPropagator().Extract(ctx, propagation.MapCarrier{"traceparent": parent})
}

// Metrics labels never contain user, document or question values.
type Metrics struct {
	Registry          *prometheus.Registry
	HTTPDuration      *prometheus.HistogramVec
	StageDuration     *prometheus.HistogramVec
	Questions         *prometheus.CounterVec
	Degraded          *prometheus.CounterVec
	InventedCitations prometheus.Counter
	OutputBlocked     prometheus.Counter
	AccessDropped     *prometheus.CounterVec
	VectorPlan        *prometheus.CounterVec
	VectorShortfall   prometheus.Counter
	Cache             *prometheus.CounterVec
	RateLimited       *prometheus.CounterVec
	LimiterFallback   prometheus.Counter
	LLMTokens         *prometheus.CounterVec
	LLMCostPaise      prometheus.Counter
	IngestStage       *prometheus.HistogramVec
	IngestFailures    *prometheus.CounterVec
	IngestLag         prometheus.Histogram
	ACLLag            prometheus.Histogram
	Drift             *prometheus.CounterVec
	OutboxAge         prometheus.Gauge
	OutboxPending     prometheus.Gauge
	DeadLetters       prometheus.Gauge
	Flagged           prometheus.Counter
	SourceLastSuccess *prometheus.GaugeVec
	SourceStopped     *prometheus.CounterVec
}

func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := promauto.With(reg)
	fast := []float64{.001, .0025, .005, .01, .025, .05, .1, .2, .3, .5, 1, 2, 5, 10, 30}
	slow := []float64{.01, .05, .1, .5, 1, 5, 15, 30, 60, 120, 300, 600, 1800}
	counter := func(name, help string) prometheus.CounterOpts { return prometheus.CounterOpts{Name: name, Help: help} }
	hist := func(name, help string, b []float64) prometheus.HistogramOpts {
		return prometheus.HistogramOpts{Name: name, Help: help, Buckets: b}
	}
	return &Metrics{
		Registry:          reg,
		HTTPDuration:      f.NewHistogramVec(hist("rag_http_request_seconds", "HTTP request duration.", fast), []string{"route", "method", "status"}),
		StageDuration:     f.NewHistogramVec(hist("rag_question_stage_seconds", "Duration of each question stage.", fast), []string{"stage"}),
		Questions:         f.NewCounterVec(counter("rag_questions_total", "Questions by final status."), []string{"status"}),
		Degraded:          f.NewCounterVec(counter("rag_degraded_total", "Questions answered without a component."), []string{"component"}),
		InventedCitations: f.NewCounter(counter("rag_invented_citations_total", "Citations removed because they were not in the context.")),
		OutputBlocked:     f.NewCounter(counter("rag_output_redactions_total", "Sensitive values removed from answers.")),
		AccessDropped:     f.NewCounterVec(counter("rag_access_dropped_total", "Candidates removed by a later permission check."), []string{"check"}),
		VectorPlan:        f.NewCounterVec(counter("rag_vector_plan_total", "Vector searches by plan."), []string{"plan"}),
		VectorShortfall:   f.NewCounter(counter("rag_vector_shortfall_total", "HNSW searches that returned fewer rows than exist.")),
		Cache:             f.NewCounterVec(counter("rag_cache_total", "Cache lookups."), []string{"cache", "result"}),
		RateLimited:       f.NewCounterVec(counter("rag_rate_limited_total", "Rejected requests."), []string{"scope"}),
		LimiterFallback:   f.NewCounter(counter("rag_rate_limiter_fallback_total", "Requests limited in process because Redis failed.")),
		LLMTokens:         f.NewCounterVec(counter("rag_llm_tokens_total", "Model tokens."), []string{"direction"}),
		LLMCostPaise:      f.NewCounter(counter("rag_llm_cost_paise_total", "Model cost in paise.")),
		IngestStage:       f.NewHistogramVec(hist("rag_ingest_stage_seconds", "Duration of each ingestion stage.", slow), []string{"stage", "result"}),
		IngestFailures:    f.NewCounterVec(counter("rag_ingest_failures_total", "Versions that reached FAILED."), []string{"code"}),
		IngestLag:         f.NewHistogram(hist("rag_ingest_lag_seconds", "Time from discovery to searchable.", slow)),
		ACLLag:            f.NewHistogram(hist("rag_acl_propagation_seconds", "Time from a document permission change to every index row.", slow)),
		Drift:             f.NewCounterVec(counter("rag_reconcile_drift_total", "Differences found by reconciliation."), []string{"kind"}),
		OutboxAge:         f.NewGauge(prometheus.GaugeOpts{Name: "rag_outbox_oldest_seconds", Help: "Age of the oldest undispatched message."}),
		OutboxPending:     f.NewGauge(prometheus.GaugeOpts{Name: "rag_outbox_pending", Help: "Undispatched messages."}),
		DeadLetters:       f.NewGauge(prometheus.GaugeOpts{Name: "rag_dead_letters", Help: "Document versions in FAILED."}),
		Flagged:           f.NewCounter(counter("rag_injection_flagged_total", "Chunks flagged as possible prompt injection.")),
		SourceLastSuccess: f.NewGaugeVec(prometheus.GaugeOpts{Name: "rag_source_last_success_timestamp", Help: "Last successful sync, Unix seconds."}, []string{"kind"}),
		SourceStopped:     f.NewCounterVec(counter("rag_source_sync_failures_total", "Syncs that stopped without applying deletions."), []string{"reason"}),
	}
}
