//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBrowserCatalogRequiresLiveSourceAuthority(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.visibility." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogSourceVisibility(t, ctx, browser, fixture, true)
	options, err := browser.DownloadOptions(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || options.AssetID != fixture.SourceAssetID || options.RevisionID != fixture.SourceRevisionID ||
		options.Filename != "source.jpg" || options.MediaType != "image/jpeg" || options.Bytes != 128 ||
		options.Width != 32 || options.Height != 24 || !options.RangeSupported ||
		(options.DerivativeDownloadsState != "available" && options.DerivativeDownloadsState != "unavailable") ||
		(options.DerivativeDownloadsState == "available" && len(options.Derivatives) == 0) ||
		(options.DerivativeDownloadsState == "unavailable" && len(options.Derivatives) != 0) {
		t.Fatalf("DownloadOptions(member) = %+v, %v", options, err)
	}
	serializedOptions, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	var optionFields map[string]json.RawMessage
	if err := json.Unmarshal(serializedOptions, &optionFields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"asset_id", "revision_id", "filename", "media_type", "bytes", "width", "height", "range_supported", "derivative_downloads_state", "derivatives"} {
		if _, exists := optionFields[key]; !exists {
			t.Errorf("download options omitted %q: %s", key, serializedOptions)
		}
	}
	if len(optionFields) != 10 || strings.Contains(string(serializedOptions), "/Photos/") ||
		strings.Contains(string(serializedOptions), "object_key") || strings.Contains(string(serializedOptions), "backend_key") {
		t.Fatalf("download options projection leaked unsafe storage or source facts: %s", serializedOptions)
	}
	var nonMemberID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, $2) RETURNING user_id::text
	`, "catalog.download-options.non-member."+suffix, "Catalog Download Options Non-member "+suffix).Scan(&nonMemberID); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.DownloadOptions(ctx, nonMemberID, fixture.SourceAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DownloadOptions(non-member) error = %v, want ErrNotFound", err)
	}
	if _, err := browser.OpenOriginalRevision(ctx, fixture.UserID, fixture.SourceAssetID,
		fixture.SourceRevisionID, ByteRange{Present: true, Start: 128, End: -1}); !errors.Is(err, storage.ErrRangeNotSatisfiable) {
		t.Fatalf("OpenOriginalRevision(current) error = %v, want range-not-satisfiable after authorization", err)
	}
	if _, err := browser.OpenOriginalRevision(ctx, fixture.UserID, fixture.SourceAssetID,
		fixture.ManagedRevisionID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenOriginalRevision(non-current) error = %v, want ErrNotFound", err)
	}

	for _, test := range []struct {
		name    string
		disable func(context.Context)
		restore func(context.Context)
	}{
		{
			name: "source owner is disabled",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.users
					SET state = 'disabled', disabled_at = clock_timestamp()
					WHERE user_id = $1::uuid`, fixture.SourceOwnerID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.users SET state = 'active', disabled_at = NULL
					WHERE user_id = $1::uuid`, fixture.SourceOwnerID)
			},
		},
		{
			name: "source owner membership is revoked",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.library_memberships
					SET state = 'revoked', revoked_at = clock_timestamp(),
						membership_revision = membership_revision + 1, updated_at = clock_timestamp()
					WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, fixture.SourceOwnerID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.library_memberships
					SET state = 'active', revoked_at = NULL,
						membership_revision = membership_revision + 1, updated_at = clock_timestamp()
					WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, fixture.SourceOwnerID)
			},
		},
		{
			name: "source object missing",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_objects
					SET state = 'missing', missing_at = clock_timestamp()
					WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_objects
					SET state = 'active', missing_at = NULL
					WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
			},
		},
		{
			name: "source object trash pending is not deliverable",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityFixtureExec(t, ctx, pool, `
					UPDATE carlina.source_objects SET mutation_state='trash_pending'
					WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityFixtureExec(t, ctx, pool, `
					UPDATE carlina.source_objects SET mutation_state='active'
					WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
			},
		},
		{
			name: "source object trashed is not deliverable",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityFixtureExec(t, ctx, pool, `
					UPDATE carlina.source_objects SET mutation_state='trashed'
					WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityFixtureExec(t, ctx, pool, `
					UPDATE carlina.source_objects SET mutation_state='active'
					WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
			},
		},
		{
			name: "cached materialization no longer matches live source version",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_objects
					SET etag = '"catalog-v2"', updated_at = clock_timestamp()
					WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_objects
					SET etag = '"catalog-v1"', updated_at = clock_timestamp()
					WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
			},
		},
		{
			name: "same tuple but renamed and re-timestamped source requires successor materialization",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_objects
					SET name = 'source-renamed.jpg', modified_at = clock_timestamp(), updated_at = clock_timestamp()
					WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_objects
					SET name = 'source.jpg', modified_at = NULL, updated_at = clock_timestamp()
					WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
			},
		},
		{
			name: "source grant revoked",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_grants
					SET state = 'revoked', revoked_at = clock_timestamp()
					WHERE source_grant_id = $1::uuid`, fixture.SourceGrantID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_grants
					SET state = 'active', revoked_at = NULL
					WHERE source_grant_id = $1::uuid`, fixture.SourceGrantID)
			},
		},
		{
			name: "connector account is non-active",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.connector_accounts
					SET state = 'reauthorization_required'
					WHERE connector_account_id = $1::uuid`, fixture.ConnectorAccountID)
			},
			restore: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.connector_accounts
					SET state = 'active'
					WHERE connector_account_id = $1::uuid`, fixture.ConnectorAccountID)
			},
		},
		{
			name: "app password credential is non-active",
			disable: func(ctx context.Context) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.connector_credentials
					SET state = 'superseded', revoked_at = clock_timestamp()
					WHERE credential_id = $1::uuid`, fixture.CredentialID)
			},
			restore: func(ctx context.Context) {
				fixture.CredentialID = replaceCatalogVisibilityCredential(t, ctx, pool,
					fixture.CredentialID, fixture.ConnectorAccountID)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.disable(ctx)
			assertCatalogSourceVisibility(t, ctx, browser, fixture, false)
			test.restore(ctx)
			assertCatalogSourceVisibility(t, ctx, browser, fixture, true)
		})
	}

	mustCatalogVisibilityExec(t, ctx, pool, `
		DELETE FROM carlina.source_objects WHERE source_object_id = $1::uuid`, fixture.SourceObjectID)
	var remainingSourceAssets int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_assets WHERE asset_id = $1::uuid
	`, fixture.SourceAssetID).Scan(&remainingSourceAssets); err != nil {
		t.Fatal(err)
	}
	if remainingSourceAssets != 0 {
		t.Fatalf("source-object cascade left %d source_assets rows", remainingSourceAssets)
	}
	assertCatalogSourceVisibility(t, ctx, browser, fixture, false)
}

func TestDerivativeSchedulingRequiresLiveSourceAuthority(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.derivative-authority." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	cleanupQueuedSourceVisibilityDerivativeJobs(t, pool, fixture.ManagedRevisionID, fixture.SourceRevisionID)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	dependencyScope := dependencyTestScope(t, ctx, pool, fixture.LibraryID)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	request := DerivativeRequest{Recipe: "lightbox", Formats: []string{"jpeg"}}
	variantID := derivativeVariantForTest(t, ctx, pool, fixture.PolicyID, request.Recipe, request.Formats[0])

	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_grants
		SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid`, fixture.SourceGrantID)
	before := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID)
	beforeAll := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID)
	if _, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, request); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RequestDerivatives() after source revoke error = %v, want ErrNotFound", err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != before {
		t.Fatalf("RequestDerivatives() after source revoke made %d attempts, want %d", got, before)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scheduled, ensureErr := EnsureDerivativeDependencyTx(ctx, transaction, jobRepository, DerivativeDependencyRequest{
		RevisionID: fixture.SourceRevisionID, AssetID: fixture.SourceAssetID, LibraryID: fixture.LibraryID,
		PolicyID: dependencyScope.PolicyID, PolicyBindingID: dependencyScope.BindingID,
		PolicyBindingGeneration: dependencyScope.Generation, PolicyDefinitionDigest: dependencyScope.DefinitionDigest,
		RecipeKey: request.Recipe, FormatKey: request.Formats[0],
	})
	if rollbackErr := transaction.Rollback(ctx); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if scheduled || !errors.Is(ensureErr, ErrSourceAuthorityLost) {
		t.Fatalf("EnsureDerivativeDependencyTx() after source revoke = scheduled=%t, error=%v", scheduled, ensureErr)
	}

	transaction, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.enqueueAutomaticDerivatives(ctx, transaction,
		inspectionTargetFixture(t, ctx, pool, fixture.SourceRevisionID)); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != beforeAll {
		t.Fatalf("automatic scheduling after source revoke made %d source attempts, want %d", got, beforeAll)
	}

	backfill, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.derivative_backfill", Payload: json.RawMessage(`{}`), Priority: 32767,
		IdempotencyKey: "source-authority-backfill-" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	cleanupSourceVisibilityJob(t, jobRepository, backfill.Job.ID)
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, backfill.Job.ID,
		"media", "media.derivative_backfill", "source-authority-backfill", time.Minute)
	if err != nil || claimed.ID != backfill.Job.ID {
		t.Fatalf("Claim(backfill) = %+v, %v", claimed, err)
	}
	completion, err := repository.CompleteDerivativeBackfill(ctx, claimed.CurrentLease(), DerivativeBackfillRequest{
		LibraryID: fixture.LibraryID, PolicyID: fixture.PolicyID,
	})
	if err != nil || !completion.Stale || completion.Continued || completion.Job.State != jobs.StateSucceeded {
		t.Fatalf("CompleteDerivativeBackfill() after source revoke = %+v, %v", completion, err)
	}
	if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != beforeAll {
		t.Fatalf("backfill scheduling after source revoke made %d source attempts, want %d", got, beforeAll)
	}

	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_grants
		SET state = 'active', revoked_at = NULL
		WHERE source_grant_id = $1::uuid`, fixture.SourceGrantID)
	first, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, request)
	if err != nil || !first.Created || len(first.Items) != 1 || first.Items[0].State != "queued" {
		t.Fatalf("RequestDerivatives() after reauthorization = %+v, %v", first, err)
	}
	var firstJobID string
	if err := pool.QueryRow(ctx, `
		SELECT derivative.job_id::text
		FROM carlina.derivatives AS derivative
		WHERE derivative.revision_id = $1::uuid AND derivative.variant_id = $2::uuid
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID, variantID).Scan(&firstJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := jobRepository.RequestCancellation(ctx, firstJobID); err != nil {
		t.Fatal(err)
	}
	second, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, request)
	if err != nil || !second.Created || len(second.Items) != 1 || second.Items[0].State != "queued" {
		t.Fatalf("RequestDerivatives() after cancelled lazy attempt = %+v, %v", second, err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != before+2 {
		t.Fatalf("lazy reauthorization attempts = %d, want %d", got, before+2)
	}
}

func TestDerivativePublicationLocksSourceAuthorityWitnesses(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "publication-locks."+suffix, "publication-locks."+suffix)
	publication, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = publication.Rollback(ctx) }()
	bindingKind, err := lockDerivativeSourceBinding(ctx, publication, fixture.SourceAssetID, fixture.LibraryID)
	if err != nil || bindingKind != "nextcloud_dav" {
		t.Fatalf("lockDerivativeSourceBinding() = %q, %v", bindingKind, err)
	}
	if err := lockCurrentAssetSourceAuthority(ctx, publication, fixture.SourceAssetID, fixture.LibraryID, bindingKind); err != nil {
		t.Fatalf("lockCurrentAssetSourceAuthority() error = %v", err)
	}
	if err := requireCurrentAssetSourceAuthority(ctx, publication, fixture.SourceAssetID, fixture.LibraryID); err != nil {
		t.Fatalf("requireCurrentAssetSourceAuthority() error = %v", err)
	}

	revocation, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = revocation.Rollback(ctx) }()
	if _, err := revocation.Exec(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
		t.Fatal(err)
	}
	_, err = revocation.Exec(ctx, `
		UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid
	`, fixture.SourceGrantID)
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "55P03" {
		t.Fatalf("concurrent source revocation error = %v, want lock_not_available", err)
	}
	if err := revocation.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := publication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid
	`, fixture.SourceGrantID); err != nil {
		t.Fatalf("source revocation after publication transaction error = %v", err)
	}
}

func TestExplicitDerivativePlanRecoversCancelledSourceAttempt(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.automatic-recovery." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	cleanupQueuedSourceVisibilityDerivativeJobs(t, pool, fixture.ManagedRevisionID, fixture.SourceRevisionID)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	variantID := derivativeVariantForTest(t, ctx, pool, fixture.PolicyID, "micro", "jpeg")
	target := inspectionTargetFixture(t, ctx, pool, fixture.SourceRevisionID)
	if err := scheduleExplicitTypedDerivativePlan(ctx, repository, pool, target); err != nil {
		t.Fatal(err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != 1 {
		t.Fatalf("initial explicit-plan attempt count = %d, want 1", got)
	}
	var cancelledJobID string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(derivative.job_id, operation.job_id)::text
		FROM carlina.derivatives AS derivative
		LEFT JOIN carlina.derivative_operations AS operation ON operation.operation_id=derivative.operation_id
		WHERE derivative.revision_id = $1::uuid AND derivative.variant_id = $2::uuid
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID, variantID).Scan(&cancelledJobID); err != nil {
		t.Fatal(err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_grants
		SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid`, fixture.SourceGrantID)
	if cancelled, err := jobRepository.RequestCancellation(ctx, cancelledJobID); err != nil || cancelled.State != jobs.StateCancelled {
		t.Fatalf("RequestCancellation(source-revoked automatic job) = %+v, %v", cancelled, err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_grants
		SET state = 'active', revoked_at = NULL
		WHERE source_grant_id = $1::uuid`, fixture.SourceGrantID)

	errorsByReconciler := make(chan error, 2)
	var reconcilerGroup sync.WaitGroup
	for range 2 {
		reconcilerGroup.Add(1)
		go func() {
			defer reconcilerGroup.Done()
			errorsByReconciler <- scheduleExplicitTypedDerivativePlan(ctx, repository, pool, target)
		}()
	}
	reconcilerGroup.Wait()
	close(errorsByReconciler)
	for reconcileErr := range errorsByReconciler {
		if reconcileErr != nil {
			t.Fatal(reconcileErr)
		}
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != 2 {
		t.Fatalf("concurrent automatic reconciliation attempts = %d, want 2", got)
	}
	var generation int
	var state string
	if err := pool.QueryRow(ctx, `
		SELECT derivative.generation, COALESCE(job.state, operation_job.state)
		FROM carlina.derivatives AS derivative
		LEFT JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		LEFT JOIN carlina.derivative_operations AS operation ON operation.operation_id=derivative.operation_id
		LEFT JOIN carlina.jobs AS operation_job ON operation_job.job_id=operation.job_id
		WHERE derivative.revision_id = $1::uuid AND derivative.variant_id = $2::uuid
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID, variantID).Scan(&generation, &state); err != nil {
		t.Fatal(err)
	}
	if generation <= 1 || state != string(jobs.StateQueued) {
		t.Fatalf("reconciled automatic attempt generation=%d state=%s, want a queued successor generation", generation, state)
	}

	// The backfill worker uses the same fixed-generation scheduler. It must
	// converge on the queued replacement instead of creating a third attempt.
	backfill, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.derivative_backfill", Payload: json.RawMessage(`{}`), Priority: 32767,
		IdempotencyKey: "automatic-recovery-backfill-" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	cleanupSourceVisibilityJob(t, jobRepository, backfill.Job.ID)
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, backfill.Job.ID,
		"media", "media.derivative_backfill", "automatic-recovery-backfill", time.Minute)
	if err != nil || claimed.ID != backfill.Job.ID {
		t.Fatalf("Claim(automatic recovery backfill) = %+v, %v", claimed, err)
	}
	if _, err := repository.CompleteDerivativeBackfill(ctx, claimed.CurrentLease(), DerivativeBackfillRequest{
		LibraryID: fixture.LibraryID, PolicyID: fixture.PolicyID,
	}); err != nil {
		t.Fatal(err)
	}
	if got := derivativeAttemptCount(t, ctx, pool, fixture.SourceRevisionID, variantID); got != 2 {
		t.Fatalf("backfill reconciliation attempts = %d, want 2", got)
	}
}

