//go:build integration

package catalog

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestDerivativePreparationStatusRetriesAbsentStateSerializationPostgreSQL(t *testing.T) {
	base, _, pool := openSchema59Catalog(t)
	ctx, cancel := context.WithTimeout(base, 45*time.Second)
	defer cancel()
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("dpsretry"))
	assertDerivativePreparationStatusStateAbsent(t, ctx, pool, fixture.LibraryID)

	trace := newDerivativePreparationStatusRetryTrace(true, false)
	t.Cleanup(trace.unpause)
	tracedRepository := newDerivativePreparationStatusRetryRepository(t, ctx, pool, trace)

	done := make(chan derivativePreparationStatusRetryResult, 1)
	go func() {
		status, err := tracedRepository.DerivativePreparationStatus(ctx,
			derivativePreparationRetryActor(fixture), fixture.LibraryID)
		done <- derivativePreparationStatusRetryResult{status: status, err: err}
	}()
	trace.waitForFirstInsert(t, ctx, done)

	concurrent, err := repository.DerivativePreparationStatus(ctx,
		derivativePreparationRetryActor(fixture), fixture.LibraryID)
	if err != nil {
		trace.unpause()
		t.Fatalf("concurrent status did not create the initially absent state: %v", err)
	}
	assertEmptyDerivativePreparationStatus(t, concurrent)
	trace.releaseFirstInsert()

	result := derivativePreparationRetryAwait(t, ctx, done)
	trace.unpause()
	if result.err != nil {
		t.Fatalf("status did not succeed after serialization retry: %v", result.err)
	}
	assertEmptyDerivativePreparationStatus(t, result.status)
	trace.requireCounts(t, 2, 1, 2)
}

func TestDerivativePreparationStatusRetryRechecksAuthorizationPostgreSQL(t *testing.T) {
	base, _, pool := openSchema59Catalog(t)
	ctx, cancel := context.WithTimeout(base, 45*time.Second)
	defer cancel()
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("dpsrevoke"))
	assertDerivativePreparationStatusStateAbsent(t, ctx, pool, fixture.LibraryID)

	trace := newDerivativePreparationStatusRetryTrace(true, true)
	t.Cleanup(trace.unpause)
	tracedRepository := newDerivativePreparationStatusRetryRepository(t, ctx, pool, trace)

	done := make(chan derivativePreparationStatusRetryResult, 1)
	go func() {
		status, err := tracedRepository.DerivativePreparationStatus(ctx,
			derivativePreparationRetryActor(fixture), fixture.LibraryID)
		done <- derivativePreparationStatusRetryResult{status: status, err: err}
	}()
	trace.waitForFirstInsert(t, ctx, done)

	concurrent, err := repository.DerivativePreparationStatus(ctx,
		derivativePreparationRetryActor(fixture), fixture.LibraryID)
	if err != nil {
		trace.unpause()
		t.Fatalf("concurrent status did not create the initially absent state: %v", err)
	}
	assertEmptyDerivativePreparationStatus(t, concurrent)
	trace.releaseFirstInsert()
	trace.waitForSecondAuthorization(t, ctx, done)

	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='derivative_preparation_retry_test' WHERE session_id=$1::uuid`, fixture.Actor.SessionID); err != nil {
		trace.unpause()
		t.Fatalf("revoke actor session between retry authorization and query: %v", err)
	}
	trace.releaseSecondAuthorization()
	result := derivativePreparationRetryAwait(t, ctx, done)
	trace.unpause()
	if !errors.Is(result.err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("status after retry authorization revocation = %v, want access denied", result.err)
	}
	if result.status != (DerivativePreparationStatus{}) {
		t.Fatalf("status leaked after retry authorization revocation: %+v", result.status)
	}
	trace.requireCounts(t, 1, 1, 2)
}

func derivativePreparationRetryActor(fixture testsupport.Schema54Fixture) DerivativePreparationActor {
	return DerivativePreparationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: fixture.Actor.RequestID,
	}
}

func assertDerivativePreparationStatusStateAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid)`, libraryID).Scan(&exists); err != nil {
		t.Fatalf("check initially absent derivative preparation state: %v", err)
	}
	if exists {
		t.Fatal("fixture unexpectedly has derivative preparation state before interleaving")
	}
}

func assertEmptyDerivativePreparationStatus(t *testing.T, status DerivativePreparationStatus) {
	t.Helper()
	if status.Generation != 0 || status.Run != nil || status.Replayed {
		t.Fatalf("empty derivative preparation status = %+v, want generation zero with no run", status)
	}
}

