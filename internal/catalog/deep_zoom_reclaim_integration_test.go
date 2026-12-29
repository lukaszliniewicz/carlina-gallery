//go:build integration

package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestDeepZoomReclaimFencesDeliveryUsesRetainedKeysAndRegenerates(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "deep.zoom.reclaim." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "deep.zoom.reclaim."+suffix, storeKey)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.asset_revisions SET width = 1025, height = 513
		WHERE revision_id = $1::uuid
	`, fixture.SourceRevisionID)
	prepared, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || !prepared.Created || prepared.State != "queued" {
		t.Fatalf("PrepareDeepZoom() = %+v, %v", prepared, err)
	}
	if _, err := browser.ReclaimDeepZoomCache(ctx, fixture.UserID, fixture.SourceAssetID); !errors.Is(err, ErrDeepZoomReclaimBusy) {
		t.Fatalf("ReclaimDeepZoomCache(queued pyramid) error = %v, want ErrDeepZoomReclaimBusy", err)
	}

	var pyramidID, pyramidJobID string
	if err := pool.QueryRow(ctx, `
		SELECT pyramid_id::text, job_id::text FROM carlina.deep_zoom_pyramids
		WHERE revision_id = $1::uuid ORDER BY generation DESC LIMIT 1
	`, fixture.SourceRevisionID).Scan(&pyramidID, &pyramidJobID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobRepository.ClaimKind(ctx, "media", deepZoomJobKind, "reclaim-pyramid")
	if err != nil || !found || claimed.ID != pyramidJobID {
		t.Fatalf("ClaimKind(pyramid) = %+v, %t, %v", claimed, found, err)
	}
	target, err := repository.LoadDeepZoomPyramidTarget(ctx, claimed.CurrentLease(), pyramidID)
	if err != nil || len(target.Tiles) == 0 {
		t.Fatalf("LoadDeepZoomPyramidTarget() = %+v, %v", target, err)
	}
	firstSharedTile, secondSharedTile := deepZoomTilesWithMatchingOutput(t, target)
	sharedBytes := []byte("deep zoom reclaim shared cache artifact")
	sharedTileIDs := map[string]struct{}{
		firstSharedTile.TileID:  {},
		secondSharedTile.TileID: {},
	}
	var retainedSharedKey string
	for index, tile := range target.Tiles {
		var artifact DeepZoomTileArtifact
		if _, shared := sharedTileIDs[tile.TileID]; shared {
			artifact = deepZoomFixtureArtifactBytes(t, ctx, store, target, tile, sharedBytes)
			if retainedSharedKey == "" {
				retainedSharedKey = artifact.ObjectKey
			}
		} else {
			artifact = deepZoomFixtureArtifact(t, ctx, store, target, tile, index+1)
		}
		if _, err := repository.PublishDeepZoomTile(ctx, claimed.CurrentLease(), target, tile, artifact); err != nil {
			t.Fatal(err)
		}
	}
	var sharedBlobID string
	if err := pool.QueryRow(ctx, `
		SELECT blob_id::text
		FROM carlina.deep_zoom_tiles
		WHERE pyramid_id = $1::uuid AND object_key = $2
		LIMIT 1
	`, pyramidID, retainedSharedKey).Scan(&sharedBlobID); err != nil {
		t.Fatal(err)
	}
	// This is deliberately not a tile reference: reclamation must retain a
	// cache blob when any of the other catalog reference classes still owns it.
	result, err := pool.Exec(ctx, `
		UPDATE carlina.source_materializations
		SET cache_blob_id = $1::uuid, updated_at = clock_timestamp()
		WHERE materialization_id = $2::uuid
	`, sharedBlobID, fixture.SourceMaterializationID)
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("share cache blob with source materialization affected %d, %v", result.RowsAffected(), err)
	}
	if completed, err := repository.CompleteDeepZoomPyramid(ctx, claimed.CurrentLease(), target); err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("CompleteDeepZoomPyramid() = %+v, %v", completed, err)
	}

	if _, err := browser.ReclaimDeepZoomCache(ctx, "00000000-0000-4000-8000-000000000099", fixture.SourceAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReclaimDeepZoomCache(inaccessible) error = %v, want ErrNotFound", err)
	}
	reclaim, err := browser.ReclaimDeepZoomCache(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || reclaim.State != "queued" {
		t.Fatalf("ReclaimDeepZoomCache() = %+v, %v", reclaim, err)
	}
	if _, err := browser.DeepZoomInfo(ctx, fixture.UserID, fixture.SourceAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeepZoomInfo(active eviction) error = %v, want ErrNotFound", err)
	}

	var evictionID, reclaimJobID string
	if err := pool.QueryRow(ctx, `
		SELECT eviction_id::text, job_id::text FROM carlina.deep_zoom_evictions WHERE pyramid_id = $1::uuid
	`, pyramidID).Scan(&evictionID, &reclaimJobID); err != nil {
		t.Fatal(err)
	}
	// A queued cancellation has no worker lease to acknowledge. The authorized
	// endpoint must resume the exact durable ledger/job rather than create a
	// replacement eviction or leave the cache permanently fenced.
	queuedCancellation, err := jobRepository.RequestCancellation(ctx, reclaimJobID)
	if err != nil || queuedCancellation.State != jobs.StateCancelled {
		t.Fatalf("RequestCancellation(queued reclaim) = %+v, %v", queuedCancellation, err)
	}
	queuedResume, err := browser.ReclaimDeepZoomCache(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || queuedResume.State != "queued" {
		t.Fatalf("ReclaimDeepZoomCache(resume queued cancellation) = %+v, %v", queuedResume, err)
	}
	var queuedResumeEvictionID, queuedResumeJobID, queuedResumeEvictionState, queuedResumeJobState string
	if err := pool.QueryRow(ctx, `
		SELECT eviction.eviction_id::text, eviction.job_id::text, eviction.state, job.state
		FROM carlina.deep_zoom_evictions AS eviction
		JOIN carlina.jobs AS job ON job.job_id = eviction.job_id
		WHERE eviction.eviction_id = $1::uuid
	`, evictionID).Scan(&queuedResumeEvictionID, &queuedResumeJobID, &queuedResumeEvictionState, &queuedResumeJobState); err != nil {
		t.Fatal(err)
	}
	if queuedResumeEvictionID != evictionID || queuedResumeJobID != reclaimJobID ||
		queuedResumeEvictionState != "deleting" || queuedResumeJobState != string(jobs.StateQueued) {
		t.Fatalf("queued cancellation resume = eviction=%q job=%q eviction_state=%q job_state=%q",
			queuedResumeEvictionID, queuedResumeJobID, queuedResumeEvictionState, queuedResumeJobState)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority = 32767 WHERE job_id = $1::uuid`, reclaimJobID); err != nil {
		t.Fatal(err)
	}
	reclaimJob, found, err := jobRepository.ClaimKind(ctx, "media", deepZoomReclaimJobKind, "reclaim-worker")
	if err != nil || !found || reclaimJob.ID != reclaimJobID {
		t.Fatalf("ClaimKind(reclaim) = %+v, %t, %v", reclaimJob, found, err)
	}
	var payload deepZoomReclaimPayload
	if err := json.Unmarshal(reclaimJob.Payload, &payload); err != nil || payload.EvictionID != evictionID {
		t.Fatalf("reclaim payload = %s, %v", reclaimJob.Payload, err)
	}
	deleted := 0
	crashAfterExternalDelete := false
	var crashObjectKey string
	cancelledAfterExternalDelete := false
	var cancelledObjectKey string
	for step := 0; step < 256; step++ {
		action, err := repository.NextDeepZoomReclaimAction(ctx, reclaimJob.CurrentLease(), evictionID)
		if err != nil {
			t.Fatalf("NextDeepZoomReclaimAction(%d) error = %v", step, err)
		}
		if action.Delete {
			if !crashAfterExternalDelete {
				if _, err := store.Stat(ctx, action.ObjectKey); err != nil {
					t.Fatalf("reclaim object key was not retained from blob row: %q: %v", action.ObjectKey, err)
				}
				if err := store.Delete(ctx, action.ObjectKey); err != nil {
					t.Fatal(err)
				}
				deleted++
				// Model a crash between the successful external delete and the
				// second transaction, then exhaust the worker's retry budget. An
				// authorized browser resume must reuse this same eviction/job/ledger
				// and treat ErrObjectNotFound as completed external work.
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.jobs
					SET failure_count = max_attempts - 1
					WHERE job_id = $1::uuid
				`, reclaimJob.ID)
				failed, err := repository.FailDeepZoomReclaim(ctx, reclaimJob.CurrentLease(), evictionID, jobs.Failure{
					Code: "media.cache_delete", Message: "simulated private store interruption", Retryable: true,
				})
				if err != nil || failed.State != jobs.StateDead {
					t.Fatalf("FailDeepZoomReclaim() = %+v, %v", failed, err)
				}
				var beforeEvictionID, beforeJobID, beforeChildState, beforeBackendKey, beforeObjectKey string
				var beforeExternalDeletedAt *time.Time
				if err := pool.QueryRow(ctx, `
					SELECT eviction.eviction_id::text, eviction.job_id::text, child.state, child.backend_key,
						child.object_key, child.external_deleted_at
					FROM carlina.deep_zoom_evictions AS eviction
					JOIN carlina.deep_zoom_eviction_blobs AS child ON child.eviction_id = eviction.eviction_id
					WHERE eviction.eviction_id = $1::uuid AND child.state = 'deleting'
				`, evictionID).Scan(&beforeEvictionID, &beforeJobID, &beforeChildState, &beforeBackendKey, &beforeObjectKey, &beforeExternalDeletedAt); err != nil {
					t.Fatal(err)
				}
				if beforeEvictionID != evictionID || beforeJobID != reclaimJobID || beforeChildState != "deleting" ||
					beforeObjectKey != action.ObjectKey || beforeExternalDeletedAt != nil {
					t.Fatalf("terminal reclaim checkpoint = eviction=%q job=%q child=%q backend=%q key=%q external=%v",
						beforeEvictionID, beforeJobID, beforeChildState, beforeBackendKey, beforeObjectKey, beforeExternalDeletedAt)
				}
				resumed, err := browser.ReclaimDeepZoomCache(ctx, fixture.UserID, fixture.SourceAssetID)
				if err != nil || resumed.State != "queued" {
					t.Fatalf("ReclaimDeepZoomCache(resume) = %+v, %v", resumed, err)
				}
				var resumedEvictionID, resumedJobID, resumedEvictionState, resumedJobState, resumedChildState, resumedBackendKey, resumedObjectKey string
				var resumedFailureCount int
				var resumedExternalDeletedAt *time.Time
				if err := pool.QueryRow(ctx, `
					SELECT eviction.eviction_id::text, eviction.job_id::text, eviction.state, job.state,
						job.failure_count, child.state, child.backend_key, child.object_key, child.external_deleted_at
					FROM carlina.deep_zoom_evictions AS eviction
					JOIN carlina.jobs AS job ON job.job_id = eviction.job_id
					JOIN carlina.deep_zoom_eviction_blobs AS child ON child.eviction_id = eviction.eviction_id
					WHERE eviction.eviction_id = $1::uuid AND child.state = 'deleting'
				`, evictionID).Scan(
					&resumedEvictionID, &resumedJobID, &resumedEvictionState, &resumedJobState,
					&resumedFailureCount, &resumedChildState, &resumedBackendKey, &resumedObjectKey, &resumedExternalDeletedAt,
				); err != nil {
					t.Fatal(err)
				}
				if resumedEvictionID != beforeEvictionID || resumedJobID != beforeJobID || resumedEvictionState != "deleting" ||
					resumedJobState != string(jobs.StateQueued) || resumedFailureCount != 0 || resumedChildState != beforeChildState ||
					resumedBackendKey != beforeBackendKey || resumedObjectKey != beforeObjectKey || resumedExternalDeletedAt != nil {
					t.Fatalf("resumed reclaim checkpoint = eviction=%q job=%q eviction_state=%q job_state=%q failures=%d child=%q backend=%q key=%q external=%v",
						resumedEvictionID, resumedJobID, resumedEvictionState, resumedJobState, resumedFailureCount,
						resumedChildState, resumedBackendKey, resumedObjectKey, resumedExternalDeletedAt)
				}
				reclaimJob, found, err = jobRepository.ClaimKind(ctx, "media", deepZoomReclaimJobKind, "reclaim-worker-resume")
				if err != nil || !found || reclaimJob.ID != reclaimJobID {
					t.Fatalf("ClaimKind(reclaim resume) = %+v, %t, %v", reclaimJob, found, err)
				}
				crashObjectKey = beforeObjectKey
				crashAfterExternalDelete = true
				continue
			}
			if !cancelledAfterExternalDelete && action.ObjectKey != crashObjectKey {
				if err := store.Delete(ctx, action.ObjectKey); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
					t.Fatal(err)
				}
				cancellation, err := jobRepository.RequestCancellation(ctx, reclaimJobID)
				if err != nil || cancellation.State != jobs.StateRunning || cancellation.CancelRequestedAt == nil {
					t.Fatalf("RequestCancellation(running reclaim) = %+v, %v", cancellation, err)
				}
				if err := repository.MarkDeepZoomReclaimObjectDeleted(ctx, reclaimJob.CurrentLease(), evictionID); !errors.Is(err, jobs.ErrCancellationRequested) {
					t.Fatalf("MarkDeepZoomReclaimObjectDeleted(cancellation) error = %v, want ErrCancellationRequested", err)
				}
				if err := repository.AcknowledgeDeepZoomReclaimCancellation(ctx, reclaimJob.CurrentLease(), evictionID); err != nil {
					t.Fatal(err)
				}
				var cancelledEvictionID, cancelledJobID, cancelledEvictionState, cancelledJobState, cancelledChildState, cancelledChildKey string
				var cancelledExternalDeletedAt *time.Time
				if err := pool.QueryRow(ctx, `
					SELECT eviction.eviction_id::text, eviction.job_id::text, eviction.state, job.state,
						child.state, child.object_key, child.external_deleted_at
					FROM carlina.deep_zoom_evictions AS eviction
					JOIN carlina.jobs AS job ON job.job_id = eviction.job_id
					JOIN carlina.deep_zoom_eviction_blobs AS child ON child.eviction_id = eviction.eviction_id
					WHERE eviction.eviction_id = $1::uuid AND child.blob_id = eviction.active_blob_id
				`, evictionID).Scan(
					&cancelledEvictionID, &cancelledJobID, &cancelledEvictionState, &cancelledJobState,
					&cancelledChildState, &cancelledChildKey, &cancelledExternalDeletedAt,
				); err != nil {
					t.Fatal(err)
				}
				if cancelledEvictionID != evictionID || cancelledJobID != reclaimJobID || cancelledEvictionState != "failed" ||
					cancelledJobState != string(jobs.StateCancelled) || cancelledChildState != "deleting" ||
					cancelledChildKey != action.ObjectKey || cancelledExternalDeletedAt != nil {
					t.Fatalf("running cancellation checkpoint = eviction=%q job=%q eviction_state=%q job_state=%q child=%q key=%q external=%v",
						cancelledEvictionID, cancelledJobID, cancelledEvictionState, cancelledJobState,
						cancelledChildState, cancelledChildKey, cancelledExternalDeletedAt)
				}
				resumed, err := browser.ReclaimDeepZoomCache(ctx, fixture.UserID, fixture.SourceAssetID)
				if err != nil || resumed.State != "queued" {
					t.Fatalf("ReclaimDeepZoomCache(resume running cancellation) = %+v, %v", resumed, err)
				}
				if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority = 32767 WHERE job_id = $1::uuid`, reclaimJobID); err != nil {
					t.Fatal(err)
				}
				reclaimJob, found, err = jobRepository.ClaimKind(ctx, "media", deepZoomReclaimJobKind, "reclaim-worker-cancellation-resume")
				if err != nil || !found || reclaimJob.ID != reclaimJobID {
					t.Fatalf("ClaimKind(reclaim cancellation resume) = %+v, %t, %v", reclaimJob, found, err)
				}
				cancelledObjectKey = action.ObjectKey
				cancelledAfterExternalDelete = true
				continue
			}
			if action.ObjectKey == crashObjectKey || action.ObjectKey == cancelledObjectKey {
				if _, err := store.Stat(ctx, action.ObjectKey); !errors.Is(err, storage.ErrObjectNotFound) {
					t.Fatalf("resumed deletion key %q stat error = %v, want ErrObjectNotFound", action.ObjectKey, err)
				}
			}
			if err := store.Delete(ctx, action.ObjectKey); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
				t.Fatal(err)
			}
			if err := repository.MarkDeepZoomReclaimObjectDeleted(ctx, reclaimJob.CurrentLease(), evictionID); err != nil {
				t.Fatal(err)
			}
		}
		if action.Completed {
			break
		}
		if step == 255 {
			t.Fatal("deep zoom reclamation did not complete within its bounded test budget")
		}
	}
	if deleted == 0 {
		t.Fatal("deep zoom reclamation did not delete any retained cache blob")
	}
	if !cancelledAfterExternalDelete {
		t.Fatal("deep zoom reclamation did not exercise cancellation after an external delete")
	}
	var tiles, cacheBlobs int
	var evictionState, reclaimState, lastErrorCode string
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles WHERE pyramid_id = $1::uuid),
			(SELECT COUNT(*) FROM carlina.blobs WHERE library_id = $2::uuid AND purpose = 'cache'),
			(SELECT state FROM carlina.deep_zoom_evictions WHERE eviction_id = $3::uuid),
			(SELECT state FROM carlina.jobs WHERE job_id = $4::uuid),
			(SELECT COALESCE(last_error_code, '') FROM carlina.deep_zoom_evictions WHERE eviction_id = $3::uuid)
	`, pyramidID, fixture.LibraryID, evictionID, reclaimJobID).Scan(&tiles, &cacheBlobs, &evictionState, &reclaimState, &lastErrorCode); err != nil {
		t.Fatal(err)
	}
	if tiles != 0 || cacheBlobs != 2 || evictionState != "completed" || reclaimState != string(jobs.StateSucceeded) || lastErrorCode != "media.cache_delete" {
		t.Fatalf("reclaim rows tiles=%d cache_blobs=%d eviction=%q job=%q error=%q", tiles, cacheBlobs, evictionState, reclaimState, lastErrorCode)
	}
	if _, err := store.Stat(ctx, retainedSharedKey); err != nil {
		t.Fatalf("shared cache blob %q was deleted: %v", retainedSharedKey, err)
	}
	if _, err := browser.DeepZoomInfo(ctx, fixture.UserID, fixture.SourceAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeepZoomInfo(completed eviction) error = %v, want ErrNotFound", err)
	}
	regenerated, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || !regenerated.Created || regenerated.State != "queued" {
		t.Fatalf("PrepareDeepZoom(regenerate) = %+v, %v", regenerated, err)
	}
}

func TestDeepZoomReclaimLastSharedDetacherDeletesRetainedBlob(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "deep.zoom.reclaim.shared." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "deep.zoom.reclaim.shared."+suffix, storeKey)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	sharedBytes := []byte("deep zoom shared last-detacher cache artifact")
	staged, err := store.Stage(ctx, bytes.NewReader(sharedBytes), int64(len(sharedBytes)))
	if err != nil {
		t.Fatal(err)
	}
	committed, commitErr := store.Commit(ctx, staged, "cache/reclaim/shared/"+suffix)
	if abortErr := store.Abort(ctx, staged); commitErr == nil && abortErr != nil {
		commitErr = abortErr
	}
	if commitErr != nil {
		t.Fatal(commitErr)
	}
	var sharedBlobID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		)
		SELECT library_id, preview_store_id, 'cache', $2, $3, $4, 'image/jpeg'
		FROM carlina.libraries
		WHERE library_id = $1::uuid
		RETURNING blob_id::text
	`, fixture.LibraryID, committed.Key, staged.SHA256, staged.Bytes).Scan(&sharedBlobID); err != nil {
		t.Fatal(err)
	}

	type sourceRevision struct {
		assetID, revisionID, blobID, sha256 string
	}
	loadRevision := func(assetID, revisionID string) sourceRevision {
		t.Helper()
		var value sourceRevision
		if err := pool.QueryRow(ctx, `
			SELECT asset_id::text, revision_id::text, blob_id::text, sha256
			FROM carlina.asset_revisions
			WHERE asset_id = $1::uuid AND revision_id = $2::uuid
		`, assetID, revisionID).Scan(&value.assetID, &value.revisionID, &value.blobID, &value.sha256); err != nil {
			t.Fatal(err)
		}
		return value
	}
	firstRevision := loadRevision(fixture.SourceAssetID, fixture.SourceRevisionID)
	secondRevision := loadRevision(fixture.ManagedAssetID, fixture.ManagedRevisionID)

	type checkpoint struct {
		evictionID, jobID, pyramidID string
		lease                        jobs.Lease
	}
	createCheckpoint := func(revision sourceRevision) checkpoint {
		t.Helper()
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = transaction.Rollback(ctx) }()
		var evictionID, generationJobID, reclaimJobID, pyramidID string
		if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&evictionID); err != nil {
			t.Fatal(err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
			VALUES ('media', 'media.deep_zoom_pyramid', 'succeeded', '{}'::jsonb, clock_timestamp())
			RETURNING job_id::text
		`).Scan(&generationJobID); err != nil {
			t.Fatal(err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.deep_zoom_pyramids (
				revision_id, asset_id, library_id, source_blob_id, source_sha256,
				representation_contract, render_contract, tile_size, tile_overlap,
				width, height, maximum_scale_factor, tile_count, memory_mib, generation, job_id
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5,
				'iiif3-jpeg-v1', 'libvips-v1', 512, 0,
				1, 1, 1, 1, 1, 1, $6::uuid
			) RETURNING pyramid_id::text
		`, revision.revisionID, revision.assetID, fixture.LibraryID, revision.blobID, revision.sha256, generationJobID).Scan(&pyramidID); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(deepZoomReclaimPayload{EvictionID: evictionID})
		if err != nil {
			t.Fatal(err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind, payload, priority)
			VALUES ('media', 'media.deep_zoom_reclaim', $1::jsonb, 32767)
			RETURNING job_id::text
		`, payload).Scan(&reclaimJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.deep_zoom_evictions (
				eviction_id, pyramid_id, revision_id, asset_id, library_id, job_id
			) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid)
		`, evictionID, pyramidID, revision.revisionID, revision.assetID, fixture.LibraryID, reclaimJobID); err != nil {
			t.Fatal(err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.deep_zoom_tiles (
				pyramid_id, revision_id, asset_id, library_id, scale_factor, tile_x, tile_y,
				region_x, region_y, region_width, region_height, output_width, output_height,
				object_key, blob_id, published_at
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, 0, 0,
				0, 0, 1, 1, 1, 1, $5, $6::uuid, clock_timestamp()
			)
		`, pyramidID, revision.revisionID, revision.assetID, fixture.LibraryID, committed.Key, sharedBlobID); err != nil {
			t.Fatal(err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return checkpoint{evictionID: evictionID, jobID: reclaimJobID, pyramidID: pyramidID}
	}
	first := createCheckpoint(firstRevision)
	second := createCheckpoint(secondRevision)

	claimedFirst, found, err := jobRepository.ClaimKind(ctx, "media", deepZoomReclaimJobKind, "reclaim-shared-first")
	if err != nil || !found {
		t.Fatalf("ClaimKind(first shared reclaim) = %+v, %t, %v", claimedFirst, found, err)
	}
	claimedSecond, found, err := jobRepository.ClaimKind(ctx, "media", deepZoomReclaimJobKind, "reclaim-shared-second")
	if err != nil || !found || claimedFirst.ID == claimedSecond.ID {
		t.Fatalf("ClaimKind(second shared reclaim) = %+v, %t, %v", claimedSecond, found, err)
	}
	for _, value := range []*checkpoint{&first, &second} {
		switch value.jobID {
		case claimedFirst.ID:
			value.lease = claimedFirst.CurrentLease()
		case claimedSecond.ID:
			value.lease = claimedSecond.CurrentLease()
		default:
			t.Fatalf("unexpected claimed shared reclaim job %q", value.jobID)
		}
	}
	next := func(value checkpoint) DeepZoomReclaimAction {
		t.Helper()
		action, err := repository.NextDeepZoomReclaimAction(ctx, value.lease, value.evictionID)
		if err != nil {
			t.Fatal(err)
		}
		return action
	}
	assertContinue := func(label string, value checkpoint) {
		t.Helper()
		action := next(value)
		if !action.Continue || action.Delete || action.Completed {
			t.Fatalf("%s action = %+v", label, action)
		}
	}
	for _, value := range []checkpoint{first, second} {
		// Enrol its tile, select its child, then classify it while the other
		// pyramid still retains its shared tile reference.
		assertContinue("enrol shared cache", value)
		assertContinue("activate shared cache", value)
		assertContinue("classify shared cache", value)
		var childState string
		if err := pool.QueryRow(ctx, `
			SELECT state FROM carlina.deep_zoom_eviction_blobs
			WHERE eviction_id = $1::uuid AND blob_id = $2::uuid
		`, value.evictionID, sharedBlobID).Scan(&childState); err != nil || childState != "shared" {
			t.Fatalf("shared child state = %q, %v", childState, err)
		}
	}

	// First detacher proves that the other pyramid is still a global reference
	// and completes its shared ledger without touching the blob.
	assertContinue("detach first shared tile", first)
	assertContinue("complete first shared ledger", first)
	var firstChildState, blobState string
	if err := pool.QueryRow(ctx, `
		SELECT child.state, blob.state
		FROM carlina.deep_zoom_eviction_blobs AS child
		JOIN carlina.blobs AS blob ON blob.blob_id = child.blob_id
		WHERE child.eviction_id = $1::uuid AND child.blob_id = $2::uuid
	`, first.evictionID, sharedBlobID).Scan(&firstChildState, &blobState); err != nil || firstChildState != "completed" || blobState != "available" {
		t.Fatalf("first shared final sweep child=%q blob=%q err=%v", firstChildState, blobState, err)
	}

	assertContinue("detach second shared tile", second)
	deleteAction := next(second)
	if !deleteAction.Delete || deleteAction.ObjectKey != committed.Key || deleteAction.BackendKey != storeKey {
		t.Fatalf("last shared detacher action = %+v", deleteAction)
	}
	if err := store.Delete(ctx, deleteAction.ObjectKey); err != nil {
		t.Fatal(err)
	}
	if err := repository.MarkDeepZoomReclaimObjectDeleted(ctx, second.lease, second.evictionID); err != nil {
		t.Fatal(err)
	}
	assertContinue("remove last shared blob row", second)
	completed := next(second)
	if !completed.Completed || completed.Delete || completed.Continue {
		t.Fatalf("complete second shared reclaim action = %+v", completed)
	}
	completed = next(first)
	if !completed.Completed || completed.Delete || completed.Continue {
		t.Fatalf("complete first shared reclaim action = %+v", completed)
	}

	var remainingTiles, remainingBlobs, completedEvictions, completedJobs int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM carlina.deep_zoom_tiles WHERE pyramid_id IN ($1::uuid, $2::uuid)),
			(SELECT COUNT(*) FROM carlina.blobs WHERE blob_id = $3::uuid),
			(SELECT COUNT(*) FROM carlina.deep_zoom_evictions WHERE eviction_id IN ($4::uuid, $5::uuid) AND state = 'completed'),
			(SELECT COUNT(*) FROM carlina.jobs WHERE job_id IN ($6::uuid, $7::uuid) AND state = 'succeeded')
	`, first.pyramidID, second.pyramidID, sharedBlobID, first.evictionID, second.evictionID, first.jobID, second.jobID).Scan(
		&remainingTiles, &remainingBlobs, &completedEvictions, &completedJobs,
	); err != nil {
		t.Fatal(err)
	}
	if remainingTiles != 0 || remainingBlobs != 0 || completedEvictions != 2 || completedJobs != 2 {
		t.Fatalf("last shared reclaim rows tiles=%d blobs=%d evictions=%d jobs=%d", remainingTiles, remainingBlobs, completedEvictions, completedJobs)
	}
	if _, err := store.Stat(ctx, committed.Key); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("last shared cache object stat error = %v, want ErrObjectNotFound", err)
	}
}

