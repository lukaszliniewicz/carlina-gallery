//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestAttachSourceCacheSharesReadOnlyAuthorityWitnesses(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	lockFixture := newCatalogSourceCacheLockFixture(t, ctx, pool, suffix, "catalog.cache-share-lock.")
	fixture := lockFixture.catalog

	// Hold only the read-only authority/store witnesses. Writers that change
	// these rows retain their library-before-membership order.
	shareTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shareTx.Rollback(context.Background()) }()
	var locked bool
	if err := shareTx.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.libraries AS l
		JOIN carlina.stores AS d ON d.store_id = l.derivative_store_id
		JOIN carlina.source_bindings AS binding ON binding.library_id = l.library_id
		JOIN carlina.users AS u ON u.user_id = binding.created_by
		JOIN carlina.library_memberships AS m
		  ON m.library_id = binding.library_id AND m.user_id = binding.created_by
		WHERE l.library_id = $1::uuid
		FOR SHARE OF l, d, u, m
	`, fixture.LibraryID).Scan(&locked); err != nil || !locked {
		t.Fatalf("hold shared authority/store witnesses: locked=%t error=%v", locked, err)
	}

	type attachOutcome struct {
		result SourceCacheResult
		err    error
	}
	attachCtx, cancelAttach := context.WithTimeout(ctx, 4*time.Second)
	defer cancelAttach()
	done := make(chan attachOutcome, 1)
	started := time.Now()
	go func() {
		result, attachErr := lockFixture.repository.AttachSourceCache(attachCtx, lockFixture.lease, lockFixture.cached)
		done <- attachOutcome{result: result, err: attachErr}
	}()
	var outcome attachOutcome
	select {
	case outcome = <-done:
		cancelAttach()
	case <-time.After(5 * time.Second):
		cancelAttach()
		select {
		case outcome = <-done:
			t.Fatalf("AttachSourceCache did not finish with SHARE locks held; cancellation returned %v", outcome.err)
		case <-time.After(2 * time.Second):
			t.Fatal("AttachSourceCache did not stop after timeout cancellation")
		}
	}
	if outcome.err != nil || outcome.result.MaterializationID != lockFixture.materializationID || time.Since(started) > 5*time.Second {
		t.Fatalf("AttachSourceCache with read-only SHARE locks = %+v, %v", outcome.result, outcome.err)
	}
	cleanupSourceVisibilityJob(t, lockFixture.repository.jobs, outcome.result.InspectionJobID)
	if lockFixture.publication.Calls() != 1 {
		t.Fatalf("remote opaque publication calls = %d, want 1", lockFixture.publication.Calls())
	}
	if err := shareTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	effects := sourceCachePublicationEffects(t, ctx, pool, fixture, lockFixture.materializationID)
	if effects.MaterializationState != "cached" || effects.CacheBlobNull || effects.RevisionNull ||
		effects.InspectionJobNull || effects.SourceJobState != string(jobs.StateSucceeded) {
		t.Fatalf("source cache effects after compatible SHARE locks = %+v", effects)
	}
}

func TestRequestDerivativesLocksSourceBindingBeforeAsset(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.derivative-binding-lock." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	cleanupQueuedSourceVisibilityDerivativeJobs(t, pool, fixture.SourceRevisionID)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var bindingID string
	if err := pool.QueryRow(ctx, `
		SELECT source_binding_id::text FROM carlina.source_assets
		WHERE asset_id = $1::uuid AND library_id = $2::uuid
	`, fixture.SourceAssetID, fixture.LibraryID).Scan(&bindingID); err != nil {
		t.Fatal(err)
	}
	bindingTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bindingTx.Rollback(context.Background()) }()
	if err := bindingTx.QueryRow(ctx, `
		SELECT source_binding_id::text FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid FOR UPDATE
	`, bindingID).Scan(&bindingID); err != nil {
		t.Fatal(err)
	}
	var blockerPID int
	if err := bindingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}

	before := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID)
	type requestOutcome struct {
		result DerivativeRequestResult
		err    error
	}
	requestCtx, cancelRequest := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRequest()
	done := make(chan requestOutcome, 1)
	go func() {
		result, requestErr := browser.RequestDerivatives(requestCtx, fixture.UserID, fixture.SourceAssetID, DerivativeRequest{
			Recipe: "screen", Formats: []string{"jpeg"}, ClientNegotiationVersion: derivativepolicy.Version,
		})
		done <- requestOutcome{result: result, err: requestErr}
	}()
	waitForDerivativeSourceBindingWait(t, ctx, pool, blockerPID)

	probe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var probedAssetID string
	err = probe.QueryRow(ctx, `
		SELECT asset_id::text FROM carlina.assets
		WHERE asset_id = $1::uuid FOR UPDATE NOWAIT
	`, fixture.SourceAssetID).Scan(&probedAssetID)
	if rollbackErr := probe.Rollback(ctx); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil || probedAssetID != fixture.SourceAssetID {
		t.Fatalf("derivative request locked asset before source binding: asset=%q error=%v", probedAssetID, err)
	}
	if err := bindingTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-done:
		if outcome.err != nil || !outcome.result.Created || outcome.result.RevisionID != fixture.SourceRevisionID ||
			outcome.result.Recipe != "screen" || len(outcome.result.Items) != 1 ||
			outcome.result.Items[0].Format != "jpeg" || outcome.result.Items[0].State != "queued" {
			t.Fatalf("RequestDerivatives after source binding release = %+v, %v", outcome.result, outcome.err)
		}
	case <-time.After(5 * time.Second):
		cancelRequest()
		t.Fatal("RequestDerivatives did not finish after source binding release")
	}
	if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != before+1 {
		t.Fatalf("RequestDerivatives attempts = %d after %d, want exactly one valid screen preview", got, before)
	}
	var queue, kind, state, recipe, format string
	if err := pool.QueryRow(ctx, `
		SELECT job.queue, job.kind, job.state, recipe.recipe_key, format.format_key
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id = variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id = variant.format_id
		WHERE derivative.revision_id = $1::uuid
		  AND recipe.recipe_key = 'screen' AND format.format_key = 'jpeg'
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID).Scan(&queue, &kind, &state, &recipe, &format); err != nil {
		t.Fatal(err)
	}
	if queue != "media" || kind != "media.derivative" || state != "queued" || recipe != "screen" || format != "jpeg" {
		t.Fatalf("queued derivative = queue=%q kind=%q state=%q recipe=%q format=%q", queue, kind, state, recipe, format)
	}
}

