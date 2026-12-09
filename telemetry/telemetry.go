// Package telemetry initializes the platform's OpenTelemetry providers.
package telemetry

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5/multitracer"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type Config struct {
	ServiceName   string
	TraceExporter trace.SpanExporter
}

type Telemetry struct {
	serviceName string
	traces      *trace.TracerProvider
	metrics     *metric.MeterProvider
	scrape      http.Handler
	poolMu      sync.Mutex
	pools       map[string]bool
}

// New creates isolated providers and a private registry. It does not replace
// the embedding application's global OpenTelemetry configuration.
func New(config Config) (*Telemetry, error) {
	name := config.ServiceName
	if name == "" {
		name = "stuhelper-platform"
	}
	res := resource.NewSchemaless(attribute.String("service.name", name))
	reg := prometheus.NewRegistry()
	reader, err := otelprom.New(otelprom.WithRegisterer(reg))
	if err != nil {
		return nil, err
	}
	opts := []trace.TracerProviderOption{trace.WithResource(res)}
	if config.TraceExporter != nil {
		opts = append(opts, trace.WithBatcher(config.TraceExporter))
	} else {
		opts = append(opts, trace.WithSampler(trace.NeverSample()))
	}
	return &Telemetry{
		serviceName: name,
		traces:      trace.NewTracerProvider(opts...),
		metrics:     metric.NewMeterProvider(metric.WithResource(res), metric.WithReader(reader)),
		scrape:      promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
		pools:       make(map[string]bool),
	}, nil
}

func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	return errors.Join(t.metrics.Shutdown(ctx), t.traces.Shutdown(ctx))
}

func (t *Telemetry) TracerProvider() oteltrace.TracerProvider { return t.traces }

func (t *Telemetry) HTTP(next http.Handler) http.Handler {
	if t == nil {
		return next
	}
	return otelhttp.NewHandler(next, "stuhelper.http",
		otelhttp.WithTracerProvider(t.traces),
		otelhttp.WithMeterProvider(t.metrics),
		otelhttp.WithPropagators(propagation.TraceContext{}),
		otelhttp.WithRouteTracking(),
	)
}

// Route wraps an http.ServeMux inside intervening request-copying middleware so
// the outer HTTP span and metrics still observe the matched route pattern.
func (t *Telemetry) Route(next http.Handler) http.Handler {
	if t == nil {
		return next
	}
	return otelhttp.RouteMiddleware(next)
}

func (t *Telemetry) CorrelateRequest(ctx context.Context, id string) {
	if t != nil {
		oteltrace.SpanFromContext(ctx).SetAttributes(attribute.String("request.id", id))
	}
}

func (t *Telemetry) MetricsHandler() http.Handler {
	if t == nil {
		return http.NotFoundHandler()
	}
	return t.scrape
}

func (t *Telemetry) PGXTracer() *otelpgx.Tracer {
	return otelpgx.NewTracer(
		otelpgx.WithTracerProvider(t.traces),
		otelpgx.WithMeterProvider(t.metrics),
		otelpgx.WithDisableSQLStatementInAttributes(),
		otelpgx.WithDisableConnectionDetailsInAttributes(),
		// PostgreSQL errors may render the bound value or connection string.
		otelpgx.WithSpanErrorFilter(func(error) bool { return false }),
		otelpgx.WithSpanNameFunc(func(string) string { return "postgresql.statement" }),
	)
}

// ObservePool registers the pool's connection metrics under a required, unique
// logical pool name so multiple pools stay distinguishable and database host,
// port and database name never appear in /metrics.
func (t *Telemetry) ObservePool(pool otelpgx.PoolStats, poolName string) error {
	if t == nil || pool == nil || poolName == "" {
		return errors.New("telemetry, pool and logical pool name are required")
	}
	t.poolMu.Lock()
	if t.pools[poolName] {
		t.poolMu.Unlock()
		return errors.New("duplicate telemetry pool name")
	}
	t.pools[poolName] = true
	t.poolMu.Unlock()
	if err := otelpgx.RecordStats(pool,
		otelpgx.WithStatsMeterProvider(t.metrics),
		otelpgx.WithStatsAttributes(attribute.String("db.client.connection.pool.name", poolName)),
	); err != nil {
		t.poolMu.Lock()
		delete(t.pools, poolName)
		t.poolMu.Unlock()
		return err
	}
	return nil
}

// NewPool creates a PostgreSQL pgxpool.Pool instrumented with otelpgx tracing
// (SQL statements and connection details omitted) and pool metrics under poolName.
func (t *Telemetry) NewPool(ctx context.Context, dsn, poolName string, configure ...func(*pgxpool.Config)) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	for _, fn := range configure {
		if fn != nil {
			fn(cfg)
		}
	}
	if t != nil {
		otelTracer := t.PGXTracer()
		if cfg.ConnConfig.Tracer != nil {
			cfg.ConnConfig.Tracer = multitracer.New(otelTracer, cfg.ConnConfig.Tracer)
		} else {
			cfg.ConnConfig.Tracer = otelTracer
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if t != nil {
		if err := t.ObservePool(pool, poolName); err != nil {
			pool.Close()
			return nil, err
		}
	}
	return pool, nil
}
