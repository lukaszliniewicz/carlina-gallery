//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestAttachSourceCacheSharesReadOnlyAuthorityWitnesses(t *testing.T) {
	ctx, pool := openCatalogDatabase(t)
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
		JOIN carlina.stores AS d ON d.store_id = l.preview_store_id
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

func TestInspectionPublicationLocksLibraryBeforeVisibilityEpoch(t *testing.T) {
	ctx, pool := openCatalogDatabase(t)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, "inspection-library-lock")
	if err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	pending := insertPendingPhoto(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID)

	inspectionJob, err := claimCatalogJobByID(ctx, pool, repository.jobs, pending.InspectionJobID,
		"media", "media.inspect", "inspection-library-lock-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repository.LoadInspectionTarget(ctx, inspectionJob.CurrentLease(), pending.RevisionID)
	if err != nil {
		t.Fatal(err)
	}

	libraryTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = libraryTx.Rollback(ctx) }()
	if _, err = libraryTx.Exec(ctx, `SELECT 1 FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	completion := make(chan error, 1)
	go func() {
		_, completeErr := repository.CompleteInspection(ctx, inspectionJob.CurrentLease(), target, media.Inspection{
			Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24,
			Width: 32, Height: 24, Orientation: 1,
		}, previews.Finished{})
		completion <- completeErr
	}()

	blocked := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err = pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE pid<>pg_backend_pid() AND wait_event_type='Lock'
			  AND query LIKE '%inspection_publication_library_lock%'
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			blocked = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("inspection completion did not reach the held library lock")
	}

	// This exact update follows the source-materialization order observed in
	// the live deadlock: library first, then the asset.
	if _, err = libraryTx.Exec(ctx, `
		UPDATE carlina.assets
		SET updated_at=clock_timestamp()
		WHERE asset_id=$1::uuid AND library_id=$2::uuid
	`, pending.AssetID, fixture.LibraryID); err != nil {
		t.Fatalf("library-first visibility publication deadlocked: %v", err)
	}
	if err = libraryTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-completion:
		if err != nil {
			t.Fatalf("inspection completion after library release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("inspection completion remained blocked after library release")
	}
}

func TestAttachSourceCacheWaitsForLibraryBeforeMembershipGraph(t *testing.T) {
	ctx, pool := openCatalogDatabase(t)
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
			selection_generation, selection_digest, source_version
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '"catalog-share-v2"', 128, 'image/jpeg',
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid))),
			(SELECT version FROM carlina.source_objects WHERE source_object_id=$2::uuid)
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
				BackendKey: store.BackendKey(), Version: sourceVersionOf(t, ctx, pool, fixture.SourceObjectID), Bytes: 128,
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

func openCatalogDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{
		MaxConnections: 8, MinConnections: 2, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

type pendingPhoto struct {
	AssetID, RevisionID, InspectionJobID, SHA256 string
}

// insertPendingPhoto adds a photo that has not been read yet.
func insertPendingPhoto(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, storeID string) pendingPhoto {
	t.Helper()
	photo := pendingPhoto{SHA256: strings.Repeat("a", 64)}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var blobID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
			VALUES ($1::uuid, $2::uuid, 'original', 'pending/photo', $3, 128, 'image/jpeg')
			RETURNING blob_id::text`, libraryID, storeID, photo.SHA256).Scan(&blobID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text`,
			libraryID).Scan(&photo.AssetID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind, priority) VALUES ('media', 'media.inspect', 1000)
			RETURNING job_id::text`).Scan(&photo.InspectionJobID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.asset_revisions (
				asset_id, library_id, blob_id, revision_number, source_filename, media_type, byte_length, sha256, state, inspection_job_id
			) VALUES ($1::uuid, $2::uuid, $3::uuid, 1, 'pending.jpg', 'image/jpeg', 128, $4, 'pending_metadata', $5::uuid)
			RETURNING revision_id::text`,
			photo.AssetID, libraryID, blobID, photo.SHA256, photo.InspectionJobID).Scan(&photo.RevisionID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid`,
			photo.AssetID, photo.RevisionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return photo
}
