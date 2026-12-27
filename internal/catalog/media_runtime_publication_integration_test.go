//go:build integration

package catalog

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestMediaRuntimeFenceStalesEveryNativePublicationPostgreSQL captures one
// boot snapshot, starts each real catalog publication transaction, then lets a
// concurrent activation commit before that transaction evaluates its fence.
// It therefore tests the transaction boundary rather than calling the check
// after an already-returned publication.
func TestMediaRuntimeFenceStalesEveryNativePublicationPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 24, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := mediaRuntimeAcceptanceActor(t, ctx, pool)
	profile, validation, oldSnapshot := stageMediaRuntimeAcceptanceSnapshot(t, ctx, runtimeRepository, actor)
	fixtureSuffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "media.runtime.acceptance." + fixtureSuffix
	store, err := storage.NewLocalStore(storeKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertMediaRuntimeManagedFixture(t, ctx, pool, "media.runtime.acceptance."+fixtureSuffix, storeKey)
	catalogRepository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 20})
	if err != nil {
		t.Fatal(err)
	}
	inspectionFixture := insertMediaRuntimeManagedFixture(t, ctx, pool, "media.runtime.acceptance."+fixtureSuffix+".inspection", storeKey+".inspection")

	t.Run("inspection", func(t *testing.T) {
		jobID := queueInspectionAcceptanceTarget(t, ctx, pool, inspectionFixture.RevisionID)
		claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID,
			"media", "media.inspect", "media-runtime-inspection", time.Minute)
		if err != nil || claimed.ID != jobID {
			t.Fatalf("exact inspection claim = %+v err=%v", claimed, err)
		}
		target, err := catalogRepository.LoadInspectionTarget(ctx, claimed.CurrentLease(), inspectionFixture.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		inspection := media.Inspection{Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24, Orientation: 1}
		publicationErr := runStaleMediaRuntimePublication(t, ctx, catalogRepository, runtimeRepository, actor, oldSnapshot, profile, validation, func() error {
			_, err := catalogRepository.CompleteInspection(ctx, claimed.CurrentLease(), target, inspection)
			return err
		})
		if !errors.Is(publicationErr, mediaruntime.ErrStale) {
			t.Fatalf("CompleteInspection() error = %v, want mediaruntime.ErrStale", publicationErr)
		}
		assertPendingInspectionUnpublished(t, ctx, pool, inspectionFixture.RevisionID, jobID)
	})

	t.Run("legacy derivative", func(t *testing.T) {
		reactivateMediaRuntimePolicyFixture(t, ctx, pool, fixture.LibraryID, fixtureSuffix+".legacy")
		browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
		if err != nil {
			t.Fatal(err)
		}
		requested, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.AssetID, DerivativeRequest{Recipe: "catalogue", Formats: []string{"jpeg"}})
		if err != nil || len(requested.Items) != 1 {
			t.Fatalf("RequestDerivatives() = %+v err=%v", requested, err)
		}
		var derivativeID, jobID string
		if err := pool.QueryRow(ctx, `
			SELECT derivative.derivative_id::text, derivative.job_id::text
			FROM carlina.derivatives AS derivative
			JOIN carlina.derivative_variants AS variant ON variant.variant_id=derivative.variant_id
			JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id=variant.recipe_id
			JOIN carlina.derivative_formats AS format ON format.format_id=variant.format_id
			WHERE derivative.revision_id=$1::uuid AND derivative.blob_id IS NULL
			  AND recipe.recipe_key='catalogue' AND format.format_key='jpeg'
			ORDER BY derivative.generation DESC LIMIT 1`, requested.RevisionID).Scan(&derivativeID, &jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767, available_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID,
			"media", "media.derivative", "media-runtime-derivative", time.Minute)
		if err != nil || claimed.ID != jobID {
			t.Fatalf("exact derivative claim = %+v err=%v", claimed, err)
		}
		target, err := catalogRepository.LoadDerivativeTarget(ctx, claimed.CurrentLease(), derivativeID)
		if err != nil {
			t.Fatal(err)
		}
		sha := strings.Repeat("a", 64)
		objectKey, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key, target.Format.Extension, sha)
		if err != nil {
			t.Fatal(err)
		}
		artifact := DerivativeArtifact{BackendKey: target.DestinationBackendKey, ObjectKey: objectKey, SHA256: sha, Bytes: 64,
			MediaType: target.Format.MediaType, Width: min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height),
			Encoder: "fixture", EncoderVersion: "runtime-acceptance", ProfileSHA256: strings.Repeat("b", 64)}
		publicationErr := runStaleMediaRuntimePublication(t, ctx, catalogRepository, runtimeRepository, actor, oldSnapshot, profile, validation, func() error {
			_, err := catalogRepository.CompleteDerivative(ctx, claimed.CurrentLease(), target, artifact)
			return err
		})
		if !errors.Is(publicationErr, mediaruntime.ErrStale) {
			t.Fatalf("CompleteDerivative() error = %v, want mediaruntime.ErrStale", publicationErr)
		}
		assertDerivativeUnpublished(t, ctx, pool, derivativeID, jobID)
	})

	t.Run("typed operation member", func(t *testing.T) {
		reactivateMediaRuntimePolicyFixture(t, ctx, pool, fixture.LibraryID, fixtureSuffix+".operation")
		policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
		if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
			t.Fatal(err)
		}
		target := inspectionTargetForRuntimeAcceptance(t, ctx, pool, fixture.RevisionID)
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := scheduleTypedDerivativePlanForTestTx(ctx, catalogRepository, transaction, target); err != nil {
			_ = transaction.Rollback(ctx)
			t.Fatal(err)
		}
		if err := transaction.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var operationID, jobID string
		if err := pool.QueryRow(ctx, `SELECT operation_id::text, job_id::text FROM carlina.derivative_operations WHERE revision_id=$1::uuid ORDER BY generation DESC LIMIT 1`, target.RevisionID).Scan(&operationID, &jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767,available_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID,
			"media", "media.derivative_operation", "media-runtime-operation", time.Minute)
		if err != nil || claimed.ID != jobID {
			t.Fatalf("exact derivative-operation claim = %+v err=%v", claimed, err)
		}
		operation, err := catalogRepository.LoadDerivativeOperationTarget(ctx, claimed.CurrentLease(), operationID)
		if err != nil || len(operation.Items) == 0 {
			t.Fatalf("LoadDerivativeOperationTarget() = %+v err=%v", operation, err)
		}
		item := operation.Items[0]
		artifact := derivativeOperationFixtureArtifact(t, operation, item)
		publicationErr := runStaleMediaRuntimePublication(t, ctx, catalogRepository, runtimeRepository, actor, oldSnapshot, profile, validation, func() error {
			return catalogRepository.PublishDerivativeOperationTarget(ctx, claimed.CurrentLease(), operation, item, artifact)
		})
		if !errors.Is(publicationErr, mediaruntime.ErrStale) {
			t.Fatalf("PublishDerivativeOperationTarget() error = %v, want mediaruntime.ErrStale", publicationErr)
		}
		assertDerivativeUnpublished(t, ctx, pool, item.DerivativeID, jobID)
		finalErr := runStaleMediaRuntimePublication(t, ctx, catalogRepository, runtimeRepository, actor, oldSnapshot, profile, validation, func() error {
			_, err := catalogRepository.CompleteDerivativeOperation(ctx, claimed.CurrentLease(), operation)
			return err
		})
		if !errors.Is(finalErr, mediaruntime.ErrStale) {
			t.Fatalf("CompleteDerivativeOperation() error = %v, want mediaruntime.ErrStale", finalErr)
		}
	})

	t.Run("deep zoom tile", func(t *testing.T) {
		// Keep this source in the same exact fixture but give the pyramid a
		// multi-coordinate plan so the publication is a real tile target.
		if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET width=1025,height=513 WHERE revision_id=$1::uuid`, fixture.RevisionID); err != nil {
			t.Fatal(err)
		}
		browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.AssetID)
		if err != nil || prepared.TilesTotal < 1 {
			t.Fatalf("PrepareDeepZoom() = %+v err=%v", prepared, err)
		}
		var pyramidID, jobID string
		if err := pool.QueryRow(ctx, `SELECT pyramid_id::text, job_id::text FROM carlina.deep_zoom_pyramids WHERE revision_id=$1::uuid ORDER BY generation DESC LIMIT 1`, fixture.RevisionID).Scan(&pyramidID, &jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767,available_at=clock_timestamp() WHERE job_id=$1::uuid`, jobID); err != nil {
			t.Fatal(err)
		}
		claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID,
			"media", "media.deep_zoom_pyramid", "media-runtime-deep-zoom", time.Minute)
		if err != nil || claimed.ID != jobID {
			t.Fatalf("exact deep-zoom claim = %+v err=%v", claimed, err)
		}
		loaded, err := catalogRepository.LoadDeepZoomPyramidTarget(ctx, claimed.CurrentLease(), pyramidID)
		if err != nil || len(loaded.Tiles) == 0 {
			t.Fatalf("LoadDeepZoomPyramidTarget() = %+v err=%v", loaded, err)
		}
		tile := loaded.Tiles[0]
		artifact := DeepZoomTileArtifact{BackendKey: loaded.DestinationBackendKey, ObjectKey: tile.ObjectKey, SHA256: strings.Repeat("d", 64), Bytes: 64,
			MediaType: "image/jpeg", Width: tile.OutputWidth, Height: tile.OutputHeight}
		publicationErr := runStaleMediaRuntimePublication(t, ctx, catalogRepository, runtimeRepository, actor, oldSnapshot, profile, validation, func() error {
			_, err := catalogRepository.PublishDeepZoomTile(ctx, claimed.CurrentLease(), loaded, tile, artifact)
			return err
		})
		if !errors.Is(publicationErr, mediaruntime.ErrStale) {
			t.Fatalf("PublishDeepZoomTile() error = %v, want mediaruntime.ErrStale", publicationErr)
		}
		var blobID *string
		if err := pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.deep_zoom_tiles WHERE tile_id=$1::uuid`, tile.TileID).Scan(&blobID); err != nil {
			t.Fatal(err)
		}
		if blobID != nil {
			t.Fatalf("stale deep zoom tile retained blob %q", *blobID)
		}
		finalErr := runStaleMediaRuntimePublication(t, ctx, catalogRepository, runtimeRepository, actor, oldSnapshot, profile, validation, func() error {
			_, err := catalogRepository.CompleteDeepZoomPyramid(ctx, claimed.CurrentLease(), loaded)
			return err
		})
		if !errors.Is(finalErr, mediaruntime.ErrStale) {
			t.Fatalf("CompleteDeepZoomPyramid() error = %v, want mediaruntime.ErrStale", finalErr)
		}
		var parentState string
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&parentState); err != nil {
			t.Fatal(err)
		}
		if parentState != string(jobs.StateRunning) {
			t.Fatalf("stale deep zoom parent state=%s, want running", parentState)
		}
	})
}

func stageMediaRuntimeAcceptanceSnapshot(t *testing.T, ctx context.Context, repository *mediaruntime.Repository, actor mediaruntime.Actor) (mediaruntime.Profile, mediaruntime.Validation, mediaruntime.Snapshot) {
	t.Helper()
	identity := "galleryd.runtime.acceptance-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	input := mediaruntime.ProfileInput{MediaStackIdentity: identity, Limits: mediaruntime.Limits{
		MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes,
		MaximumSourcePixels:          mediaruntime.DefaultMaximumSourcePixels,
		MaximumSourceDimension:       mediaruntime.DefaultMaximumSourceDimension,
		MaximumDerivativeBytes:       mediaruntime.DefaultMaximumDerivativeBytes,
		MaximumDecodeBytes:           mediaruntime.DefaultMaximumDecodeBytes,
		MaximumActiveMediaJobs:       mediaruntime.DefaultMaximumActiveMediaJobs,
		MaximumNativeThreadsPerJob:   mediaruntime.DefaultMaximumNativeThreadsPerJob,
	}}
	profile, err := repository.StageProfile(ctx, actor, input)
	if err != nil {
		t.Fatal(err)
	}
	validation, err := repository.RecordValidation(ctx, actor, mediaruntime.ValidationInput{ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity, Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: mediaruntime.CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}})
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := repository.Activate(ctx, actor, mediaruntime.ActivateInput{ExpectedGeneration: status.ActivationGeneration, ProfileID: profile.ProfileID, ValidationID: validation.ValidationID, Reason: "acceptance"})
	if err != nil {
		t.Fatal(err)
	}
	return profile, validation, snapshot
}

func runStaleMediaRuntimePublication(t *testing.T, ctx context.Context, catalogRepository *Repository, repository *mediaruntime.Repository, actor mediaruntime.Actor, old mediaruntime.Snapshot, profile mediaruntime.Profile, validation mediaruntime.Validation, publish func() error) error {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	catalogRepository.SetMediaRuntimeFence(func(checkContext context.Context, transaction pgx.Tx) error {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-checkContext.Done():
			return checkContext.Err()
		}
		return repository.CheckActiveInTransaction(checkContext, transaction, old)
	})
	defer catalogRepository.SetMediaRuntimeFence(nil)
	done := make(chan error, 1)
	go func() { done <- publish() }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		return errors.New("media publication did not reach runtime fence")
	}
	status, err := repository.Status(ctx)
	if err != nil {
		close(release)
		<-done
		return err
	}
	if _, err := repository.Activate(ctx, actor, mediaruntime.ActivateInput{
		ExpectedGeneration: status.ActivationGeneration, ProfileID: profile.ProfileID,
		ValidationID: validation.ValidationID, Reason: "runtime-fence-interleave",
	}); err != nil {
		close(release)
		<-done
		return err
	}
	close(release)
	return <-done
}

func mediaRuntimeAcceptanceActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool) mediaruntime.Actor {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,'Media runtime acceptance','admin') RETURNING user_id::text`, "media-runtime-acceptance-"+strconv.FormatInt(time.Now().UnixNano(), 36)).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return mediaruntime.Actor{UserID: userID, RequestID: "media-runtime-acceptance"}
}

