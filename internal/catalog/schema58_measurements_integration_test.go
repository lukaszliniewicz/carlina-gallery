//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSchema58DerivativePreparationMeasurementsPostgreSQL exercises the
// aggregate only through a real Schema 56/57 scheduled run.  The two terminal
// operations deliberately differ: a retry/lease-recovery completion produces
// all observed values, while a cancelled operation proves terminal failures
// never leak bytes or timing facts.
func TestSchema58DerivativePreparationMeasurementsPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema58-measurements")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	first := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-completed")
	second := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-failed")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	// This acceptance exercises many independent evidence mutations. Keep its
	// report calls outside the production minute budget; admission itself is
	// covered by the deterministic gate test and the authority-first test below.
	repository.derivativePreparationMeasurementsGate = newDerivativePreparationMeasurementsGate(100, 1, time.Now)
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema58.measurements." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema58-measurements."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	completedOperation := schema57SingleOperation(t, ctx, pool, runID, first.RevisionID)
	failedOperation := schema57SingleOperation(t, ctx, pool, runID, second.RevisionID)

	var completedMembers int64
	if err = pool.QueryRow(ctx, `SELECT target_count FROM carlina.derivative_operations WHERE operation_id=$1::uuid`, completedOperation).Scan(&completedMembers); err != nil {
		t.Fatal(err)
	}
	const memberBytes = int64(1234)
	schema58PublishCompletedOperation(t, ctx, pool, fixture.LibraryID, fixture.DerivativeStoreID, completedOperation, suffix, memberBytes)
	if _, err = pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET state='cancelled',lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,
			cancel_requested_at=NULL,finished_at=clock_timestamp()
		WHERE job_id=(SELECT job_id FROM carlina.derivative_operations WHERE operation_id=$1::uuid)`, failedOperation); err != nil {
		t.Fatal(err)
	}
	drainSchema57ExecutionProjection(t, ctx, pool, repository)

	measurements, err := repository.DerivativePreparationMeasurements(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if measurements.State != "observed" || measurements.CompletedOperations != 1 || measurements.FailedOperations != 1 {
		t.Fatalf("measurements state/counts=%+v, want one observed completion and failure", measurements)
	}
	if want := fmt.Sprint(completedMembers * memberBytes); measurements.PublishedOutputBytes != want {
		t.Fatalf("logical output bytes=%q, want %q", measurements.PublishedOutputBytes, want)
	}
	if measurements.QueueWait == nil || measurements.QueueWait.Samples != 1 || measurements.QueueWait.P50MS != 1000 || measurements.QueueWait.P95MS != 1000 {
		t.Fatalf("queue wait=%+v, want one 1000ms sample", measurements.QueueWait)
	}
	if measurements.WorkerElapsed == nil || measurements.WorkerElapsed.Samples != 1 || measurements.WorkerElapsed.P50MS != 4000 || measurements.WorkerElapsed.P95MS != 4000 {
		t.Fatalf("worker elapsed=%+v, want one 4000ms sample", measurements.WorkerElapsed)
	}

	// Artifact availability is part of the completed-evidence predicate even
	// though Schema 57 only tracks whether members were published.  A clean
	// projection with an unavailable derivative blob must not become observed.
	var outputBlob string
	if err = pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE operation_id=$1::uuid ORDER BY ordinal LIMIT 1`, completedOperation).Scan(&outputBlob); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, outputBlob); err != nil {
		t.Fatal(err)
	}
	assertSchema58Unavailable(t, ctx, repository, actor, fixture.LibraryID, 0)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	assertSchema58Unavailable(t, ctx, repository, actor, fixture.LibraryID, 1)
	if _, err = pool.Exec(ctx, `UPDATE carlina.blobs SET state='available' WHERE blob_id=$1::uuid`, outputBlob); err != nil {
		t.Fatal(err)
	}
	assertSchema58Unavailable(t, ctx, repository, actor, fixture.LibraryID, 0)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	measurements, err = repository.DerivativePreparationMeasurements(ctx, actor, fixture.LibraryID)
	if err != nil || measurements.State != "observed" || measurements.CompletedOperations != 1 || measurements.FailedOperations != 1 {
		t.Fatalf("reavailable output measurements=%+v err=%v", measurements, err)
	}

	// A visibility change cannot return a stale partial aggregate.  After the
	// reprojector finishes, the exact item is superseded and remains absent.
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, first.AssetID); err != nil {
		t.Fatal(err)
	}
	// While the epoch is refreshing even an otherwise valid terminal failure is
	// withheld: the complete aggregate is unavailable, not partially stale.
	assertSchema58Unavailable(t, ctx, repository, actor, fixture.LibraryID, 0)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	assertSchema58Unavailable(t, ctx, repository, actor, fixture.LibraryID, 1)

	// A malformed causal row is absent rather than becoming an invented
	// measurement.  Replica mode is restricted to this disposable malformed
	// fixture; application paths cannot bypass the durable guards this way.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_work_items SET classification='stale',operation_id=NULL WHERE run_id=$1::uuid AND operation_id=$2::uuid`, runID, failedOperation); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	assertSchema58Unavailable(t, ctx, repository, actor, fixture.LibraryID, 0)

	contributor := insertSchema56Actor(t, ctx, pool, fixture.LibraryID, "contributor", suffix+"-contributor")
	if _, err = repository.DerivativePreparationMeasurements(ctx, contributor, fixture.LibraryID); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("contributor measurements error=%v, want opaque access denial", err)
	}
	foreign := insertSchema56UnattachedActor(t, ctx, pool, suffix+"-foreign")
	if _, err = repository.DerivativePreparationMeasurements(ctx, foreign, fixture.LibraryID); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("foreign measurements error=%v, want opaque access denial", err)
	}
	var unknownLibrary string
	if err = pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&unknownLibrary); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.DerivativePreparationMeasurements(ctx, actor, unknownLibrary); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("unknown library measurements error=%v, want opaque access denial", err)
	}
}