func TestAttachSourceCacheWaitsForLibraryBeforeMembershipGraph(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	lockFixture := newCatalogSourceCacheLockFixture(t, ctx, pool, suffix, "catalog.cache-library-lock.")
	fixture := lockFixture.catalog
	libraryTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var lockedLibraryID string
	if err := libraryTx.QueryRow(ctx, `
		SELECT library_id::text FROM carlina.libraries
		WHERE library_id = $1::uuid FOR UPDATE
	`, fixture.LibraryID).Scan(&lockedLibraryID); err != nil {
		_ = libraryTx.Rollback(context.Background())
		t.Fatal(err)
	}
	if lockedLibraryID != fixture.LibraryID {
		_ = libraryTx.Rollback(context.Background())
		t.Fatalf("library lock identity = %q, want %q", lockedLibraryID, fixture.LibraryID)
	}
	var blockerPID int
	if err := libraryTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		_ = libraryTx.Rollback(context.Background())
		t.Fatal(err)
	}
	type attachOutcome struct {
		result SourceCacheResult
		err    error
	}
	attachCtx, cancelAttach := context.WithTimeout(ctx, 15*time.Second)
	done := make(chan attachOutcome, 1)
	go func() {
		result, attachErr := lockFixture.repository.AttachSourceCache(attachCtx, lockFixture.lease, lockFixture.cached)
		done <- attachOutcome{result: result, err: attachErr}
	}()
	completed := false
	defer func() {
		cancelAttach()
		_ = libraryTx.Rollback(context.Background())
		if !completed {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Errorf("AttachSourceCache did not stop during test cleanup")
			}
		}
	}()
	waitForSourceCacheLibraryWait(t, ctx, pool, blockerPID)

	// The attachment must be waiting at the library barrier before it reaches
	// membership. Probe the competing membership writer's row lock with NOWAIT.
	probe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var membershipRevision int64
	err = probe.QueryRow(ctx, `
		SELECT membership_revision
		FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid
		FOR UPDATE NOWAIT
	`, fixture.LibraryID, fixture.SourceOwnerID).Scan(&membershipRevision)
	if rollbackErr := probe.Rollback(ctx); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil || membershipRevision <= 0 {
		t.Fatalf("membership FOR UPDATE NOWAIT while attachment waits for library: revision=%d error=%v", membershipRevision, err)
	}
	if err := libraryTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case outcome := <-done:
		completed = true
		if outcome.err != nil || outcome.result.MaterializationID != lockFixture.materializationID {
			t.Fatalf("AttachSourceCache after library release = %+v, %v", outcome.result, outcome.err)
		}
		cleanupSourceVisibilityJob(t, lockFixture.repository.jobs, outcome.result.InspectionJobID)
	case <-time.After(5 * time.Second):
		t.Fatal("AttachSourceCache did not finish after library barrier release")
	}
}

