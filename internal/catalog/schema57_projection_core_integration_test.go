//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestSchema57ProjectionManagedLifecyclePostgreSQL keeps the reprojector
// honest independently of the API acceptance suite: a managed currentness
// change is immediately public as refreshing, an expired claim is recoverable,
// and only the exact epoch's durable continuation may seal the state clean.
func TestSchema57ProjectionManagedLifecyclePostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-projection-managed")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.projection.managed." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-projection-managed."+suffix)
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, asset.AssetID); err != nil {
		t.Fatal(err)
	}
	assertSchema57ProjectionRefreshing(t, ctx, pool, repository, actor, fixture.LibraryID, runID)
	job := claimSchema57Projection(t, ctx, pool, runID, "schema57-projection-expired")
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid AND state='running'`, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.ReapExpiredDerivativePreparationExecutionProjections(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, job.ID); err != nil {
		t.Fatal(err)
	}
	job = claimSchema57Projection(t, ctx, pool, runID, "schema57-projection-recovered")
	if _, err = repository.ProcessDerivativePreparationExecutionProjection(ctx, job); err != nil {
		t.Fatal(err)
	}
	drainSchema57ProjectionCore(t, ctx, pool, repository, runID)
	status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" || status.Run.Execution.Superseded != 1 {
		t.Fatalf("managed projection after recheck=%+v", status)
	}
	for name, statement := range map[string]string{
		"state": `UPDATE carlina.library_derivative_preparation_execution_states SET state='clean' WHERE run_id=$1::uuid`,
		"item":  `UPDATE carlina.library_derivative_preparation_execution_items SET bucket='queued' WHERE run_id=$1::uuid`,
		"shard": `UPDATE carlina.library_derivative_preparation_execution_shards SET queued_count=0 WHERE run_id=$1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, statement, runID); err == nil {
				t.Fatalf("direct projection %s mutation unexpectedly succeeded", name)
			}
		})
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, asset.AssetID); err != nil {
		t.Fatal(err)
	}
	cancelled := claimSchema57Projection(t, ctx, pool, runID, "schema57-projection-cancel")
	cancelRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cancelRepository.RequestCancellation(ctx, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.FailDerivativePreparationExecutionProjection(ctx, cancelled, jobs.Failure{Code: "schema57.cancelled", Message: "cancelled projection test", Retryable: true}); err != nil {
		t.Fatal(err)
	}
	assertSchema57ProjectionRefreshing(t, ctx, pool, repository, actor, fixture.LibraryID, runID)
	drainSchema57ProjectionCore(t, ctx, pool, repository, runID)
	status, err = repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil || status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" {
		t.Fatalf("cancelled projection successor status=%+v err=%v", status, err)
	}
}

// TestSchema57ProjectionSourceLifecyclePostgreSQL takes the source-backed
// fixture through the same epoch protocol.  A decision identity/action change
// is an indirect access predicate change, so it must enqueue the projector
// rather than leak an old clean aggregate.
func TestSchema57ProjectionSourceLifecyclePostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-projection-source")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "schema57-projection-source-store-"+suffix)
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.derivatives WHERE derivative_id=$1::uuid`, fixture.SourceDerivativeID); err != nil {
		t.Fatal(err)
	}
	ensureSchema57SourceSelectionIncluded(t, ctx, pool, fixture)
	var sessionID string
	tokenHash, csrfHash := schema57SessionHashes(suffix)
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, fixture.SourceOwnerID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.SourceOwnerID, SessionID: sessionID, CSRFHash: csrfHash, RequestID: "schema57.projection.source." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-projection-source."+suffix)
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude' WHERE source_object_id=$1::uuid`, fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	assertSchema57ProjectionRefreshing(t, ctx, pool, repository, actor, fixture.LibraryID, runID)
	drainSchema57ProjectionCore(t, ctx, pool, repository, runID)
	status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" || status.Run.Execution.Superseded != 1 {
		t.Fatalf("source projection after decision change=%+v", status)
	}
}