func TestSchema58DerivativePreparationMeasurementsNoRunPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema58-measurements-no-run")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema58.measurements.no-run." + suffix}
	measurements, err := repository.DerivativePreparationMeasurements(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if measurements.State != "unavailable" || measurements.CompletedOperations != 0 || measurements.FailedOperations != 0 || measurements.PublishedOutputBytes != "0" || measurements.QueueWait != nil || measurements.WorkerElapsed != nil {
		t.Fatalf("no-run measurements=%+v, want unavailable zero aggregate", measurements)
	}
	var states int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if states != 0 {
		t.Fatalf("observational no-run read created %d preparation states", states)
	}
}

func TestSchema58DerivativePreparationMeasurementsAdmissionFollowsAuthorityPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema58-measurements-admission")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	// Hold the only in-process report slot. A foreign caller must still receive
	// the normal opaque authorization result, not an admission fact; the owner
	// sees only the safe rate-limit contract.
	repository.derivativePreparationMeasurementsGate = newDerivativePreparationMeasurementsGate(6, 1, time.Now)
	release, err := repository.derivativePreparationMeasurementsGate.acquire(fixture.Actor.UserID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	foreign := insertSchema56UnattachedActor(t, ctx, pool, testsupport.Schema54Suffix("s58a"))
	if _, err = repository.DerivativePreparationMeasurements(ctx, foreign, fixture.LibraryID); !errors.Is(err, ErrDerivativePreparationAccessDenied) {
		t.Fatalf("foreign measurements error=%v, want opaque access denial before admission", err)
	}
	owner := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema58.measurements.admission." + suffix}
	if _, err = repository.DerivativePreparationMeasurements(ctx, owner, fixture.LibraryID); !errors.Is(err, ErrDerivativePreparationMeasurementsRateLimited) {
		t.Fatalf("owner measurements error=%v, want safe rate limit", err)
	}
}