type catalogSourceCacheLockFixture struct {
	catalog           catalogSourceVisibilityFixture
	repository        *Repository
	lease             jobs.Lease
	cached            CachedSource
	materializationID string
	publication       *sourceCachePublicationTestDouble
}

func newCatalogSourceCacheLockFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	suffix, storePrefix string,
) catalogSourceCacheLockFixture {
	t.Helper()
	storeKey := storePrefix + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"catalog-share-v2"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var materializationID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: "catalog-cache-share-lock:" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_binding_id, selection_policy_id,
			selection_generation, selection_digest
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '"catalog-share-v2"', 128, 'image/jpeg',
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)))
		)
	`, materializationID, fixture.SourceObjectID, fixture.SourceAssetID, fixture.LibraryID,
		fixture.SourceOwnerID, queued.Job.ID); err != nil {
		t.Fatal(err)
	}
	cleanupSourceVisibilityJob(t, jobRepository, queued.Job.ID)
	claimed, found, err := jobRepository.Claim(ctx, "source", "catalog-cache-share-lock")
	if err != nil || !found || claimed.ID != queued.Job.ID {
		t.Fatalf("Claim(source materialization) = %+v, found=%t, error=%v", claimed, found, err)
	}
	digest := sha256.Sum256([]byte("catalog-cache-share-lock-" + suffix))
	cacheDigest := hex.EncodeToString(digest[:])
	objectKey, err := storage.CacheObjectKey(fixture.LibraryID, cacheDigest)
	if err != nil {
		t.Fatal(err)
	}
	publication := &sourceCachePublicationTestDouble{}
	return catalogSourceCacheLockFixture{
		catalog: fixture, repository: repository, lease: claimed.CurrentLease(),
		materializationID: materializationID, publication: publication,
		cached: CachedSource{
			SourceCacheRequest: SourceCacheRequest{
				MaterializationID: materializationID, SourceObjectID: fixture.SourceObjectID,
				AssetID: fixture.SourceAssetID, LibraryID: fixture.LibraryID,
				BackendKey: store.BackendKey(), ETag: `"catalog-share-v2"`, Bytes: 128,
				MediaType: "image/jpeg", Filename: "source.jpg", Publication: publication,
			},
			ObjectKey: objectKey, SHA256: cacheDigest,
		},
	}
}

func waitForSourceCacheLibraryWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blockerPID int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity AS activity
				WHERE activity.datname = current_database() AND activity.wait_event_type = 'Lock'
				  AND activity.query LIKE '%FROM carlina.libraries%'
				  AND activity.query LIKE '%FOR SHARE%'
				  AND $1::integer = ANY(pg_blocking_pids(activity.pid))
			)
		`, blockerPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("source cache attachment did not wait on the explicit library lock")
}

func waitForDerivativeSourceBindingWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blockerPID int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity AS activity
				WHERE activity.datname = current_database() AND activity.wait_event_type = 'Lock'
				  AND activity.query LIKE '%FROM carlina.source_assets AS source_asset%'
				  AND activity.query LIKE '%FOR UPDATE OF binding%'
				  AND $1::integer = ANY(pg_blocking_pids(activity.pid))
			)
		`, blockerPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("RequestDerivatives did not wait on the held source-binding lock")
}
