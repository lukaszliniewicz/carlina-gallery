//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSchema54ReactivationSerializesOldTargetPublicationPostgreSQL loads an
// old executable target, then queues both reactivation and its final
// publication behind one library row lock. Reactivation requests the lock
// first; publication therefore observes the new head after the lock is
// released and must become stale without attaching a blob or succeeding its
// old job. All wait points are PostgreSQL lock observations, never sleeps.
func TestSchema54ReactivationSerializesOldTargetPublicationPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 3, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("catalog-race"))
	if err != nil {
		t.Fatal(err)
	}
	policyID := ensureV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema54.catalog.race"}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema54-catalog-race-first",
	}); err != nil {
		t.Fatal(err)
	}
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("race-asset"))
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	scope := dependencyTestScope(t, ctx, pool, fixture.LibraryID)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := EnsureDerivativeDependencyTx(ctx, tx, repository.jobs, DerivativeDependencyRequest{
			RevisionID: asset.RevisionID, AssetID: asset.AssetID, LibraryID: fixture.LibraryID, PolicyID: scope.PolicyID,
			PolicyBindingID: scope.BindingID, PolicyBindingGeneration: scope.Generation,
			PolicyDefinitionDigest: scope.DefinitionDigest, RecipeKey: "catalogue", FormatKey: "jpeg",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var derivativeID, jobID string
	if err := pool.QueryRow(ctx, `SELECT derivative_id::text, job_id::text FROM carlina.derivatives WHERE revision_id=$1::uuid`,
		asset.RevisionID).Scan(&derivativeID, &jobID); err != nil {
		t.Fatal(err)
	}
	jobRepository := repository.jobs
	oldJob, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID, "media", "media.derivative", "schema54-old-race-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	setSchema54CatalogRepeatableRead(t, ctx, pool)

	oldTarget, err := repository.LoadDerivativeTarget(ctx, oldJob.CurrentLease(), derivativeID)
	if err != nil || oldTarget.PolicyBindingGeneration != scope.Generation {
		t.Fatalf("old target load = %+v, %v; want generation %d", oldTarget, err, scope.Generation)
	}

	blocker, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx) //nolint:errcheck
	if _, err := blocker.Exec(ctx, `
		SELECT library_id FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	activationDone := make(chan error, 1)
	go func() {
		_, activateErr := policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
			LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
			Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema54-catalog-race-second",
		})
		activationDone <- activateErr
	}()
	phaseCtx, phaseCancel := context.WithTimeout(ctx, 10*time.Second)
	defer phaseCancel()
	if err := waitForSchema54CatalogWaiter(phaseCtx, pool, 1, "SELECT library_id::text FROM carlina.libraries", "FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-activationDone:
		if err != nil {
			t.Fatalf("policy reactivation = %v", err)
		}
	case <-phaseCtx.Done():
		t.Fatalf("policy reactivation did not finish after library lock release: %v", phaseCtx.Err())
	}
	if _, err := repository.CompleteDerivative(ctx, oldJob.CurrentLease(), oldTarget, derivativeArtifactFixture(t, oldTarget)); !errors.Is(err, ErrDerivativeTargetStale) {
		t.Fatalf("old target publication after reactivation = %v, want ErrDerivativeTargetStale", err)
	}
	if _, err := jobRepository.Fail(ctx, oldJob.CurrentLease(), jobs.Failure{
		Code: "media.runtime_stale", Message: "schema54 old target race", Retryable: false,
	}); err != nil {
		t.Fatal(err)
	}

	assertDerivativeUnpublished(t, ctx, pool, derivativeID, "")
}

func setSchema54CatalogRepeatableRead(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	connections := make([]*pgxpool.Conn, 0, 3)
	for i := 0; i < 3; i++ {
		connection, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := connection.Exec(ctx, `SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL REPEATABLE READ`); err != nil {
			connection.Release()
			t.Fatal(err)
		}
		connections = append(connections, connection)
	}
	for _, connection := range connections {
		connection.Release()
	}
}

func waitForSchema54CatalogWaiter(ctx context.Context, pool *pgxpool.Pool, minimum int, needles ...string) error {
	for {
		conditions := []string{
			"NOT lock.granted",
			"lock.locktype IN ('transactionid','tuple')",
			"activity.query LIKE '%carlina.libraries%'",
		}
		arguments := make([]any, 0, len(needles))
		for index, needle := range needles {
			conditions = append(conditions, fmt.Sprintf("activity.query LIKE $%d", index+1))
			arguments = append(arguments, "%"+needle+"%")
		}
		statement := `
			SELECT count(DISTINCT lock.pid)
			FROM pg_locks AS lock
			JOIN pg_stat_activity AS activity ON activity.pid=lock.pid
			WHERE ` + strings.Join(conditions, " AND ")
		var waiting int
		if err := pool.QueryRow(ctx, statement, arguments...).Scan(&waiting); err != nil {
			return fmt.Errorf("inspect schema54 catalog waiters: %w", err)
		}
		if waiting >= minimum {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for schema54 catalog lock waiter: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Previews cannot be prepared for a version 1 policy, so nothing is scheduled
// or offered before a newer one is chosen.
type schema54Asset struct {
	AssetID, RevisionID, BlobID, InspectionJobID, SHA256 string
}

func insertSchema54ReadyAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, storeID, suffix string) schema54Asset {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	asset := insertSchema54AssetTx(t, ctx, tx, libraryID, storeID, suffix, "ready")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return asset
}

func insertSchema54PendingAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, storeID, suffix string) schema54Asset {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	asset := insertSchema54AssetTx(t, ctx, tx, libraryID, storeID, suffix, "pending_metadata")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return asset
}

func insertSchema54AssetTx(t *testing.T, ctx context.Context, tx pgx.Tx, libraryID, storeID, suffix, state string) schema54Asset {
	t.Helper()
	digest := sha256.Sum256([]byte("schema54.asset." + suffix))
	sha := hex.EncodeToString(digest[:])
	asset := schema54Asset{SHA256: sha}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type)
		VALUES($1::uuid,$2::uuid,'original',$3,$4,128,'image/jpeg') RETURNING blob_id::text`,
		libraryID, storeID, "schema54/input/"+suffix, sha).Scan(&asset.BlobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&asset.AssetID); err != nil {
		t.Fatal(err)
	}
	jobState := "succeeded"
	if state == "pending_metadata" {
		jobState = "queued"
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts,finished_at)
		VALUES('media','media.inspect','{}'::jsonb,$1,1000,5,CASE WHEN $1='succeeded' THEN clock_timestamp() ELSE NULL END)
		RETURNING job_id::text`, jobState).Scan(&asset.InspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions(
			asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,
			width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id)
		VALUES($1::uuid,$2::uuid,$3::uuid,1,$4,'image/jpeg',128,$5,$6,32,24,32,24,1,
			CASE WHEN $6='ready' THEN 'test-v2' ELSE NULL END,
			CASE WHEN $6='ready' THEN clock_timestamp() ELSE NULL END,$7::uuid)
		RETURNING revision_id::text`, asset.AssetID, libraryID, asset.BlobID, "schema54-"+suffix+".jpg", sha, state, asset.InspectionJobID).Scan(&asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, asset.AssetID, asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	return asset
}

func derivativeArtifactFixture(t *testing.T, target DerivativeTarget) DerivativeArtifact {
	t.Helper()
	sha := strings.Repeat("a", 64)
	key, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key, target.Format.Extension, sha)
	if err != nil {
		t.Fatal(err)
	}
	return DerivativeArtifact{
		BackendKey: target.DestinationBackendKey, ObjectKey: key, SHA256: sha, Bytes: 100, MediaType: target.Format.MediaType,
		Width: min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height),
		Encoder: "fixture", EncoderVersion: "v1", ProfileSHA256: strings.Repeat("b", 64),
	}
}