func scheduleExplicitTypedDerivativePlan(ctx context.Context, repository *Repository, pool *pgxpool.Pool, target InspectionTarget) error {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	if _, err := scheduleTypedDerivativePlanForTestTx(ctx, repository, transaction, target); err != nil {
		return err
	}
	return transaction.Commit(ctx)
}

const sourceVisibilityCleanupTimeout = 5 * time.Second

// cleanupQueuedSourceVisibilityDerivativeJobs leaves shared integration
// databases free of fixture-owned work even if an assertion aborts a test.
// It intentionally ignores the affected-row count: successful tests consume
// every queued attempt themselves.
func cleanupQueuedSourceVisibilityDerivativeJobs(t *testing.T, pool *pgxpool.Pool, revisionIDs ...string) {
	t.Helper()
	ownedRevisionIDs := append([]string(nil), revisionIDs...)
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), sourceVisibilityCleanupTimeout)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			UPDATE carlina.jobs AS job
			SET state = 'cancelled', cancel_requested_at = clock_timestamp(),
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			FROM carlina.derivatives AS derivative
			WHERE derivative.job_id = job.job_id
			  AND derivative.revision_id = ANY($1::uuid[])
			  AND job.queue = 'media' AND job.kind = 'media.derivative'
			  AND job.state = 'queued'
		`, ownedRevisionIDs); err != nil {
			t.Errorf("cleanup queued source-visibility derivative jobs: %v", err)
		}
	})
}

// cleanupSourceVisibilityJob is limited to a single fixture backfill job.
// RequestCancellation is terminal-idempotent, so this remains safe after the
// test successfully completes that job.
func cleanupSourceVisibilityJob(t *testing.T, repository *jobs.Repository, jobID string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), sourceVisibilityCleanupTimeout)
		defer cancel()
		if _, err := repository.RequestCancellation(cleanupContext, jobID); err != nil {
			t.Errorf("cleanup fixture media job %s: %v", jobID, err)
		}
	})
}

func derivativeVariantForTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	policyID, recipeKey, formatKey string,
) string {
	t.Helper()
	var variantID string
	if err := pool.QueryRow(ctx, `
		SELECT variant.variant_id::text
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE variant.policy_id = $1::uuid AND recipe.recipe_key = $2 AND format.format_key = $3
	`, policyID, recipeKey, formatKey).Scan(&variantID); err != nil {
		t.Fatal(err)
	}
	return variantID
}

func derivativeAttemptCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	revisionID, variantID string,
) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.derivatives
		WHERE revision_id = $1::uuid AND variant_id = $2::uuid
	`, revisionID, variantID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func derivativeRevisionAttemptCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) int {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.derivatives WHERE revision_id = $1::uuid
	`, revisionID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

type catalogSourceVisibilityFixture struct {
	UserID                  string
	SourceOwnerID           string
	LibraryID               string
	ManagedAssetID          string
	ManagedRevisionID       string
	SourceAssetID           string
	SourceRevisionID        string
	SourceMaterializationID string
	PolicyID                string
	SourceDerivativeID      string
	SourceObjectID          string
	SourceGrantID           string
	ConnectorAccountID      string
	CredentialID            string
}

const catalogVisibilityCredentialKeyID = "catalog-test-key"

func assertCatalogSourceVisibility(t *testing.T, ctx context.Context, browser *BrowserCatalog,
	fixture catalogSourceVisibilityFixture, sourceVisible bool,
) {
	t.Helper()
	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10})
	if err != nil {
		t.Fatalf("Timeline() error = %v", err)
	}
	got := make(map[string]struct{}, len(page.Items))
	for _, item := range page.Items {
		got[item.AssetID] = struct{}{}
	}
	if _, exists := got[fixture.ManagedAssetID]; !exists {
		t.Fatalf("managed-local asset disappeared from timeline: %+v", page.Items)
	}
	_, sourceFound := got[fixture.SourceAssetID]
	if sourceFound != sourceVisible {
		t.Fatalf("source timeline visibility = %t, want %t; items=%+v", sourceFound, sourceVisible, page.Items)
	}
	if sourceVisible {
		return
	}
	if _, err := browser.DownloadOptions(ctx, fixture.UserID, fixture.SourceAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DownloadOptions(source after authority change) error = %v, want ErrNotFound", err)
	}
	if _, err := browser.OpenOriginalRevision(ctx, fixture.UserID, fixture.SourceAssetID,
		fixture.SourceRevisionID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenOriginalRevision(source after authority change) error = %v, want ErrNotFound", err)
	}
	if _, err := browser.OpenOriginal(ctx, fixture.UserID, fixture.SourceAssetID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenOriginal(source after authority change) error = %v, want ErrNotFound", err)
	}
	if authorization, err := browser.AuthorizeDerivative(ctx, fixture.UserID, fixture.SourceDerivativeID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AuthorizeDerivative(source after authority change) error = %v, want ErrNotFound", err)
	} else if _, err := browser.OpenDerivative(ctx, authorization); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenDerivative(source after authority change) error = %v, want ErrNotFound", err)
	}
}

func mustCatalogVisibilityExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	statement string, arguments ...any,
) {
	t.Helper()
	if _, err := pool.Exec(ctx, statement, arguments...); err != nil {
		t.Fatal(err)
	}
}

// mustCatalogVisibilityFixtureExec isolates a visibility-predicate fixture
// from schema45's lifecycle publication guards. The real mutation state
// machine is covered by sourcemutation's PostgreSQL suite; these two catalog
// cases only need to prove that non-active source state is never deliverable.
func mustCatalogVisibilityFixtureExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	statement string, arguments ...any,
) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	if _, err = transaction.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err = transaction.Exec(ctx, statement, arguments...); err != nil {
		t.Fatal(err)
	}
	if err = transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func insertCatalogSourceVisibilityFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	suffix, storeKey string, sourceFilenames ...string,
) catalogSourceVisibilityFixture {
	t.Helper()
	sourceFilename := "source.jpg"
	if len(sourceFilenames) == 1 {
		sourceFilename = sourceFilenames[0]
	} else if len(sourceFilenames) > 1 {
		t.Fatal("catalog source visibility fixture accepts at most one source filename")
	}
	v2PolicyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureCatalogVisibilityCredentialAuthority(t, ctx, transaction)
	fixture := catalogSourceVisibilityFixture{}
	var storeID, libraryID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, $2) RETURNING user_id::text
	`, "catalog.visibility."+suffix, "Catalog visibility "+suffix).Scan(&fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local')
		RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, transaction,
		"catalog.visibility."+suffix, "Catalog visibility "+suffix, storeID, storeID, v2PolicyID); insertErr != nil {
		t.Fatal(insertErr)
	}
	fixture.LibraryID = libraryID
	if _, err := testsupport.ActivateTypedBindingFixtureTx(ctx, transaction, libraryID, v2PolicyID, suffix); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid)`, libraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}

	fixture.ManagedAssetID = insertCatalogVisibilityAsset(t, ctx, transaction, libraryID, storeID,
		"original", "managed-"+suffix, "managed.jpg")
	if err := transaction.QueryRow(ctx, `
		SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id = $1::uuid
	`, fixture.ManagedAssetID).Scan(&fixture.ManagedRevisionID); err != nil {
		t.Fatal(err)
	}
	fixture.SourceAssetID = insertCatalogVisibilityAsset(t, ctx, transaction, libraryID, storeID,
		"cache", "source-"+suffix, sourceFilename)
	if err := transaction.QueryRow(ctx, `
		SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id = $1::uuid
	`, fixture.SourceAssetID).Scan(&fixture.SourceRevisionID); err != nil {
		t.Fatal(err)
	}
	fixture.PolicyID = v2PolicyID
	fixture.SourceDerivativeID = insertCatalogVisibilityDerivative(t, ctx, transaction, libraryID, storeID,
		fixture.SourceAssetID, "source-derivative-"+suffix)

	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, $2) RETURNING user_id::text
	`, "catalog.source-owner."+suffix, "Catalog source owner "+suffix).Scan(&fixture.SourceOwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)`, libraryID, fixture.SourceOwnerID); err != nil {
		t.Fatal(err)
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, "https://cloud.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, origin_revision_id, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.test', $2::uuid, $3, $3)
		RETURNING connector_account_id::text
	`, fixture.SourceOwnerID, originRevisionID, "catalog-"+suffix).Scan(&fixture.ConnectorAccountID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
		RETURNING credential_id::text
	`, fixture.ConnectorAccountID, catalogVisibilityCredentialKeyID).Scan(&fixture.CredentialID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text
	`, fixture.ConnectorAccountID, libraryID).Scan(&fixture.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			pending_paths, started_by, state, completed_at
		) VALUES ($1::uuid, 1, $1::uuid, 1, ARRAY[]::text[], $2::uuid, 'completed', clock_timestamp())
		RETURNING scan_id::text
	`, fixture.SourceGrantID, fixture.UserID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_grant_id, source_binding_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, media_type, etag, content_length, seen_scan_id
		) VALUES (
			$1::uuid, $1::uuid, $2::uuid, $3::uuid, $4, 'fileid', $5, $6,
			false, 'image/jpeg', '"catalog-v1"', 128, $7::uuid
		) RETURNING source_object_id::text
	`, fixture.SourceGrantID, fixture.ConnectorAccountID, libraryID, "catalog-source-"+suffix,
		"/Photos/"+sourceFilename, sourceFilename, scanID).Scan(&fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_grant_id, source_binding_id, connector_account_id, library_id, asset_id
		) VALUES ($1::uuid, $2::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)
	`, fixture.SourceObjectID, fixture.SourceGrantID, fixture.ConnectorAccountID, libraryID, fixture.SourceAssetID); err != nil {
		t.Fatal(err)
	}
	var sourceBlobID, sourceInspectionJobID, sourceMaterializationJobID string
	if err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, inspection_job_id::text
		FROM carlina.asset_revisions
		WHERE revision_id = $1::uuid`, fixture.SourceRevisionID).Scan(&sourceBlobID, &sourceInspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
		VALUES ('source', 'source.materialize', 'succeeded', '{}'::jsonb, clock_timestamp())
		RETURNING job_id::text`).Scan(&sourceMaterializationJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_materializations (
			source_object_id, asset_id, library_id, requested_by, materialization_job_id,
			source_etag, source_byte_length, source_media_type, state, cache_blob_id,
			revision_id, inspection_job_id, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, source_name, source_modified_at,
			completed_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
			'"catalog-v1"', 128, 'image/jpeg', 'cached', $6::uuid,
			$7::uuid, $8::uuid,
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),
			(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),
			(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),
			clock_timestamp()
		) RETURNING materialization_id::text
	`, fixture.SourceObjectID, fixture.SourceAssetID, libraryID, fixture.SourceOwnerID,
		sourceMaterializationJobID, sourceBlobID, fixture.SourceRevisionID, sourceInspectionJobID).Scan(&fixture.SourceMaterializationID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupCatalogVisibilityCredentials(t, pool, fixture.ConnectorAccountID)
	return fixture
}

