// Package database owns Carlina Gallery's PostgreSQL pool, capability checks,
// and forward-only migration runner.
package database

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

// PoolSettings configures one process's PostgreSQL connections.
type PoolSettings struct {
	MaxConnections int32
	MinConnections int32
	ConnectTimeout time.Duration
}

// Open creates and verifies a bounded pgx pool. The URL is deliberately never
// included in returned errors because it may contain credentials.
func Open(ctx context.Context, databaseURL string, settings PoolSettings) (*pgxpool.Pool, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, fmt.Errorf("CARLINA_DATABASE_URL is required")
	}
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("CARLINA_DATABASE_URL is invalid")
	}
	if settings.MaxConnections > 0 {
		poolConfig.MaxConns = settings.MaxConnections
	}
	if settings.MinConnections >= 0 {
		poolConfig.MinConns = settings.MinConnections
	}
	if settings.ConnectTimeout > 0 {
		poolConfig.ConnConfig.ConnectTimeout = settings.ConnectTimeout
	}
	if poolConfig.ConnConfig.RuntimeParams == nil {
		poolConfig.ConnConfig.RuntimeParams = make(map[string]string)
	}
	poolConfig.ConnConfig.RuntimeParams["application_name"] = "carlina-gallery"
	// The gallery runs short queries with long authorisation joins. With its
	// defaults PostgreSQL spends hundreds of milliseconds on trying join orders
	// and seconds on compiling code, both to return one small page.
	poolConfig.ConnConfig.RuntimeParams["jit"] = "off"
	poolConfig.ConnConfig.RuntimeParams["join_collapse_limit"] = "4"
	poolConfig.MaxConnIdleTime = 5 * time.Minute
	poolConfig.MaxConnLifetime = 30 * time.Minute
	poolConfig.MaxConnLifetimeJitter = 5 * time.Minute

	registry := observability.FromContext(ctx)
	if registry != nil {
		poolConfig.ConnConfig.Tracer = &metricsTracer{registry: registry}
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	if err := registry.RegisterDatabasePool(pool); err != nil {
		pool.Close()
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}

// HealthProbe applies a short independent timeout to readiness pings.
type HealthProbe struct {
	Pool    *pgxpool.Pool
	Timeout time.Duration
}

// Ping implements the readiness database dependency.
func (probe HealthProbe) Ping(ctx context.Context) error {
	if probe.Pool == nil {
		return fmt.Errorf("database pool is not configured")
	}
	timeout := probe.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	probeContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := probe.Pool.Ping(probeContext); err != nil {
		return fmt.Errorf("database ping failed")
	}
	return nil
}

// Trace state uses separate keys so nested query/acquisition callbacks preserve
// both the caller's context values and each other's completion functions.
type queryMetricsKey struct{}
type acquireMetricsKey struct{}
type batchMetricsKey struct{}
type metricsTracer struct{ registry *observability.Registry }

var _ pgx.QueryTracer = (*metricsTracer)(nil)
var _ pgx.BatchTracer = (*metricsTracer)(nil)
var _ pgxpool.AcquireTracer = (*metricsTracer)(nil)

func (tracer *metricsTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	traced, finish := observability.Start(observability.WithRegistry(ctx, tracer.registry), observability.DatabaseQuery)
	return context.WithValue(traced, queryMetricsKey{}, finish)
}
func (*metricsTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if finish, ok := ctx.Value(queryMetricsKey{}).(func(observability.Outcome)); ok {
		finish(observability.OutcomeForError(data.Err))
	}
}
func (tracer *metricsTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	traced, finish := observability.Start(observability.WithRegistry(ctx, tracer.registry), observability.DatabaseAcquire)
	return context.WithValue(traced, acquireMetricsKey{}, finish)
}
func (*metricsTracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	if finish, ok := ctx.Value(acquireMetricsKey{}).(func(observability.Outcome)); ok {
		finish(observability.OutcomeForError(data.Err))
	}
}

func (tracer *metricsTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	traced, finish := observability.Start(observability.WithRegistry(ctx, tracer.registry), observability.DatabaseQuery)
	return context.WithValue(traced, batchMetricsKey{}, finish)
}

func (*metricsTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (*metricsTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	if finish, ok := ctx.Value(batchMetricsKey{}).(func(observability.Outcome)); ok {
		finish(observability.OutcomeForError(data.Err))
	}
}
