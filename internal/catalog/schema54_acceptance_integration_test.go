//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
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
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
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
	oldOperation := scheduleSchema54PlannedOperation(t, ctx, pool, repository, asset)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	oldJob, err := claimCatalogJobByID(ctx, pool, jobRepository, oldOperation.JobID,
		"media", "media.derivative_operation", "schema54-old-race-worker", time.Minute)
	if err != nil || oldJob.ID != oldOperation.JobID {
		t.Fatalf("old operation claim = %+v, err=%v", oldJob, err)
	}
	setSchema54CatalogRepeatableRead(t, ctx, pool)

	type targetResult struct {
		target DerivativeOperationTarget
		err    error
	}
	targetDone := make(chan targetResult, 1)
	go func() {
		target, loadErr := repository.LoadDerivativeOperationTarget(ctx, oldJob.CurrentLease(), oldOperation.OperationID)
		targetDone <- targetResult{target: target, err: loadErr}
	}()
	loaded := <-targetDone
	if loaded.err != nil || len(loaded.target.Items) == 0 || loaded.target.PolicyBindingGeneration != oldOperation.BindingGeneration {
		t.Fatalf("old target load = %+v, %v; want executable generation %d", loaded.target, loaded.err, oldOperation.BindingGeneration)
	}
	oldTarget, oldItem := loaded.target, loaded.target.Items[0]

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
	if err := repository.PublishDerivativeOperationTarget(ctx, oldJob.CurrentLease(), oldTarget, oldItem,
		derivativeOperationFixtureArtifact(t, oldTarget, oldItem)); !errors.Is(err, ErrDerivativeTargetStale) {
		t.Fatalf("old target publication after reactivation = %v, want ErrDerivativeTargetStale", err)
	}
	if _, err := repository.CompleteDerivativeOperation(ctx, oldJob.CurrentLease(), oldTarget); !errors.Is(err, ErrDerivativeTargetStale) {
		t.Fatalf("old job completion after reactivation = %v, want ErrDerivativeTargetStale", err)
	}
	if _, err := jobRepository.Fail(ctx, oldJob.CurrentLease(), jobs.Failure{
		Code: "media.runtime_stale", Message: "schema54 old target race", Retryable: false,
	}); err != nil {
		t.Fatal(err)
	}

	var jobState string
	var publishedMembers, readyEvents, executableCount int
	if err := pool.QueryRow(ctx, `
		SELECT job.state,
			count(member.derivative_id) FILTER (WHERE member.blob_id IS NOT NULL),
			count(DISTINCT event.event_id),
			(SELECT count(*) FROM carlina.library_derivative_policy_executable_current
			 WHERE library_id=$2::uuid)
		FROM carlina.jobs AS job
		JOIN carlina.derivative_operations AS operation ON operation.job_id=job.job_id
		JOIN carlina.derivatives AS member ON member.operation_id=operation.operation_id
		LEFT JOIN carlina.outbox AS event
		  ON event.aggregate_id=member.derivative_id::text AND event.topic='derivative.ready'
		WHERE job.job_id=$1::uuid
		GROUP BY job.state`, oldJob.ID, fixture.LibraryID).
		Scan(&jobState, &publishedMembers, &readyEvents, &executableCount); err != nil {
		t.Fatal(err)
	}
	if jobState == string(jobs.StateSucceeded) || publishedMembers != 0 || readyEvents != 0 || executableCount != 1 {
		t.Fatalf("old race final state = job %s, published=%d, events=%d, executable=%d; want non-success/0/0/1",
			jobState, publishedMembers, readyEvents, executableCount)
	}
	/*
		The old target is deliberately published only after the reactivation
		wins the library lock. The complementary publication-first order is
		covered by TestSchema54ReactivationFencesOldAutomaticOperationPostgreSQL:
		its successful old publication is immediately superseded by the next
		head and cannot be delivered through the current executable view.
	*/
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
func TestSchema54LegacyPolicyDoesNotScheduleOrNegotiatePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("catalog-pending"))
	if err != nil {
		t.Fatal(err)
	}
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, ""); err != nil {
		t.Fatal(err)
	}
	asset := insertSchema54PendingAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("inspection"))
	catalogRepository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, asset.InspectionJobID,
		"media", "media.inspect", "schema54-pending-inspector", time.Minute)
	if err != nil || claimed.ID != asset.InspectionJobID {
		t.Fatalf("inspection claim = %+v, err=%v; want %s", claimed, err, asset.InspectionJobID)
	}
	inspectionTarget, err := catalogRepository.LoadInspectionTarget(ctx, claimed.CurrentLease(), asset.RevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalogRepository.CompleteInspection(ctx, claimed.CurrentLease(), inspectionTarget, media.Inspection{
		Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24,
		Orientation: 1, Warnings: []string{},
	}); err != nil {
		t.Fatalf("CompleteInspection() = %v", err)
	}
	var derivativeCount, operationCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid`, asset.RevisionID).Scan(&derivativeCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE revision_id=$1::uuid`, asset.RevisionID).Scan(&operationCount); err != nil {
		t.Fatal(err)
	}
	if derivativeCount != 0 || operationCount != 0 {
		t.Fatalf("inspection under a version 1 policy scheduled derivatives=%d operations=%d; want zero", derivativeCount, operationCount)
	}

	backendKey := "schema54.browser." + testsupport.Schema54Suffix("store")
	store, err := storage.NewLocalStore(backendKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := browser.RequestDerivatives(ctx, fixture.Actor.UserID, asset.AssetID, DerivativeRequest{
		Recipe: "screen", Formats: []string{"avif"}, ClientNegotiationVersion: derivativepolicy.Version,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("browser request under a version 1 policy = %v, want opaque not-found", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid`, asset.RevisionID).Scan(&derivativeCount); err != nil {
		t.Fatal(err)
	}
	if derivativeCount != 0 {
		t.Fatalf("browser request under a version 1 policy queued %d derivatives", derivativeCount)
	}

	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: fixture.Actor.RequestID}
	if _, err := policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "catalog-pending-activate",
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE revision_id=$1::uuid`, asset.RevisionID).Scan(&operationCount); err != nil {
		t.Fatal(err)
	}
	if operationCount != 0 {
		t.Fatalf("v3 activation created %d import-time operations; want zero", operationCount)
	}
	var bindingID string
	var bindingGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT binding_id::text,generation
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&bindingID, &bindingGeneration); err != nil {
		t.Fatal(err)
	}
	result, err := browser.RequestDerivatives(ctx, fixture.Actor.UserID, asset.AssetID, DerivativeRequest{
		Recipe: "screen", Formats: []string{"avif"}, ClientNegotiationVersion: derivativepolicy.Version,
	})
	if err != nil || len(result.Items) != 1 {
		t.Fatalf("active browser request = %+v, %v", result, err)
	}
	var browserBinding string
	var browserGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT derivative_policy_binding_id::text, derivative_policy_binding_generation
		FROM carlina.derivatives WHERE revision_id=$1::uuid
		ORDER BY generation DESC LIMIT 1`, asset.RevisionID).Scan(&browserBinding, &browserGeneration); err != nil {
		t.Fatal(err)
	}
	if browserBinding != bindingID || browserGeneration != bindingGeneration {
		t.Fatalf("browser derivative scope = %s/%d, want %s/%d", browserBinding, browserGeneration, bindingID, bindingGeneration)
	}
}

func TestSchema54ReactivationFencesOldAutomaticOperationPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("catalog-reactivate"))
	if err != nil {
		t.Fatal(err)
	}
	initialPolicyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, initialPolicyID); err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: fixture.Actor.RequestID}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "catalog-reactivate-first",
	}); err != nil {
		t.Fatal(err)
	}
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("operation"))
	catalogRepository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	firstOperation := scheduleSchema54PlannedOperation(t, ctx, pool, catalogRepository, asset)
	if firstOperation.BindingGeneration != 2 {
		t.Fatalf("first operation binding generation = %d, want 2", firstOperation.BindingGeneration)
	}
	if _, err := policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
		Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "catalog-reactivate-second",
	}); err != nil {
		t.Fatal(err)
	}
	secondOperation := scheduleSchema54PlannedOperation(t, ctx, pool, catalogRepository, asset)
	if secondOperation.OperationID == firstOperation.OperationID || secondOperation.JobID == firstOperation.JobID || secondOperation.BindingGeneration != 3 {
		t.Fatalf("reactivated operation = %+v, first=%+v; want distinct generation-three scope/job", secondOperation, firstOperation)
	}
	var firstKey, secondKey string
	if err := pool.QueryRow(ctx, `SELECT idempotency_key FROM carlina.jobs WHERE job_id=$1::uuid`, firstOperation.JobID).Scan(&firstKey); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT idempotency_key FROM carlina.jobs WHERE job_id=$1::uuid`, secondOperation.JobID).Scan(&secondKey); err != nil {
		t.Fatal(err)
	}
	if firstKey == secondKey || firstKey == "" || secondKey == "" {
		t.Fatalf("reactivation idempotency keys = %q/%q; want globally distinct keys", firstKey, secondKey)
	}

	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=2000 WHERE job_id=$1::uuid`, firstOperation.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=1000 WHERE job_id=$1::uuid`, secondOperation.JobID); err != nil {
		t.Fatal(err)
	}
	oldJob, err := claimCatalogJobByID(ctx, pool, jobRepository, firstOperation.JobID,
		"media", "media.derivative_operation", "schema54-old-worker", time.Minute)
	if err != nil || oldJob.ID != firstOperation.JobID {
		t.Fatalf("old operation claim = %+v, err=%v", oldJob, err)
	}
	if _, err := catalogRepository.LoadDerivativeOperationTarget(ctx, oldJob.CurrentLease(), firstOperation.OperationID); !errors.Is(err, ErrDerivativeTargetStale) {
		t.Fatalf("old operation target load = %v, want stale", err)
	}
	if _, err := jobRepository.Fail(ctx, oldJob.CurrentLease(), jobs.Failure{Code: "media.runtime_stale", Message: "schema54 test stale old operation", Retryable: false}); err != nil {
		t.Fatal(err)
	}

	newJob, err := claimCatalogJobByID(ctx, pool, jobRepository, secondOperation.JobID,
		"media", "media.derivative_operation", "schema54-new-worker", time.Minute)
	if err != nil || newJob.ID != secondOperation.JobID {
		t.Fatalf("new operation claim = %+v, err=%v", newJob, err)
	}
	newTarget, err := catalogRepository.LoadDerivativeOperationTarget(ctx, newJob.CurrentLease(), secondOperation.OperationID)
	if err != nil || newTarget.PolicyBindingGeneration != 3 || len(newTarget.Items) == 0 {
		t.Fatalf("new operation target = %+v, %v; want executable generation three", newTarget, err)
	}
	for _, item := range newTarget.Items {
		if err := catalogRepository.PublishDerivativeOperationTarget(ctx, newJob.CurrentLease(), newTarget, item, derivativeOperationFixtureArtifact(t, newTarget, item)); err != nil {
			t.Fatalf("publish new operation member %s: %v", item.DerivativeID, err)
		}
	}
	if _, err := catalogRepository.CompleteDerivativeOperation(ctx, newJob.CurrentLease(), newTarget); err != nil {
		t.Fatalf("complete new operation = %v", err)
	}
	var succeeded int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE job_id=$1::uuid AND state='succeeded'`, newJob.ID).Scan(&succeeded); err != nil {
		t.Fatal(err)
	}
	if succeeded != 1 {
		t.Fatalf("new operation job state count = %d, want succeeded", succeeded)
	}
}

type schema54Asset struct {
	AssetID, RevisionID, BlobID, InspectionJobID, SHA256 string
}

type schema54Operation struct {
	OperationID, JobID, BindingID string
	BindingGeneration             int64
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

func readyInspectionTarget(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset schema54Asset) InspectionTarget {
	t.Helper()
	var libraryID string
	if err := pool.QueryRow(ctx, `SELECT library_id::text FROM carlina.assets WHERE asset_id=$1::uuid`, asset.AssetID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	return InspectionTarget{RevisionID: asset.RevisionID, AssetID: asset.AssetID, LibraryID: libraryID,
		BlobID: asset.BlobID, SHA256: asset.SHA256, Bytes: 128, SourceFormat: imageformat.FormatJPEG,
		SourceWidth: 32, SourceHeight: 24, Width: 32, Height: 24, Orientation: 1}
}

// scheduleTypedDerivativePlanForTestTx exercises the versioned planner and
// operation scheduler directly. V3 intentionally has no import-time fanout;
// operation lifecycle tests still need an exact, explicitly requested plan.
func scheduleTypedDerivativePlanForTestTx(ctx context.Context, repository *Repository, tx pgx.Tx, target InspectionTarget) (derivativeOperationScheduleResult, error) {
	scope, policy, hasTypedPolicy, err := loadAutomaticDerivativePolicy(ctx, tx, target.LibraryID)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	if !hasTypedPolicy {
		return derivativeOperationScheduleResult{}, fmt.Errorf("typed derivative plan fixture requires an executable policy")
	}
	source, err := automaticDerivativeSourceFacts(target)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	plan, err := derivativepolicy.Automatic(source, policy)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	policyVariants, err := loadAutomaticV2Variants(ctx, tx, scope.PolicyID)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	variants, err := automaticV2ScheduledVariants(plan, policyVariants)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	result, err := repository.scheduleAutomaticDerivativeOperation(ctx, tx, target, scope, variants)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	if result.OperationID == "" {
		return derivativeOperationScheduleResult{}, fmt.Errorf("typed derivative plan fixture did not publish an operation")
	}
	return result, nil
}

func scheduleSchema54PlannedOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, asset schema54Asset) schema54Operation {
	t.Helper()
	target := readyInspectionTarget(t, ctx, pool, asset)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := scheduleTypedDerivativePlanForTestTx(ctx, repository, tx, target); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var operation schema54Operation
	if err := pool.QueryRow(ctx, `
		SELECT operation.operation_id::text, operation.job_id::text,
			operation.derivative_policy_binding_id::text, operation.derivative_policy_binding_generation
		FROM carlina.derivative_operations operation
		WHERE operation.revision_id=$1::uuid
		ORDER BY operation.generation DESC`, asset.RevisionID).Scan(&operation.OperationID, &operation.JobID, &operation.BindingID, &operation.BindingGeneration); err != nil {
		t.Fatal(err)
	}
	return operation
}
