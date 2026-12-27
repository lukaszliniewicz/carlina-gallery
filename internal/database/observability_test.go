package database

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

var _ pgx.QueryTracer = (*metricsTracer)(nil)
var _ pgxpool.AcquireTracer = (*metricsTracer)(nil)

func TestDatabaseTracersPreserveContextAndExcludeSQLSecrets(t *testing.T) {
	registry, err := observability.New("api")
	if err != nil {
		t.Fatal(err)
	}
	tracer := &metricsTracer{registry: registry}
	type callerKey struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), callerKey{}, "caller-value"))
	defer cancel()
	const secret = "postgres://private-user:private-password@private-host/private-db"
	acquire := tracer.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
	query := tracer.TraceQueryStart(acquire, nil, pgx.TraceQueryStartData{SQL: "SELECT 'private-query-canary'", Args: []any{secret}})
	cancel()
	if query.Value(callerKey{}) != "caller-value" || query.Err() != context.Canceled {
		t.Fatal("caller context lost")
	}
	tracer.TraceQueryEnd(query, nil, pgx.TraceQueryEndData{Err: errors.New(secret)})
	tracer.TraceAcquireEnd(query, nil, pgxpool.TraceAcquireEndData{Err: context.Canceled})
	tracer.TraceAcquireEnd(query, nil, pgxpool.TraceAcquireEndData{Err: context.Canceled})
	recorder := httptest.NewRecorder()
	registry.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	for _, canary := range []string{secret, "private-query-canary", "private-password", "private-host"} {
		if strings.Contains(body, canary) {
			t.Fatal("private query data in metrics")
		}
	}
	for _, want := range []string{`outcome="failed"`, `outcome="cancelled"`, `stage="database_query"`, `stage="database_acquire"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %s", want)
		}
	}
}
func TestPoolCollectorsRequireNoDatabaseConnection(t *testing.T) {
	registry, err := observability.New("source")
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig("postgres://private-user:private-password@127.0.0.1:1/private-db")
	if err != nil {
		t.Fatal(err)
	}
	config.MinConns = 0
	config.MaxConns = 3
	config.ConnConfig.ConnectTimeout = time.Millisecond
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := registry.RegisterDatabasePool(pool); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	registry.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	if recorder.Code != 200 || !strings.Contains(body, `carlina_database_pool_max_connections{role="source"} 3`) || strings.Contains(body, "private-password") {
		t.Fatal("pool collection failed or exposed connection settings")
	}
	if pool.Stat().AcquireCount() != 0 || pool.Stat().TotalConns() != 0 {
		t.Fatal("collection acquired a database connection")
	}
}