type mediaRuntimeManagedFixture struct {
	UserID     string
	LibraryID  string
	AssetID    string
	RevisionID string
}

func insertMediaRuntimeManagedFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key, storeKey string) mediaRuntimeManagedFixture {
	t.Helper()
	if _, err := testsupport.EnsureSchema54Runtime(ctx, pool, key); err != nil {
		t.Fatal(err)
	}
	v2PolicyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var fixture mediaRuntimeManagedFixture
	var storeID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,'Media runtime catalog viewer') RETURNING user_id::text`, key+"-viewer").Scan(&fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	fixture.LibraryID, err = testsupport.InsertLibraryWithMigrationBindingTx(ctx, tx, key, "Media runtime catalog", storeID, storeID, v2PolicyID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testsupport.ActivateTypedBindingFixtureTx(ctx, tx, fixture.LibraryID, v2PolicyID, key); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'viewer',$2::uuid)`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	fixture.AssetID = insertCatalogVisibilityAsset(t, ctx, tx, fixture.LibraryID, storeID, "original", key, "runtime.jpg")
	if err := tx.QueryRow(ctx, `SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id=$1::uuid`, fixture.AssetID).Scan(&fixture.RevisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func queueInspectionAcceptanceTarget(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) string {
	t.Helper()
	var jobID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,priority) VALUES('media','media.inspect','queued',32767) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='pending_metadata', inspection_job_id=$2::uuid, inspected_at=NULL WHERE revision_id=$1::uuid`, revisionID, jobID); err != nil {
		t.Fatal(err)
	}
	return jobID
}

func inspectionTargetForRuntimeAcceptance(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) InspectionTarget {
	t.Helper()
	var target InspectionTarget
	if err := pool.QueryRow(ctx, `SELECT revision_id::text,asset_id::text,library_id::text,blob_id::text,sha256,byte_length,source_width,source_height,width,height,orientation FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, revisionID).Scan(&target.RevisionID, &target.AssetID, &target.LibraryID, &target.BlobID, &target.SHA256, &target.Bytes, &target.SourceWidth, &target.SourceHeight, &target.Width, &target.Height, &target.Orientation); err != nil {
		t.Fatal(err)
	}
	target.SourceFormat = imageformat.FormatJPEG
	return target
}