func newDerivativePreparationStatusRetryRepository(t *testing.T, ctx context.Context, pool *pgxpool.Pool, trace *derivativePreparationStatusRetryTrace) *Repository {
	t.Helper()
	config := pool.Config().Copy()
	config.ConnConfig.Tracer = trace
	tracedPool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("create traced derivative preparation status pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)
	repository, err := New(tracedPool)
	if err != nil {
		t.Fatalf("create traced derivative preparation status repository: %v", err)
	}
	return repository
}

type derivativePreparationStatusRetryTrace struct {
	firstInsertPaused       chan struct{}
	firstInsertRelease      chan struct{}
	secondAuthorizationHeld chan struct{}
	secondAuthRelease       chan struct{}
	pauseFirstInsert        bool
	pauseSecondAuth         bool
	firstInsertOnce         sync.Once
	secondAuthOnce          sync.Once
	insertStarts            atomic.Int64
	authorizationStarts     atomic.Int64
	serializationFailures   atomic.Int64
}

type derivativePreparationStatusRetryResult struct {
	status DerivativePreparationStatus
	err    error
}

type derivativePreparationStatusRetryTraceContextKey struct{}

func newDerivativePreparationStatusRetryTrace(pauseFirstInsert, pauseSecondAuth bool) *derivativePreparationStatusRetryTrace {
	return &derivativePreparationStatusRetryTrace{
		firstInsertPaused:       make(chan struct{}),
		firstInsertRelease:      make(chan struct{}),
		secondAuthorizationHeld: make(chan struct{}),
		secondAuthRelease:       make(chan struct{}),
		pauseFirstInsert:        pauseFirstInsert,
		pauseSecondAuth:         pauseSecondAuth,
	}
}

func (trace *derivativePreparationStatusRetryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	query := strings.Join(strings.Fields(strings.ToLower(data.SQL)), " ")
	if strings.HasPrefix(query, "insert into carlina.library_derivative_preparation_states") {
		trace.insertStarts.Add(1)
		ctx = context.WithValue(ctx, derivativePreparationStatusRetryTraceContextKey{}, true)
		if trace.pauseFirstInsert {
			trace.firstInsertOnce.Do(func() {
				close(trace.firstInsertPaused)
				select {
				case <-trace.firstInsertRelease:
				case <-ctx.Done():
				}
			})
		}
	}
	if strings.HasPrefix(query, "select s.session_id::text from carlina.sessions") {
		if trace.authorizationStarts.Add(1) == 2 && trace.pauseSecondAuth {
			trace.secondAuthOnce.Do(func() {
				close(trace.secondAuthorizationHeld)
				select {
				case <-trace.secondAuthRelease:
				case <-ctx.Done():
				}
			})
		}
	}
	return ctx
}

func (trace *derivativePreparationStatusRetryTrace) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	marked, _ := ctx.Value(derivativePreparationStatusRetryTraceContextKey{}).(bool)
	if !marked || data.Err == nil {
		return
	}
	var postgres *pgconn.PgError
	if errors.As(data.Err, &postgres) && postgres.Code == "40001" {
		trace.serializationFailures.Add(1)
	}
}

func (trace *derivativePreparationStatusRetryTrace) waitForFirstInsert(t *testing.T, ctx context.Context, done <-chan derivativePreparationStatusRetryResult) {
	t.Helper()
	select {
	case <-trace.firstInsertPaused:
	case result := <-done:
		t.Fatalf("status finished before initial state insert barrier: %+v, %v", result.status, result.err)
	case <-ctx.Done():
		t.Fatalf("waiting for initial state insert barrier: %v", ctx.Err())
	}
}

func (trace *derivativePreparationStatusRetryTrace) waitForSecondAuthorization(t *testing.T, ctx context.Context, done <-chan derivativePreparationStatusRetryResult) {
	t.Helper()
	select {
	case <-trace.secondAuthorizationHeld:
	case result := <-done:
		t.Fatalf("status finished before retry authorization barrier: %+v, %v", result.status, result.err)
	case <-ctx.Done():
		t.Fatalf("waiting for retry authorization barrier: %v", ctx.Err())
	}
}

func derivativePreparationRetryAwait(t *testing.T, ctx context.Context, done <-chan derivativePreparationStatusRetryResult) derivativePreparationStatusRetryResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		t.Fatalf("waiting for derivative preparation status result: %v", ctx.Err())
		return derivativePreparationStatusRetryResult{}
	}
}

func (trace *derivativePreparationStatusRetryTrace) releaseFirstInsert() {
	select {
	case <-trace.firstInsertRelease:
	default:
		close(trace.firstInsertRelease)
	}
}

func (trace *derivativePreparationStatusRetryTrace) releaseSecondAuthorization() {
	select {
	case <-trace.secondAuthRelease:
	default:
		close(trace.secondAuthRelease)
	}
}

func (trace *derivativePreparationStatusRetryTrace) unpause() {
	trace.releaseFirstInsert()
	trace.releaseSecondAuthorization()
}

func (trace *derivativePreparationStatusRetryTrace) requireCounts(t *testing.T, wantInserts, wantSerializationFailures, wantAuthorizations int64) {
	t.Helper()
	if got := trace.insertStarts.Load(); got != wantInserts {
		t.Errorf("state INSERT attempts = %d, want %d", got, wantInserts)
	}
	if got := trace.serializationFailures.Load(); got != wantSerializationFailures {
		t.Errorf("state INSERT serialization failures = %d, want %d", got, wantSerializationFailures)
	}
	if got := trace.authorizationStarts.Load(); got != wantAuthorizations {
		t.Errorf("authorization checks = %d, want %d", got, wantAuthorizations)
	}
}
