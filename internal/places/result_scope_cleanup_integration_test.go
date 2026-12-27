//go:build integration

package places

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestPlacesResultScopeCleanupAndCompleteMemberDeletion(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	userID, sessionID, firstLibrary := insertResultScopeCleanupFixture(t, ctx, pool, suffix+".first")
	_, _, secondLibrary := insertResultScopeCleanupFixture(t, ctx, pool, suffix+".second")
	repository := &ResultRepository{pool: pool, now: time.Now}
	t.Run("expired raw selector is physically deleted without create", func(t *testing.T) {
		resultID := insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{firstLibrary}, true)
		deleted, err := repository.CleanupExpiredResultScopes(ctx, 1)
		if err != nil || deleted != 1 {
			t.Fatalf("CleanupExpiredResultScopes()=%d,%v", deleted, err)
		}
		assertResultScopeAbsent(t, ctx, pool, resultID)
	})
	t.Run("one maintenance call drains successive bounded expired batches", func(t *testing.T) {
		resultIDs := make([]string, 0, 5)
		for range 5 {
			resultIDs = append(resultIDs, insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{firstLibrary}, true))
		}
		deleted, err := repository.CleanupExpiredResultScopes(ctx, 2)
		if err != nil || deleted != len(resultIDs) {
			t.Fatalf("CleanupExpiredResultScopes()=%d,%v, want %d,nil", deleted, err, len(resultIDs))
		}
		for _, resultID := range resultIDs {
			assertResultScopeAbsent(t, ctx, pool, resultID)
		}
	})
	t.Run("direct member deletion removes complete parent", func(t *testing.T) {
		resultID := insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{firstLibrary, secondLibrary}, false)
		if _, err := pool.Exec(ctx, `DELETE FROM carlina.places_result_scope_members WHERE result_id=$1::uuid AND library_id=$2::uuid`, resultID, firstLibrary); err != nil {
			t.Fatal(err)
		}
		assertResultScopeAbsent(t, ctx, pool, resultID)
	})
	t.Run("sole member deletion removes raw selector", func(t *testing.T) {
		resultID := insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{firstLibrary}, false)
		if _, err := pool.Exec(ctx, `DELETE FROM carlina.places_result_scope_members WHERE result_id=$1::uuid`, resultID); err != nil {
			t.Fatal(err)
		}
		assertResultScopeAbsent(t, ctx, pool, resultID)
	})
	t.Run("library cascade removes complete parent", func(t *testing.T) {
		_, _, libraryID := insertResultScopeCleanupFixture(t, ctx, pool, suffix+".cascade")
		resultID := insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{libraryID}, false)
		deleteResultScopeFixtureLibrary(t, ctx, pool, libraryID)
		assertResultScopeAbsent(t, ctx, pool, resultID)
	})
	t.Run("truncate scope tables is rejected", func(t *testing.T) {
		resultID := insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{firstLibrary}, false)
		for _, statement := range []string{
			`TRUNCATE carlina.places_result_scope_members`,
			`TRUNCATE carlina.places_result_scopes CASCADE`,
		} {
			_, err := pool.Exec(ctx, statement)
			var postgres *pgconn.PgError
			if !errors.As(err, &postgres) || postgres.Code != "55000" {
				t.Fatalf("%s error=%v, want SQLSTATE 55000", statement, err)
			}
		}
		var retained int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.places_result_scopes WHERE result_id=$1::uuid`, resultID).Scan(&retained); err != nil {
			t.Fatal(err)
		}
		if retained != 1 {
			t.Fatalf("truncate guard did not retain private selector, count=%d", retained)
		}
	})
}

// deleteResultScopeFixtureLibrary strips only the setup-generated schema 57/59
// authority rows that deliberately make ordinary libraries non-deletable. The
// final library delete runs with all production triggers enabled, so this test
// still exercises the places-result member FK cascade and its complete-parent
// deletion trigger. ALTER TABLE and all cleanup stay in one transaction; an
// early failure rolls every trigger state change back with the transaction.
func deleteResultScopeFixtureLibrary(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	statements := []struct {
		query       string
		withLibrary bool
	}{
		{query: `ALTER TABLE carlina.library_background_pregeneration_current DISABLE TRIGGER library_background_pregeneration_current_rewrite_guard`},
		{query: `ALTER TABLE carlina.library_background_pregeneration_profiles DISABLE TRIGGER library_background_pregeneration_profiles_immutable`},
		{query: `DELETE FROM carlina.library_background_pregeneration_current WHERE library_id=$1::uuid`, withLibrary: true},
		{query: `DELETE FROM carlina.library_background_pregeneration_profiles WHERE library_id=$1::uuid`, withLibrary: true},
		{query: `ALTER TABLE carlina.library_background_pregeneration_current ENABLE TRIGGER library_background_pregeneration_current_rewrite_guard`},
		{query: `ALTER TABLE carlina.library_background_pregeneration_profiles ENABLE TRIGGER library_background_pregeneration_profiles_immutable`},
		// Delete membership first because its schema-57 observer advances the
		// visibility epoch while the library still exists.
		{query: `DELETE FROM carlina.library_memberships WHERE library_id=$1::uuid`, withLibrary: true},
		{query: `DELETE FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, withLibrary: true},
		{query: `DELETE FROM carlina.libraries WHERE library_id=$1::uuid`, withLibrary: true},
	}
	for _, statement := range statements {
		var args []any
		if statement.withLibrary {
			args = []any{libraryID}
		}
		if _, err := tx.Exec(ctx, statement.query, args...); err != nil {
			t.Fatalf("%s: %v", statement.query, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPlacesResultScopeSameSessionCapRaceIsOpaque(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	userID, sessionID, libraryID := insertResultScopeCleanupFixture(t, ctx, pool, suffix+".cap")
	for range maximumActiveScopesPerSession - 2 {
		insertResultScopeRow(t, ctx, pool, userID, sessionID, []string{libraryID}, false)
	}
	repository, err := NewResultRepository(pool, cleanupResultScopeResolver{scope: Scope{
		CacheKey:            "cap-race",
		Libraries:           []LibraryAccess{{LibraryID: libraryID, Precision: PrecisionExact}},
		CoarseGeohashLength: 5,
	}})
	if err != nil {
		t.Fatal(err)
	}
	input := ResultScopeCreateInput{
		Actor:          ResultActor{UserID: userID, SessionID: sessionID},
		MapFilterToken: "test-map-token",
		Bounds:         Bounds{West: 19, South: 49, East: 21, North: 51},
	}
	type outcome struct{ err error }
	results := make(chan outcome, 4)
	var group sync.WaitGroup
	for range 4 {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := repository.CreateResultScope(ctx, input)
			results <- outcome{err: err}
		}()
	}
	group.Wait()
	close(results)
	created, unavailable := 0, 0
	for result := range results {
		switch {
		case result.err == nil:
			created++
		case errors.Is(result.err, ErrResultScopeUnavailable):
			unavailable++
		default:
			t.Fatalf("same-session cap race leaked unexpected error: %v", result.err)
		}
	}
	if created != 2 || unavailable != 2 {
		t.Fatalf("same-session cap race created=%d unavailable=%d, want 2/2", created, unavailable)
	}
	var active int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.places_result_scopes WHERE session_id=$1::uuid AND expires_at>clock_timestamp()`, sessionID).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != maximumActiveScopesPerSession {
		t.Fatalf("active scope count=%d, want %d", active, maximumActiveScopesPerSession)
	}
}

func TestPlacesResultScopeTransactionalResolutionUsesCallerDeadlineAndFreshRetryAuthority(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	userID, sessionID, libraryID := insertResultScopeCleanupFixture(t, ctx, pool, suffix+".transactional")
	scope := Scope{CacheKey: "transactional", Libraries: []LibraryAccess{{LibraryID: libraryID, Precision: PrecisionExact}}, CoarseGeohashLength: 5}
	input := ResultScopeCreateInput{
		Actor:          ResultActor{UserID: userID, SessionID: sessionID},
		MapFilterToken: "test-map-token",
		Bounds:         Bounds{West: 19, South: 49, East: 21, North: 51},
	}
	t.Run("slow first transactional resolve is not constrained by retry budget", func(t *testing.T) {
		delay := resultScopeSerializationBudget + 200*time.Millisecond
		resolver := &transactionalCleanupResolver{scope: scope, firstDelay: delay}
		repository := &ResultRepository{pool: pool, resolver: resolver, now: time.Now}
		started := time.Now()
		result, createErr := repository.CreateResultScope(ctx, input)
		if createErr != nil || result.ID == "" {
			t.Fatalf("CreateResultScope() = %+v, %v", result, createErr)
		}
		if elapsed := time.Since(started); elapsed < delay {
			t.Fatalf("transactional resolver returned too early: %s, want at least %s", elapsed, delay)
		}
		if resolver.outsideCalls != 0 || resolver.transactionCalls != 1 {
			t.Fatalf("resolver calls outside=%d transaction=%d, want 0/1", resolver.outsideCalls, resolver.transactionCalls)
		}
	})
	t.Run("serialization retry re-resolves revoked authority in its new transaction", func(t *testing.T) {
		resolver := &transactionalCleanupResolver{scope: scope, unavailableAfterTransactionCall: 1}
		repository := &ResultRepository{
			pool:     &firstSerializationFailurePool{pool: pool},
			resolver: resolver,
			now:      time.Now,
		}
		if _, createErr := repository.CreateResultScope(ctx, input); !errors.Is(createErr, ErrResultScopeUnavailable) {
			t.Fatalf("CreateResultScope() = %v, want unavailable after simulated revocation", createErr)
		}
		if resolver.outsideCalls != 0 || resolver.transactionCalls != 2 {
			t.Fatalf("resolver calls outside=%d transaction=%d, want 0/2", resolver.outsideCalls, resolver.transactionCalls)
		}
	})
}

type cleanupResultScopeResolver struct{ scope Scope }

func (resolver cleanupResultScopeResolver) ResolveResultMapAccess(context.Context, string, string, string) (Scope, error) {
	return resolver.scope, nil
}

type transactionalCleanupResolver struct {
	scope                           Scope
	firstDelay                      time.Duration
	unavailableAfterTransactionCall int
	outsideCalls                    int
	transactionCalls                int
}

func (resolver *transactionalCleanupResolver) ResolveResultMapAccess(context.Context, string, string, string) (Scope, error) {
	resolver.outsideCalls++
	return resolver.scope, nil
}

func (resolver *transactionalCleanupResolver) ResolveResultMapAccessInTransaction(ctx context.Context, _ pgx.Tx, _ string, _ string, _ string) (Scope, error) {
	resolver.transactionCalls++
	if resolver.transactionCalls == 1 && resolver.firstDelay > 0 {
		timer := time.NewTimer(resolver.firstDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return Scope{}, ctx.Err()
		case <-timer.C:
		}
	}
	if resolver.unavailableAfterTransactionCall > 0 && resolver.transactionCalls > resolver.unavailableAfterTransactionCall {
		return Scope{}, ErrResultScopeUnavailable
	}
	return resolver.scope, nil
}

type firstSerializationFailurePool struct {
	pool  *pgxpool.Pool
	first bool
}

func (pool *firstSerializationFailurePool) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	tx, err := pool.pool.BeginTx(ctx, options)
	if err != nil || pool.first {
		return tx, err
	}
	pool.first = true
	return firstSerializationFailureTx{Tx: tx}, nil
}

type firstSerializationFailureTx struct{ pgx.Tx }

func (tx firstSerializationFailureTx) Commit(context.Context) error {
	return &pgconn.PgError{Code: "40001", Message: "simulated serialization failure"}
}

func insertResultScopeCleanupFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) (string, string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var userID, sessionID, storeID, libraryID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES($1) RETURNING user_id::text`, "Places cleanup "+key).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,md5(random()::text)||md5(random()::text),md5(random()::text)||md5(random()::text),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hour') RETURNING session_id::text`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "places.cleanup."+key).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, tx,
		"places.cleanup."+key, "Places cleanup "+key, storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return userID, sessionID, libraryID
}

func insertResultScopeRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, sessionID string, libraries []string, expired bool) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	created, expires := "clock_timestamp()", "clock_timestamp()+interval '5 minutes'"
	if expired {
		created, expires = "clock_timestamp()-interval '10 minutes'", "clock_timestamp()-interval '5 minutes'"
	}
	selector := catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{}}
	selectorDocument, err := selector.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var resultID string
	if err := tx.QueryRow(ctx, fmt.Sprintf(`INSERT INTO carlina.places_result_scopes(selector_version,selector_digest,selector_document,user_id,session_id,west,south,east,north,crosses_antimeridian,coarse_geohash_length,created_at,expires_at) VALUES('places-result-v2',$1,$2::jsonb,$3::uuid,$4::uuid,19,49,21,51,false,5,%s,%s) RETURNING result_id::text`, created, expires), selector.Digest(), selectorDocument, userID, sessionID).Scan(&resultID); err != nil {
		t.Fatal(err)
	}
	for _, libraryID := range libraries {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.places_result_scope_members(result_id,library_id) VALUES($1::uuid,$2::uuid)`, resultID, libraryID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return resultID
}

func assertResultScopeAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, resultID string) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.places_result_scopes WHERE result_id=$1::uuid`, resultID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("result scope %s still retains private selector", resultID)
	}
}