func TestSchema58DerivativePreparationMeasurementsCurrentnessInterleavingPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema58-measurements-currentness")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema58.measurements.currentness." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema58-measurements-currentness."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	operationID := schema57SingleOperation(t, ctx, pool, runID, asset.RevisionID)
	schema58PublishCompletedOperation(t, ctx, pool, fixture.LibraryID, fixture.DerivativeStoreID, operationID, suffix, 1234)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	baseline, err := repository.DerivativePreparationMeasurements(ctx, actor, fixture.LibraryID)
	if err != nil || baseline.State != "observed" || baseline.CompletedOperations != 1 {
		t.Fatalf("baseline measurements=%+v err=%v, want observed completion", baseline, err)
	}
	var outputBlob string
	if err = pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE operation_id=$1::uuid ORDER BY ordinal LIMIT 1`, operationID).Scan(&outputBlob); err != nil {
		t.Fatal(err)
	}

	// The blob mutation takes the epoch/execution invalidation path but does not
	// commit yet. The report has already begun its repeatable-read snapshot and
	// must wait at the currentness gate, then retry into refreshing/unavailable
	// rather than return the baseline as a stale observation.
	invalidateTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer invalidateTx.Rollback(ctx) //nolint:errcheck
	if _, err = invalidateTx.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, outputBlob); err != nil {
		t.Fatal(err)
	}
	type result struct {
		measurements DerivativePreparationMeasurements
		err          error
	}
	reported := make(chan result, 1)
	reportCtx, cancelReport := context.WithTimeout(ctx, 20*time.Second)
	defer cancelReport()
	go func() {
		measurements, readErr := repository.DerivativePreparationMeasurements(reportCtx, actor, fixture.LibraryID)
		reported <- result{measurements: measurements, err: readErr}
	}()
	waitSchema58MeasurementsCurrentnessWaiter(t, ctx, pool)
	if err = invalidateTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-reported
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.measurements.State != "unavailable" || got.measurements.CompletedOperations != 0 || got.measurements.PublishedOutputBytes != "0" || got.measurements.QueueWait != nil || got.measurements.WorkerElapsed != nil {
		t.Fatalf("post-invalidation measurements=%+v, want current unavailable result", got.measurements)
	}
}

func waitSchema58MeasurementsCurrentnessWaiter(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%schema58_measurements_currentness%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("measurements read did not wait at the currentness gate")
}

func schema58PublishCompletedOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, derivativeStoreID, operationID, suffix string, byteLength int64) {
	t.Helper()
	var blobID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type)
		VALUES($1::uuid,$2::uuid,'derivative',$3,repeat('d',64),$4,'image/jpeg')
		RETURNING blob_id::text`, libraryID, derivativeStoreID, "schema58/output/"+suffix, byteLength).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.derivatives
		SET blob_id=$2::uuid,output_width=1,output_height=1,encoder='schema58',encoder_version='schema58-v1',color_profile_sha256=repeat('e',64),completed_at=clock_timestamp()
		WHERE operation_id=$1::uuid`, operationID, blobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET state='succeeded',attempt_count=3,lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,
			started_at=clock_timestamp()-interval '9 seconds',finished_at=clock_timestamp(),created_at=clock_timestamp()-interval '10 seconds'
		WHERE job_id=(SELECT job_id FROM carlina.derivative_operations WHERE operation_id=$1::uuid)`, operationID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token,status,started_at,last_heartbeat_at,finished_at)
		SELECT operation.job_id,attempt.attempt_number,'schema58-measurements',gen_random_uuid(),attempt.status,
		       job.created_at+attempt.started_offset,job.created_at+attempt.started_offset,job.created_at+attempt.finished_offset
		FROM carlina.derivative_operations operation
		JOIN carlina.jobs job ON job.job_id=operation.job_id
		CROSS JOIN (VALUES
			(1::smallint,'retryable'::text,interval '1 second',interval '2 seconds'),
			(2::smallint,'lease_expired'::text,interval '3 seconds',interval '5 seconds'),
			(3::smallint,'succeeded'::text,interval '6 seconds',interval '7 seconds')
		) AS attempt(attempt_number,status,started_offset,finished_offset)
		WHERE operation.operation_id=$1::uuid`, operationID); err != nil {
		t.Fatal(err)
	}
	// Updating exactly the state column is the ordinary hot execution trigger.
	// It recomputes the Schema 57 bucket after the completed artifacts exist.
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET state=state WHERE job_id=(SELECT job_id FROM carlina.derivative_operations WHERE operation_id=$1::uuid)`, operationID); err != nil {
		t.Fatal(err)
	}
}

func assertSchema58Unavailable(t *testing.T, ctx context.Context, repository *Repository, actor DerivativePreparationActor, libraryID string, failed int64) {
	t.Helper()
	measurements, err := repository.DerivativePreparationMeasurements(ctx, actor, libraryID)
	if err != nil {
		t.Fatal(err)
	}
	if measurements.State != "unavailable" || measurements.CompletedOperations != 0 || measurements.FailedOperations != failed || measurements.PublishedOutputBytes != "0" || measurements.QueueWait != nil || measurements.WorkerElapsed != nil {
		t.Fatalf("unavailable measurements=%+v, want failed=%d and no observations", measurements, failed)
	}
}