func ensureCatalogVisibilityCredentialAuthority(t *testing.T, ctx context.Context, transaction pgx.Tx) {
	t.Helper()
	var generation int64
	var activeKeyID *string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&generation, &activeKeyID); err != nil {
		t.Fatal(err)
	}
	switch {
	case generation == 0 && activeKeyID == nil:
		result, err := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton`, catalogVisibilityCredentialKeyID)
		if err != nil {
			t.Fatal(err)
		}
		if result.RowsAffected() != 1 {
			t.Fatalf("initialize catalog test credential authority affected %d rows, want 1", result.RowsAffected())
		}
	case generation == 1 && activeKeyID != nil && *activeKeyID == catalogVisibilityCredentialKeyID:
	default:
		t.Fatalf("unexpected catalog test credential authority state: generation=%d key-present=%t", generation, activeKeyID != nil)
	}
	var initializedGeneration int64
	var initializedKeyID string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton`).Scan(&initializedGeneration, &initializedKeyID); err != nil {
		t.Fatal(err)
	}
	if initializedGeneration != 1 || initializedKeyID != catalogVisibilityCredentialKeyID {
		t.Fatalf("catalog test credential authority was not initialized at generation one with the configured key")
	}
}

func replaceCatalogVisibilityCredential(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	credentialID, connectorAccountID string,
) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureCatalogVisibilityCredentialAuthority(t, ctx, transaction)
	var previousState, previousKeyID string
	var previousEnvelopeVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT state, key_id, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid
		FOR UPDATE`, credentialID).Scan(&previousState, &previousKeyID, &previousEnvelopeVersion); err != nil {
		t.Fatal(err)
	}
	if previousState != "superseded" || previousKeyID != catalogVisibilityCredentialKeyID || previousEnvelopeVersion != 1 {
		t.Fatalf("superseded catalog credential did not retain its original authority envelope")
	}
	var replacementID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
		RETURNING credential_id::text
	`, connectorAccountID, catalogVisibilityCredentialKeyID).Scan(&replacementID); err != nil {
		t.Fatal(err)
	}
	var replacementState, replacementKeyID string
	var replacementEnvelopeVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT state, key_id, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid`, replacementID).Scan(&replacementState, &replacementKeyID, &replacementEnvelopeVersion); err != nil {
		t.Fatal(err)
	}
	if replacementState != "active" || replacementKeyID != catalogVisibilityCredentialKeyID || replacementEnvelopeVersion != 1 {
		t.Fatalf("replacement catalog credential did not begin as an active generation-one envelope")
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return replacementID
}

func cleanupCatalogVisibilityCredentials(t *testing.T, pool *pgxpool.Pool, connectorAccountID string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), sourceVisibilityCleanupTimeout)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			DELETE FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid`, connectorAccountID); err != nil {
			t.Errorf("cleanup catalog source credentials: %v", err)
		}
	})
}

