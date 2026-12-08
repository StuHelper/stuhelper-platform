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

var _ trace.SpanExporter = (*tracetest.InMemoryExporter)(nil)
