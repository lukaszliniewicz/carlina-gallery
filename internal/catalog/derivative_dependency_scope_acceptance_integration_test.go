//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestDerivativeDependencyRequiresExactBindingScopePostgreSQL proves that a
// same-policy reactivation gets a fresh dependency attempt and that a stale
// binding cannot schedule or reuse the old attempt.
func TestDerivativeDependencyRequiresExactBindingScopePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := testsupport.Schema54Suffix("dependency-scope")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "catalog.dependency-scope."+suffix)
	scope := dependencyTestScope(t, ctx, pool, fixture.LibraryID)
	variantID := derivativeVariantForTest(t, ctx, pool, fixture.PolicyID, "lightbox", "jpeg")
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	ensure := func(requestScope derivativePolicyScope) (bool, error) {
		t.Helper()
		tx, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			return false, beginErr
		}
		scheduled, ensureErr := EnsureDerivativeDependencyTx(ctx, tx, jobRepository, DerivativeDependencyRequest{
			RevisionID: fixture.SourceRevisionID, AssetID: fixture.SourceAssetID, LibraryID: fixture.LibraryID,
			PolicyID: requestScope.PolicyID, PolicyBindingID: requestScope.BindingID,
			PolicyBindingGeneration: requestScope.Generation, PolicyDefinitionDigest: requestScope.DefinitionDigest,
			RecipeKey: "lightbox", FormatKey: "jpeg",
		})
		if ensureErr != nil {
			_ = tx.Rollback(ctx)
			return scheduled, ensureErr
		}
		if commitErr := tx.Commit(ctx); commitErr != nil {
			return false, commitErr
		}
		return scheduled, nil
	}

	firstScheduled, err := ensure(scope)
	if err != nil || !firstScheduled {
		t.Fatalf("first exact dependency = scheduled=%t, err=%v; want scheduled", firstScheduled, err)
	}
	firstCount := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID)
	if firstCount != 1 {
		t.Fatalf("first exact dependency attempts = %d, want 1", firstCount)
	}
	if current, err := ensure(scope); err != nil || !current {
		t.Fatalf("same exact dependency reuse = current=%t, err=%v; want current/no new attempt", current, err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != firstCount {
		t.Fatalf("same exact dependency attempts = %d, want %d", got, firstCount)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testsupport.ActivateTypedBindingFixtureTx(ctx, tx, fixture.LibraryID, fixture.PolicyID, suffix+"-reactivation"); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	newScope := dependencyTestScope(t, ctx, pool, fixture.LibraryID)
	if newScope.BindingID == scope.BindingID || newScope.Generation <= scope.Generation || newScope.PolicyID != scope.PolicyID {
		t.Fatalf("same-policy reactivation scope = %+v, old=%+v", newScope, scope)
	}

	if scheduled, err := ensure(scope); scheduled || !errors.Is(err, ErrDerivativeTargetStale) {
		t.Fatalf("stale dependency scope = scheduled=%t, err=%v; want stale/no scheduling", scheduled, err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != firstCount {
		t.Fatalf("stale dependency attempts = %d, want %d", got, firstCount)
	}
	if current, err := ensure(newScope); err != nil || !current {
		t.Fatalf("new exact dependency scope = current=%t, err=%v; want current/new attempt", current, err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != firstCount+1 {
		t.Fatalf("new exact dependency attempts = %d, want %d", got, firstCount+1)
	}
}

// TestDerivativeDependencySourceBindingLockPrecedesAssetWitnessPostgreSQL
// creates the source-writer half of the canonical binding -> asset lock graph.
// The dependency must wait on the binding before it can hold an asset witness;
// otherwise the writer's binding -> asset update would deadlock with the
// dependency's asset -> binding sequence.
func TestDerivativeDependencySourceBindingLockPrecedesAssetWitnessPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := testsupport.Schema54Suffix("dependency-lock-order")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "catalog.dependency-lock-order."+suffix)
	scope := dependencyTestScope(t, ctx, pool, fixture.LibraryID)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(ctx) }()
	var sourceBindingID string
	if err := writer.QueryRow(ctx, `
		SELECT source_binding_id::text
		FROM carlina.source_assets
		WHERE asset_id=$1::uuid AND library_id=$2::uuid`, fixture.SourceAssetID, fixture.LibraryID).
		Scan(&sourceBindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `
		SELECT source_binding_id
		FROM carlina.source_bindings
		WHERE source_binding_id=$1::uuid AND library_id=$2::uuid
		FOR UPDATE`, sourceBindingID, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	type dependencyResult struct {
		current bool
		err     error
	}
	dependencyDone := make(chan dependencyResult, 1)
	go func() {
		transaction, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			dependencyDone <- dependencyResult{err: beginErr}
			return
		}
		current, ensureErr := EnsureDerivativeDependencyTx(ctx, transaction, jobRepository, DerivativeDependencyRequest{
			RevisionID: fixture.SourceRevisionID, AssetID: fixture.SourceAssetID, LibraryID: fixture.LibraryID,
			PolicyID: scope.PolicyID, PolicyBindingID: scope.BindingID,
			PolicyBindingGeneration: scope.Generation, PolicyDefinitionDigest: scope.DefinitionDigest,
			RecipeKey: "lightbox", FormatKey: "jpeg",
		})
		if ensureErr != nil {
			_ = transaction.Rollback(ctx)
			dependencyDone <- dependencyResult{current: current, err: ensureErr}
			return
		}
		commitErr := transaction.Commit(ctx)
		dependencyDone <- dependencyResult{current: current, err: commitErr}
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, 10*time.Second)
	defer waitCancel()
	if err := waitForDerivativeDependencyBindingWaiter(waitCtx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `SET LOCAL lock_timeout='500ms'`); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `
		UPDATE carlina.assets SET updated_at=clock_timestamp()
		WHERE asset_id=$1::uuid AND library_id=$2::uuid`, fixture.SourceAssetID, fixture.LibraryID); err != nil {
		t.Fatalf("source writer asset witness after binding waiter = %v; dependency acquired asset before binding", err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	result := <-dependencyDone
	if result.err != nil || !result.current {
		t.Fatalf("dependency after binding-first writer = current=%t, err=%v", result.current, result.err)
	}
}

func waitForDerivativeDependencyBindingWaiter(ctx context.Context, pool *pgxpool.Pool) error {
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock'
				  AND query LIKE '%FROM carlina.source_assets AS source_asset%'
				  AND query LIKE '%FOR UPDATE OF binding%'
			)`).Scan(&waiting); err != nil {
			return fmt.Errorf("inspect derivative dependency binding waiter: %w", err)
		}
		if waiting {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for derivative dependency binding waiter: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func dependencyTestScope(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) derivativePolicyScope {
	t.Helper()
	var scope derivativePolicyScope
	if err := pool.QueryRow(ctx, `
		SELECT binding_id::text, generation, policy_id::text, policy_definition_digest
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid`, libraryID).Scan(
		&scope.BindingID, &scope.Generation, &scope.PolicyID, &scope.DefinitionDigest); err != nil {
		t.Fatal(err)
	}
	return scope
}

func TestAnalysisInputsAreMadeOnce(t *testing.T) {
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store, err := storage.NewLocalStore("catalog.analysis", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "analysis", "catalog.analysis")
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	variantID := derivativeVariantForTest(t, ctx, pool, fixture.PolicyID, "screen", "jpeg")
	photos := []string{fixture.SourceAssetID, fixture.ManagedAssetID, fixture.UserID}
	for range 2 {
		if err := browser.PrepareAnalysisInputs(ctx, fixture.LibraryID, "screen", photos); err != nil {
			t.Fatal(err)
		}
	}
	for _, revisionID := range []string{fixture.SourceRevisionID, fixture.ManagedRevisionID} {
		if got := derivativeAttemptCount(t, ctx, pool, revisionID, variantID); got != 1 {
			t.Fatalf("%d pictures ordered, want 1", got)
		}
	}
}
