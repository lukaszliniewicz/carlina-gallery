//go:build integration

package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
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
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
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
	mutationActor := fixture.signIn(t, pool)

	assertMayOpen(t, browser, fixture.UserID, fixture.ManagedAssetID, true)
	trashStatus, err := mutationRepository.Apply(ctx, mutationActor, sourcemutation.Input{AssetID: fixture.ManagedAssetID, ExpectedRevisionID: fixture.ManagedRevisionID, ExpectedGeneration: 0, Operation: sourcemutation.Trash, IdempotencyKey: "catalog-trash-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	assertMayOpen(t, browser, fixture.UserID, fixture.ManagedAssetID, false)
	if _, err = browser.DeepZoomInfo(ctx, fixture.UserID, fixture.ManagedAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending DeepZoomInfo = %v, want ErrNotFound", err)
	}
	if photos, err := browser.RequestPreviews(ctx, fixture.UserID, []string{fixture.ManagedAssetID}, false, previews.PriorityOpen); err != nil || len(photos) != 0 {
		t.Fatalf("pending RequestPreviews = %+v, %v, want nothing", photos, err)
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
	assertMayOpen(t, browser, fixture.UserID, fixture.ManagedAssetID, false)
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
	assertMayOpen(t, browser, fixture.UserID, fixture.ManagedAssetID, true)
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
	mutationActor := fixture.signIn(t, pool)

	// A second, not-yet-current revision represents an inspection target that
	// was claimed before the lifecycle command. The command fences the current
	// revision and hides the asset first; completion must then fail closed
	// without publishing facts for the stale target.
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
	}, previews.Finished{}); !errors.Is(err, ErrTargetStale) {
		t.Fatalf("stale preclaimed inspection completion = %v, want ErrTargetStale", err)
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
}

func (fixture catalogSourceVisibilityFixture) signIn(t *testing.T, pool *pgxpool.Pool) sourcemutation.Actor {
	t.Helper()
	actor := sourcemutation.Actor{UserID: fixture.UserID, CSRFHash: strings.Repeat("c", 64), RequestID: "catalog"}
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET role = 'owner' WHERE user_id = $1::uuid`, fixture.UserID)
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, encode(sha256(user_id::text::bytea), 'hex'), $2, auth_revision, now() + interval '5 minutes', now() + interval '10 minutes'
		FROM carlina.users WHERE user_id = $1::uuid RETURNING session_id::text`, fixture.UserID, actor.CSRFHash).Scan(&actor.SessionID); err != nil {
		t.Fatal(err)
	}
	return actor
}
