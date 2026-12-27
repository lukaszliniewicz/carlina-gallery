//go:build integration

package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// This acceptance keeps the source-mutation lifecycle at the catalog boundary:
// pending and trashed managed originals must disappear from the same browser
// projections that already fence ordinary asset state, while restore returns
// the exact immutable revision to the active projection. It intentionally does
// not exercise a Nextcloud adapter or source metadata.
func TestBrowserCatalogManagedSourceMutationVisibilityPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 20, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	// Register pool cleanup before inserting the shared catalog fixture. The
	// fixture's own cleanup must run while its credential rows are reachable.
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.mutation." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "mutation-"+suffix, storeKey)
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "source-mutation-"+suffix)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Second, ReapLimit: 20})
	if err != nil {
		t.Fatal(err)
	}
	mutationRepository, err := sourcemutation.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	mutationActor := sourcemutation.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: "catalog-source-mutation-" + suffix}

	assertManagedTimelinePresence(t, ctx, browser, fixture, true)
	trashStatus, err := mutationRepository.Apply(ctx, mutationActor, sourcemutation.Input{AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0, Operation: sourcemutation.Trash, IdempotencyKey: "catalog-trash-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	assertManagedTimelinePresence(t, ctx, browser, fixture, false)
	if _, err = browser.OpenOriginal(ctx, fixture.UserID, fixture.ManagedAssetID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending OpenOriginal = %v, want ErrNotFound", err)
	}
	if _, err = browser.DownloadOptions(ctx, fixture.UserID, fixture.ManagedAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending DownloadOptions = %v, want ErrNotFound", err)
	}
	if _, err = browser.DeepZoomInfo(ctx, fixture.UserID, fixture.ManagedAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending DeepZoomInfo = %v, want ErrNotFound", err)
	}
	var derivativeJobsBefore int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE queue='media' AND kind='media.derivative'`).Scan(&derivativeJobsBefore); err != nil {
		t.Fatal(err)
	}
	if _, err = browser.RequestDerivatives(ctx, fixture.UserID, fixture.ManagedAssetID, DerivativeRequest{Recipe: "catalogue", Formats: []string{"jpeg"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending RequestDerivatives = %v, want ErrNotFound", err)
	}
	var derivativeJobsAfter int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE queue='media' AND kind='media.derivative'`).Scan(&derivativeJobsAfter); err != nil {
		t.Fatal(err)
	}
	if derivativeJobsAfter != derivativeJobsBefore {
		t.Fatalf("pending RequestDerivatives changed derivative job count %d -> %d", derivativeJobsBefore, derivativeJobsAfter)
	}

	trashJobID, err := sourceMutationJobID(ctx, pool, trashStatus.ActiveMutation.MutationID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, trashJobID,
		"source", "source.mutation", "catalog-source-mutation-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim source mutation = %+v, err=%v", claimed, err)
	}
	if err = mutationRepository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	assertManagedTimelinePresence(t, ctx, browser, fixture, false)
	if _, err = browser.OpenOriginal(ctx, fixture.UserID, fixture.ManagedAssetID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("trashed OpenOriginal = %v, want ErrNotFound", err)
	}
	if _, err = browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.ManagedAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("trashed PrepareDeepZoom = %v, want ErrNotFound", err)
	}

	status, err := mutationRepository.Apply(ctx, mutationActor, sourcemutation.Input{AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 2, Operation: sourcemutation.Restore, IdempotencyKey: "catalog-restore-" + suffix})
	if err != nil || status.LifecycleState != sourcemutation.RestorePending {
		t.Fatalf("restore pending = %+v, %v", status, err)
	}
	restoreJobID, err := sourceMutationJobID(ctx, pool, status.ActiveMutation.MutationID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err = claimCatalogJobByID(ctx, pool, jobRepository, restoreJobID,
		"source", "source.mutation", "catalog-source-mutation-restore-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim restore mutation = %+v, err=%v", claimed, err)
	}
	if err = mutationRepository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	assertManagedTimelinePresence(t, ctx, browser, fixture, true)

	// A browser derivative request that is already past its lock-free discovery
	// must wait for the lifecycle fence, then observe the pending state; it may
	// not schedule work after the source mutation has won the race. Holding the
	// asset row queues the trash command first and the request behind it.
	var derivativeCountBefore int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID).Scan(&derivativeCountBefore); err != nil {
		t.Fatal(err)
	}
	assetLock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer assetLock.Rollback(context.Background()) //nolint:errcheck
	if _, err = assetLock.Exec(ctx, `SELECT asset_id FROM carlina.assets WHERE asset_id=$1::uuid FOR UPDATE`, fixture.ManagedAssetID); err != nil {
		t.Fatal(err)
	}
	var raceStatus sourcemutation.Status
	trashDone := make(chan error, 1)
	go func() {
		var trashErr error
		raceStatus, trashErr = mutationRepository.Apply(ctx, mutationActor, sourcemutation.Input{
			AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID,
			ExpectedGeneration: 4, Operation: sourcemutation.Trash,
			IdempotencyKey: "catalog-race-trash-" + suffix,
		})
		trashDone <- trashErr
	}()
	waitForLockWaiters(t, ctx, pool, 1)
	requestDone := make(chan error, 1)
	go func() {
		_, requestErr := browser.RequestDerivatives(ctx, fixture.UserID, fixture.ManagedAssetID, DerivativeRequest{
			Recipe: "catalogue", Formats: []string{"jpeg"},
		})
		requestDone <- requestErr
	}()
	waitForLockWaiters(t, ctx, pool, 2)
	if err = assetLock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-trashDone; err != nil {
		t.Fatalf("second trash for derivative preclaim race = %v", err)
	}
	if requestErr := <-requestDone; !errors.Is(requestErr, ErrNotFound) {
		t.Fatalf("derivative request after pending lock release = %v, want ErrNotFound", requestErr)
	}
	var derivativeCountAfter int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid`, fixture.ManagedRevisionID).Scan(&derivativeCountAfter); err != nil {
		t.Fatal(err)
	}
	if derivativeCountAfter != derivativeCountBefore {
		t.Fatalf("pending derivative preclaim scheduled %d rows, want unchanged %d", derivativeCountAfter, derivativeCountBefore)
	}
	raceJobID, err := sourceMutationJobID(ctx, pool, raceStatus.ActiveMutation.MutationID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err = claimCatalogJobByID(ctx, pool, jobRepository, raceJobID,
		"source", "source.mutation", "catalog-source-mutation-race-cleanup", time.Minute)
	if err != nil {
		t.Fatalf("claim derivative preclaim cleanup mutation = %+v, err=%v", claimed, err)
	}
	if err = mutationRepository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("complete derivative preclaim cleanup mutation = %v", err)
	}
}

// waitForLockWaiters waits until this database has the wanted number of
// sessions queued on a lock.
func waitForLockWaiters(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want int) {
	t.Helper()
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("lock waiters = %d, want %d", waiting, want)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestManagedSourceMutationStalesPreclaimedInspectionPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 20, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.inspection-mutation." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "inspection-mutation-"+suffix, storeKey)
	actor := catalogTagFixtureActor(t, ctx, pool, fixture.UserID, fixture.LibraryID, "inspection-mutation-"+suffix)
	mutationActor := sourcemutation.Actor{
		UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash,
		RequestID: "inspection-mutation-" + suffix,
	}

	// A second, not-yet-current revision represents an inspection target that
	// was claimed before the lifecycle command. The command fences the current
	// revision and hides the asset first; completion must then fail closed
	// without publishing facts or scheduling derivatives for the stale target.
	var inspectionJobID, staleRevisionID string
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.jobs(queue,kind,payload,state,priority,idempotency_key,max_attempts)
		VALUES('media','media.inspect',jsonb_build_object('revision_id', $1::text),
			'queued',32767,$2,1)
		RETURNING job_id::text
	`, fixture.ManagedRevisionID, "inspection-mutation-"+suffix).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	var blobID, sourceSHA string
	if err = pool.QueryRow(ctx, `
		SELECT blob_id::text, sha256
		FROM carlina.asset_revisions WHERE revision_id=$1::uuid
	`, fixture.ManagedRevisionID).Scan(&blobID, &sourceSHA); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions(
			asset_id,library_id,blob_id,revision_number,source_filename,media_type,
			byte_length,sha256,state,inspection_job_id)
		SELECT asset_id,library_id,$3::uuid,2,'managed-preclaimed.jpg','image/jpeg',
			byte_length,$4,'pending_metadata',$5::uuid
		FROM carlina.asset_revisions WHERE revision_id=$1::uuid AND asset_id=$2::uuid
		RETURNING revision_id::text
	`, fixture.ManagedRevisionID, fixture.ManagedAssetID, blobID, sourceSHA, inspectionJobID).Scan(&staleRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET payload=jsonb_build_object('revision_id',$2::text) WHERE job_id=$1::uuid`, inspectionJobID, staleRevisionID); err != nil {
		t.Fatal(err)
	}

	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Second, ReapLimit: 20})
	if err != nil {
		t.Fatal(err)
	}
	catalogRepository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	claimedInspection, err := claimCatalogJobByID(ctx, pool, jobRepository, inspectionJobID,
		"media", "media.inspect", "inspection-preclaim-worker", time.Minute)
	if err != nil || claimedInspection.ID != inspectionJobID {
		t.Fatalf("claim inspection preclaim = %+v, err=%v", claimedInspection, err)
	}
	target, err := catalogRepository.LoadInspectionTarget(ctx, claimedInspection.CurrentLease(), staleRevisionID)
	if err != nil {
		t.Fatalf("load preclaimed inspection target = %+v, %v", target, err)
	}

	mutationRepository, err := sourcemutation.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	trashStatus, err := mutationRepository.Apply(ctx, mutationActor, sourcemutation.Input{
		AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID,
		ExpectedGeneration: 0, Operation: sourcemutation.Trash,
		IdempotencyKey: "inspection-preclaim-trash-" + suffix,
	})
	if err != nil {
		t.Fatalf("trash after inspection preclaim = %v", err)
	}
	if _, err = catalogRepository.CompleteInspection(ctx, claimedInspection.CurrentLease(), target, media.Inspection{
		Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24,
		Width: 32, Height: 24, Orientation: 1,
	}); !errors.Is(err, ErrDerivativeTargetStale) {
		t.Fatalf("stale preclaimed inspection completion = %v, want ErrDerivativeTargetStale", err)
	}
	if _, err = jobRepository.Fail(ctx, claimedInspection.CurrentLease(), jobs.Failure{
		Code: "media.inspect_stale", Message: "stale lifecycle acceptance target", Retryable: false,
	}); err != nil {
		t.Fatalf("finish stale inspection job = %v", err)
	}
	mutationJobID, err := sourceMutationJobID(ctx, pool, trashStatus.ActiveMutation.MutationID)
	if err != nil {
		t.Fatal(err)
	}
	claimedMutation, err := claimCatalogJobByID(ctx, pool, jobRepository, mutationJobID,
		"source", "source.mutation", "inspection-preclaim-mutation-worker", time.Minute)
	if err != nil {
		t.Fatalf("claim source mutation after inspection preclaim = %+v, err=%v", claimedMutation, err)
	}
	if err = mutationRepository.ProcessSourceMutation(ctx, claimedMutation); err != nil {
		t.Fatalf("process source mutation after stale inspection = %v", err)
	}

	var state string
	var generation int64
	if err = pool.QueryRow(ctx, `SELECT state,lifecycle_generation FROM carlina.assets WHERE asset_id=$1::uuid`, fixture.ManagedAssetID).Scan(&state, &generation); err != nil {
		t.Fatal(err)
	}
	if state != "trashed" || generation != 2 {
		t.Fatalf("post-preclaim lifecycle = %s/%d, want trashed/2", state, generation)
	}
	var revisionState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, staleRevisionID).Scan(&revisionState); err != nil {
		t.Fatal(err)
	}
	if revisionState != "pending_metadata" {
		t.Fatalf("stale inspection revision state = %q, want pending_metadata", revisionState)
	}
	var derivativeCount int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid`, staleRevisionID).Scan(&derivativeCount); err != nil {
		t.Fatal(err)
	}
	if derivativeCount != 0 {
		t.Fatalf("stale inspection scheduled %d derivative rows, want none", derivativeCount)
	}
}

func assertManagedTimelinePresence(t *testing.T, ctx context.Context, browser *BrowserCatalog, fixture catalogSourceVisibilityFixture, want bool) {
	t.Helper()
	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range page.Items {
		if item.AssetID == fixture.ManagedAssetID {
			found = true
			break
		}
	}
	if found != want {
		t.Fatalf("managed Timeline presence=%t, want %t; page=%+v", found, want, page)
	}
}