func TestSchema57ProjectionBulkInvalidationCoalescesPerLibraryPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-projection-bulk")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	for index := 0; index < 12; index++ {
		_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, fmt.Sprintf("%s-asset-%d", suffix, index))
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.projection.bulk." + suffix}
	_ = startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-projection-bulk."+suffix)
	var before int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE kind=$1`, DerivativePreparationExecutionProjectionJobKind).Scan(&before); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("bulk invalidation took %s", elapsed)
	}
	var after int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE kind=$1`, DerivativePreparationExecutionProjectionJobKind).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before+1 {
		t.Fatalf("bulk invalidation projection jobs before=%d after=%d, want exactly one successor", before, after)
	}
	status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil || status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "refreshing" {
		t.Fatalf("bulk invalidation status=%+v err=%v", status, err)
	}
}

func assertSchema57ProjectionRefreshing(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, actor DerivativePreparationActor, libraryID, runID string) {
	t.Helper()
	status, err := repository.DerivativePreparationStatus(ctx, actor, libraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "refreshing" {
		t.Fatalf("projection status=%+v, want refreshing", status)
	}
	var state string
	var jobID *string
	if err = pool.QueryRow(ctx, `SELECT state,projection_job_id::text FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid`, runID).Scan(&state, &jobID); err != nil {
		t.Fatal(err)
	}
	if state != "refreshing" || jobID == nil || *jobID == "" {
		t.Fatalf("projection state=%q job=%v", state, jobID)
	}
}
func claimSchema57Projection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID, worker string) jobs.Job {
	t.Helper()
	var jobID *string
	if err := pool.QueryRow(ctx, `
		SELECT projection_job_id::text
		FROM carlina.library_derivative_preparation_execution_states
		WHERE run_id=$1::uuid`, runID).Scan(&jobID); err != nil {
		t.Fatalf("load projection job for run %s: %v", runID, err)
	}
	if jobID == nil || *jobID == "" {
		t.Fatalf("run %s has no current projection job", runID)
	}
	repo, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 20})
	if err != nil {
		t.Fatal(err)
	}
	job, err := claimCatalogJobByID(ctx, pool, repo, *jobID, "media", DerivativePreparationExecutionProjectionJobKind, worker, time.Minute)
	if err != nil {
		t.Fatalf("claim execution projection job id=%s run=%s: %v", *jobID, runID, err)
	}
	return job
}
func drainSchema57ProjectionCore(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, runID string) {
	t.Helper()
	for index := 0; index < 32; index++ {
		var state string
		var jobID *string
		if err := pool.QueryRow(ctx, `
			SELECT state,projection_job_id::text
			FROM carlina.library_derivative_preparation_execution_states
			WHERE run_id=$1::uuid`, runID).Scan(&state, &jobID); err != nil {
			t.Fatalf("read execution projection state for run %s: %v", runID, err)
		}
		if state == "clean" {
			return
		}
		if jobID == nil || *jobID == "" {
			t.Fatalf("run %s is in projection state %q without a successor job", runID, state)
		}
		jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 20})
		if err != nil {
			t.Fatal(err)
		}
		job, err := claimCatalogJobByID(ctx, pool, jobRepository, *jobID, "media", DerivativePreparationExecutionProjectionJobKind,
			"schema57-projection-drain", time.Minute)
		if err != nil {
			t.Fatalf("claim execution projection job id=%s run=%s: %v", *jobID, runID, err)
		}
		if _, err = repository.ProcessDerivativePreparationExecutionProjection(ctx, job); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("process execution projection job id=%s run=%s: %v", *jobID, runID, err)
		}
	}
	var state string
	if err := pool.QueryRow(ctx, `
		SELECT state
		FROM carlina.library_derivative_preparation_execution_states
		WHERE run_id=$1::uuid`, runID).Scan(&state); err != nil {
		t.Fatalf("read execution projection state after 32 jobs for run %s: %v", runID, err)
	}
	if state == "clean" {
		return
	}
	t.Fatalf("execution projection for run %s did not drain within 32 jobs; state=%q", runID, state)
}