func insertCatalogVisibilityAsset(t *testing.T, ctx context.Context, transaction pgx.Tx,
	libraryID, storeID, purpose, identity, filename string,
) string {
	t.Helper()
	digest := sha256.Sum256([]byte(identity))
	sha := hex.EncodeToString(digest[:])
	var blobID, assetID, inspectionJobID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		) VALUES ($1::uuid, $2::uuid, $3, $4, $5, 128, 'image/jpeg')
		RETURNING blob_id::text
	`, libraryID, storeID, purpose, "catalog/"+purpose+"/"+sha, sha).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text
	`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
		VALUES ('media', 'media.inspect', 'succeeded', '{}'::jsonb, clock_timestamp())
		RETURNING job_id::text
	`).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	var revisionID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename,
			media_type, byte_length, sha256, state, width, height, source_width,
			source_height, orientation, inspection_version, inspected_at, inspection_job_id
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 1, $4, 'image/jpeg', 128, $5, 'ready',
			32, 24, 32, 24, 1, 'test-v1', clock_timestamp(), $6::uuid
		) RETURNING revision_id::text
	`, assetID, libraryID, blobID, filename, sha, inspectionJobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid
	`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	return assetID
}

func insertCatalogVisibilityDerivative(t *testing.T, ctx context.Context, transaction pgx.Tx,
	libraryID, storeID, assetID, identity string,
) string {
	t.Helper()
	var revisionID, variantID, jobID, blobID, derivativeID, bindingID string
	var bindingGeneration int64
	if err := transaction.QueryRow(ctx, `
		SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id = $1::uuid
	`, assetID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT binding_id::text, generation
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid`, libraryID).Scan(&bindingID, &bindingGeneration); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT variant.variant_id::text
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id = variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id = variant.format_id
		JOIN carlina.libraries AS library ON library.library_id = $1::uuid
		WHERE variant.policy_id = library.derivative_policy_id
		  AND recipe.recipe_key = 'catalogue' AND format.format_key = 'jpeg'
	`, libraryID).Scan(&variantID); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(identity))
	sha := hex.EncodeToString(digest[:])
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		) VALUES ($1::uuid, $2::uuid, 'derivative', $3, $4, 64, 'image/jpeg')
		RETURNING blob_id::text
	`, libraryID, storeID, "catalog/derivative/"+sha, sha).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
		VALUES ('media', 'media.derivative', 'succeeded', '{}'::jsonb, clock_timestamp())
		RETURNING job_id::text
	`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.derivatives (
			revision_id, asset_id, library_id, variant_id, source_focal_revision, job_id, blob_id,
			output_width, output_height, encoder, encoder_version, color_profile_sha256, completed_at,
			derivative_policy_binding_id, derivative_policy_binding_generation
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, $5::uuid, $6::uuid,
			32, 24, 'test', '1', $7, clock_timestamp(), $8::uuid, $9
		) RETURNING derivative_id::text
	`, revisionID, assetID, libraryID, variantID, jobID, blobID, fmt.Sprintf("%064x", 1), bindingID, bindingGeneration).Scan(&derivativeID); err != nil {
		t.Fatal(err)
	}
	return derivativeID
}

func inspectionTargetFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) InspectionTarget {
	t.Helper()
	var target InspectionTarget
	if err := pool.QueryRow(ctx, `SELECT revision_id::text,asset_id::text,library_id::text,blob_id::text,sha256,byte_length,source_width,source_height,width,height,orientation FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, revisionID).Scan(&target.RevisionID, &target.AssetID, &target.LibraryID, &target.BlobID, &target.SHA256, &target.Bytes, &target.SourceWidth, &target.SourceHeight, &target.Width, &target.Height, &target.Orientation); err != nil {
		t.Fatal(err)
	}
	target.SourceFormat = imageformat.FormatJPEG
	return target
}