func assertPendingInspectionUnpublished(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID, jobID string) {
	t.Helper()
	var revisionState, jobState string
	var events, derivativeJobs int
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, revisionID).Scan(&revisionState); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&jobState); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.outbox WHERE idempotency_key=$1`, "media.inspect:"+jobID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE kind='media.derivative' AND payload->>'revision_id'=$1`, revisionID).Scan(&derivativeJobs); err != nil {
		t.Fatal(err)
	}
	if revisionState != "pending_metadata" || jobState != "running" || events != 0 || derivativeJobs != 0 {
		t.Fatalf("stale inspection state revision=%s job=%s events=%d derivative_jobs=%d", revisionState, jobState, events, derivativeJobs)
	}
}

func reactivateMediaRuntimePolicyFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, suffix string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var policyID string
	if err := tx.QueryRow(ctx, `SELECT derivative_policy_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if _, err := testsupport.ActivateTypedBindingFixtureTx(ctx, tx, libraryID, policyID, suffix); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func assertDerivativeUnpublished(t *testing.T, ctx context.Context, pool *pgxpool.Pool, derivativeID, jobID string) {
	t.Helper()
	var blobID *string
	if err := pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE derivative_id=$1::uuid`, derivativeID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if blobID != nil {
		t.Fatalf("stale derivative retained blob %q", *blobID)
	}
	if jobID != "" {
		var state string
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "running" {
			t.Fatalf("stale derivative job state=%s, want running", state)
		}
	}
}
