package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

func TestHTTPMetricsAndDatabaseTraceRedaction(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	o, err := New(Config{TraceExporter: exporter})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Shutdown(context.Background()) })
	tp := o.traces
	tracer := o.PGXTracer()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, r *http.Request) {
		o.CorrelateRequest(r.Context(), "request-correlation")
		ctx := tracer.TraceQueryStart(r.Context(), nil, pgx.TraceQueryStartData{
			SQL: "SELECT 'literal-credential', $1", Args: []any{"bound-credential"},
		})
		tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: errors.New("driver-credential")})
		w.WriteHeader(http.StatusNoContent)
	})
	rr := httptest.NewRecorder()
	o.HTTP(mux).ServeHTTP(rr, httptest.NewRequest("GET", "/items/42", nil))
	if err := tp.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	var server, db bool
	for _, span := range exporter.GetSpans() {
		data := fmt.Sprint(span.Attributes, span.Name, span.Status, span.Events)
		if strings.Contains(data, "credential") {
			t.Fatal("sensitive value in exported telemetry")
		}
		switch span.SpanKind {
		case oteltrace.SpanKindServer:
			server = strings.Contains(data, "request-correlation") && strings.Contains(data, "/items/{id}")
		case oteltrace.SpanKindClient:
			db = true
		}
	}
	if !server || !db || rr.Code != 204 {
		t.Fatalf("server=%v db=%v status=%d", server, db, rr.Code)
	}
	metrics := httptest.NewRecorder()
	o.MetricsHandler().ServeHTTP(metrics, httptest.NewRequest("GET", "/metrics", nil))
	if metrics.Code != 200 || !strings.Contains(metrics.Body.String(), "http_server_request_duration") {
		t.Fatal(metrics.Code, metrics.Body.String())
	}
}

func TestObservePoolRedactsConnectionTopology(t *testing.T) {
	o, err := New(Config{ServiceName: "platform-service"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Shutdown(context.Background()) })
	cfgA, err := pgxpool.ParseConfig("postgres://user:pass@secret-db.internal:5439/secret_prod_db?pool_max_conns=3")
	if err != nil {
		t.Fatal(err)
	}
	poolA, err := pgxpool.NewWithConfig(t.Context(), cfgA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolA.Close)
	cfgB, err := pgxpool.ParseConfig("postgres://user:pass@secret-db.internal:5439/secret_prod_db?pool_max_conns=17")
	if err != nil {
		t.Fatal(err)
	}
	poolB, err := pgxpool.NewWithConfig(t.Context(), cfgB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolB.Close)
	if err := o.ObservePool(poolA, ""); err == nil {
		t.Fatal("accepted empty pool name")
	}
	if err := o.ObservePool(poolA, "platform-runtime"); err != nil {
		t.Fatal(err)
	}
	if err := o.ObservePool(poolB, "platform-runtime"); err == nil {
		t.Fatal("accepted duplicate pool name")
	}
	if err := o.ObservePool(poolB, "catalog-runtime"); err != nil {
		t.Fatal(err)
	}
	metrics := httptest.NewRecorder()
	o.MetricsHandler().ServeHTTP(metrics, httptest.NewRequest("GET", "/metrics", nil))
	body := metrics.Body.String()
	if metrics.Code != 200 ||
		!strings.Contains(body, `db_client_connection_pool_name="platform-runtime"`) ||
		!strings.Contains(body, `db_client_connection_pool_name="catalog-runtime"`) {
		t.Fatalf("missing distinct logical pool labels: code=%d body=%s", metrics.Code, body)
	}
	for _, secret := range []string{"secret-db.internal", "5439", "secret_prod_db"} {
		if strings.Contains(body, secret) {
			t.Fatalf("metrics leaked %q: %s", secret, body)
		}
	}
}

type recordingTracer struct {
	started int
	ended   int
}

func (r *recordingTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	r.started++
	return ctx
}

func (r *recordingTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	r.ended++
}

func TestNewPoolPreservesOTelPGXTracerWithConfigureCallbacks(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	o, err := New(Config{ServiceName: "platform-pool-test", TraceExporter: exporter})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Shutdown(context.Background()) })

	// Case 1: configure clears Tracer to nil -> otelpgx tracer must still be installed.
	poolNil, err := o.NewPool(t.Context(), "postgres://user:pass@127.0.0.1:5432/db", "pool-nil-tracer", func(cfg *pgxpool.Config) {
		cfg.ConnConfig.Tracer = nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolNil.Close)
	if poolNil.Config().ConnConfig.Tracer == nil {
		t.Fatal("NewPool lost otelpgx tracer when configure set Tracer=nil")
	}

	// Case 2: configure installs custom tracer -> both otelpgx and custom tracer must run.
	custom := &recordingTracer{}
	poolCustom, err := o.NewPool(t.Context(), "postgres://user:pass@127.0.0.1:5432/db", "pool-custom-tracer", func(cfg *pgxpool.Config) {
		cfg.ConnConfig.Tracer = custom
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolCustom.Close)
	tracer := poolCustom.Config().ConnConfig.Tracer
	if tracer == nil {
		t.Fatal("NewPool lost tracer with custom configure")
	}
	parentCtx, parentSpan := o.traces.Tracer("test").Start(t.Context(), "parent")
	ctx := tracer.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	parentSpan.End()
	if err := o.traces.ForceFlush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if custom.started != 1 || custom.ended != 1 {
		t.Fatalf("custom tracer not invoked: started=%d ended=%d", custom.started, custom.ended)
	}
	var foundDBSpan bool
	for _, s := range exporter.GetSpans() {
		if s.SpanKind == oteltrace.SpanKindClient && s.Name == "postgresql.statement" {
			foundDBSpan = true
		}
	}
	if !foundDBSpan {
		t.Fatalf("otelpgx client span missing when custom tracer was configured: %+v", exporter.GetSpans())
	}
}

var _ trace.SpanExporter = (*tracetest.InMemoryExporter)(nil)