// Clearing a pyramid removes the tiles that were made, not those still to do.
// What is left must not stand in the way of making the pyramid again.
func TestDeepZoomIsMadeAgainAfterAHalfFinishedPyramidWasCleared(t *testing.T) {
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store, err := storage.NewLocalStore("deep.zoom.half", filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "deep.zoom.half", store.BackendKey())
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `UPDATE carlina.asset_revisions SET width = 1025, height = 513
		WHERE revision_id = $1::uuid`, fixture.SourceRevisionID)
	if _, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	queue, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	claim := func(kind string) jobs.Job {
		t.Helper()
		job, found, err := queue.ClaimKind(ctx, "media", kind, "half")
		if err != nil || !found {
			t.Fatalf("ClaimKind(%s) = %t, %v", kind, found, err)
		}
		return job
	}

	// One tile is made, and then the job is given up.
	job := claim(deepZoomJobKind)
	var pyramidID string
	if err := pool.QueryRow(ctx, `SELECT pyramid_id::text FROM carlina.deep_zoom_pyramids`).Scan(&pyramidID); err != nil {
		t.Fatal(err)
	}
	target, err := repository.LoadDeepZoomPyramidTarget(ctx, job.CurrentLease(), pyramidID)
	if err != nil || len(target.Tiles) < 2 {
		t.Fatalf("LoadDeepZoomPyramidTarget() = %+v, %v", target, err)
	}
	if _, err := repository.PublishDeepZoomTile(ctx, job.CurrentLease(), target, target.Tiles[0],
		deepZoomFixtureArtifact(t, ctx, store, target, target.Tiles[0], 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.FailDeepZoomPyramid(ctx, job.CurrentLease(), jobs.Failure{Code: "media.deep_zoom_render"}); err != nil {
		t.Fatal(err)
	}

	if _, err := browser.ReclaimDeepZoomCache(ctx, fixture.UserID, fixture.SourceAssetID); err != nil {
		t.Fatal(err)
	}
	job = claim(deepZoomReclaimJobKind)
	var payload deepZoomReclaimPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for step, done := 0, false; !done; step++ {
		action, err := repository.NextDeepZoomReclaimAction(ctx, job.CurrentLease(), payload.EvictionID)
		if err != nil || step > 32 {
			t.Fatalf("NextDeepZoomReclaimAction(%d) = %+v, %v", step, action, err)
		}
		if action.Delete {
			if err := store.Delete(ctx, action.ObjectKey); err != nil {
				t.Fatal(err)
			}
			if err := repository.MarkDeepZoomReclaimObjectDeleted(ctx, job.CurrentLease(), payload.EvictionID); err != nil {
				t.Fatal(err)
			}
		}
		done = action.Completed
	}

	again, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || !again.Created || again.State != "queued" || again.TilesReady != 0 {
		t.Fatalf("PrepareDeepZoom() = %+v, %v", again, err)
	}
}
