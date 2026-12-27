//go:build integration

package source

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// claimSelectionActivationJob creates a real fenced attempt for exactly the
// pending work job, without consuming unrelated source jobs in shared fixtures.
func claimSelectionActivationJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workID string) (jobs.Lease, SelectionActivationJob) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var lease jobs.Lease
	var attempt int16
	var payload SelectionActivationJob
	err = tx.QueryRow(ctx, `UPDATE carlina.jobs job SET state='running',attempt_count=attempt_count+1,
 lease_owner='selection-activation-integration',lease_token=gen_random_uuid(),lease_expires_at=clock_timestamp()+interval '30 seconds',
 started_at=COALESCE(started_at,clock_timestamp()),updated_at=clock_timestamp()
 FROM carlina.source_selection_activation_work work WHERE work.work_id=$1::uuid AND job.job_id=work.job_id
 AND job.kind='source.selection_activate' AND job.state='queued'
 RETURNING job.job_id::text,job.lease_owner,job.lease_token::text,job.attempt_count,work.work_id::text,work.sequence`, workID).Scan(
		&lease.JobID, &lease.WorkerID, &lease.Token, &attempt, &payload.WorkID, &payload.Sequence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token) VALUES($1::uuid,$2,$3,$4::uuid)`, lease.JobID, attempt, lease.WorkerID, lease.Token); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return lease, payload
}

// driveSelectionActivationWork is shared by dense/source integration contracts.
// Each iteration verifies a separately committed <=500-object page and releases
// the binding lock before a newly constructed repository continues the cursor.
func driveSelectionActivationWork(t *testing.T, ctx context.Context, pool *pgxpool.Pool, coordinator *Coordinator,
	session identity.Session, bindingID string, result SelectionActivationResult,
) SelectionActivationResult {
	t.Helper()
	if result.Activation == nil {
		return result
	}
	id := result.Activation.ID
	checks := result.Activation.ChecksCompleted
	for iteration := 0; iteration < 10000; iteration++ {
		lease, payload := claimSelectionActivationJob(t, ctx, pool, id)
		restarted, err := NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		batch, err := restarted.ProcessSelectionActivationBatch(ctx, lease, payload)
		if err != nil {
			t.Fatalf("activation batch %d: %v", iteration, err)
		}
		if batch.ChecksCompleted-checks < 0 || batch.ChecksCompleted-checks > 500 {
			t.Fatalf("unbounded committed page: %d -> %d", checks, batch.ChecksCompleted)
		}
		checks = batch.ChecksCompleted
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE NOWAIT`, bindingID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("binding lock retained across batches: %v", err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if batch.State == "completed" {
			state, err := coordinator.GetSelection(ctx, session, bindingID)
			if err != nil {
				t.Fatal(err)
			}
			var document []byte
			if err := pool.QueryRow(ctx, `SELECT evaluation FROM carlina.source_selection_activation_work WHERE work_id=$1::uuid`, id).Scan(&document); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(document, &result.Evaluation); err != nil {
				t.Fatal(err)
			}
			result.State = state
			result.Activation = state.Activation
			result.Activated = true
			return result
		}
	}
	t.Fatal("activation exceeded finite fixture batch budget")
	return SelectionActivationResult{}
}

func TestResumableSelectionActivationPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='manager' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.libraryID, fixture.targetUserID); err != nil {
		t.Fatal(err)
	}
	assertSelectionActivationAuthorityLocks(t, ctx, pool, fixture)
	coordinator := &Coordinator{repository: fixture.sources}
	step, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "selection-activation-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.source_objects(source_binding_id,source_grant_id,connector_account_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,state,seen_scan_id)
 SELECT $1::uuid,$1::uuid,$2::uuid,$3::uuid,'activation-'||number,'fileid','/Existing/photo-'||number||'.jpg','photo-'||number||'.jpg',false,'image/jpeg','v1',1,'active',$4::uuid
 FROM generate_series(1,50001) number`, fixture.bindingID, fixture.connectorID, fixture.libraryID, step.ScanID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_scans SET state='completed',completed_at=clock_timestamp(),lease_token=NULL,lease_expires_at=NULL WHERE scan_id=$1::uuid`, step.ScanID); err != nil {
		t.Fatal(err)
	}
	staleMaterializations := seedSelectionActivationMaterializations(t, ctx, fixture, 501, false)
	// Keep one owner running to verify that cleanup only requests cancellation.
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET state='running',lease_owner='stale-materialization-owner',lease_token=gen_random_uuid(),lease_expires_at=clock_timestamp()+interval '10 minutes',attempt_count=1 WHERE job_id=$1::uuid`, staleMaterializations[0].JobID); err != nil {
		t.Fatal(err)
	}
	oldPreparation, err := fixture.sources.startPreparation(ctx, fixture.session, fixture.bindingID, StartPreparationInput{ScanID: step.ScanID}, "activation-old-preparation")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := coordinator.CreateSelectionPolicy(ctx, fixture.session, fixture.bindingID, CreateSelectionPolicyInput{Definition: SelectionDefinition{Name: "Async exclude", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive, Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/photo-50001.jpg"}}}}, "selection-activation-policy")
	if err != nil {
		t.Fatal(err)
	}
	before, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
	if err != nil {
		t.Fatal(err)
	}
	start := func() SelectionActivationResult {
		result, err := coordinator.ActivateSelectionPolicy(ctx, fixture.session, fixture.bindingID, policy.Policy.ID, "selection-activation-start")
		if err != nil || result.Activation == nil || result.Activated {
			t.Fatalf("start=%+v error=%v", result, err)
		}
		return result
	}
	result := start()
	assertSelectionActivationIntentImmutable(t, ctx, pool, result.Activation.ID)

	replay := start()
	if result.Activation.ID != replay.Activation.ID {
		t.Fatal("pending activation replay created different work")
	}
	lease, payload := claimSelectionActivationJob(t, ctx, pool, result.Activation.ID)
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, lease.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("expired lease=%v", err)
	}
	// ClaimKind owns expired-lease retry; no new activation queue/reaper is used.

	var job jobs.Job
	var found bool
	for attempt := 0; attempt < 150; attempt++ {
		job, found, err = fixture.sources.jobs.ClaimKind(ctx, "source", selectionActivationJobKind, "selection-activation-restarted")
		if err != nil || found {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || !found {
		t.Fatalf("reclaim found=%t error=%v", found, err)
	}
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	batch, err := fixture.sources.ProcessSelectionActivationBatch(ctx, job.CurrentLease(), payload)
	if err != nil || batch.ChecksCompleted != 500 {
		t.Fatalf("first batch=%+v error=%v", batch, err)
	}
	result.Activation.ChecksCompleted = batch.ChecksCompleted
	current, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
	if err != nil || current.ActivePolicy.ID != before.ActivePolicy.ID || current.SelectionGeneration != before.SelectionGeneration {
		t.Fatalf("early authority switch=%+v error=%v", current, err)
	}
	var oldVisible int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects object
 JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id
 JOIN carlina.source_selection_decisions decision ON decision.source_object_id=object.source_object_id AND decision.policy_id=binding.active_policy_id
 WHERE object.source_binding_id=$1::uuid AND object.state='active' AND object.mutation_state='active' AND decision.action='include'`, fixture.bindingID).Scan(&oldVisible); err != nil || oldVisible != 50001 {
		t.Fatalf("pre-flip current selection visibility=%d error=%v", oldVisible, err)
	}
	// Production writers lock the binding. Insert an object below the persisted
	// UUID cursor and rename an already-decided object while keeping that order.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_objects(source_object_id,source_binding_id,source_grant_id,connector_account_id,library_id,external_id,identity_kind,path,name,is_collection,media_type,etag,content_length,state,seen_scan_id)
 VALUES('00000000-0000-4000-8000-000000000001',$1::uuid,$1::uuid,$2::uuid,$3::uuid,'activation-lower','fileid','/Existing/lower.jpg','lower.jpg',false,'image/jpeg','v1',1,'active',$4::uuid)`, fixture.bindingID, fixture.connectorID, fixture.libraryID, step.ScanID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET path='/Existing/renamed.jpg',name='renamed.jpg' WHERE source_object_id=(SELECT decision.source_object_id FROM carlina.source_selection_decisions decision JOIN carlina.source_objects object USING(source_object_id) WHERE policy_id=$1::uuid AND object.path<>'/Existing/photo-50001.jpg' ORDER BY decision.source_object_id LIMIT 1)`, policy.Policy.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Stop at the committed flip so new-generation requests can race bounded
	// cleanup. They must survive while all 501 stale requests are handled.
	for iteration := 0; iteration < 1000; iteration++ {
		lease, payload := claimSelectionActivationJob(t, ctx, pool, result.Activation.ID)
		batch, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload)
		if err != nil {
			t.Fatal(err)
		}
		if batch.ChecksCompleted-result.Activation.ChecksCompleted > 500 {
			t.Fatal("activation page exceeded bound")
		}
		result.Activation.ChecksCompleted = batch.ChecksCompleted
		if batch.State == "cleaning" {
			break
		}
		if iteration == 999 {
			t.Fatal("activation did not reach cleanup")
		}
	}
	if _, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, result.Activation.ID, "cancel-after-flip"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel after flip=%v", err)
	}
	newMaterialization := seedSelectionActivationMaterializations(t, ctx, fixture, 1, true)[0]
	if _, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "activation-old-preparation-scan-fence"); !errors.Is(err, ErrBusy) {
		t.Fatalf("scan with stale preparation before cleanup=%v, want ErrBusy", err)
	}
	// The old preparation intentionally blocks scans until bounded cleanup.
	// Finish one cleanup page before creating the new scan/preparation, then
	// verify the remaining cleanup page preserves both current-generation jobs.
	lease, payload = claimSelectionActivationJob(t, ctx, pool, result.Activation.ID)
	cleanupBatch, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload)
	if err != nil || cleanupBatch.State != "cleaning" {
		t.Fatalf("first cleanup=%+v error=%v", cleanupBatch, err)
	}
	newStep, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "activation-new-preparation-scan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET seen_scan_id=$2::uuid WHERE source_binding_id=$1::uuid`, fixture.bindingID, newStep.ScanID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_scans SET state='completed',completed_at=clock_timestamp(),lease_token=NULL,lease_expires_at=NULL WHERE scan_id=$1::uuid`, newStep.ScanID); err != nil {
		t.Fatal(err)
	}
	currentPreparation, err := fixture.sources.startPreparation(ctx, fixture.session, fixture.bindingID, StartPreparationInput{ScanID: newStep.ScanID}, "activation-new-preparation")
	if err != nil {
		t.Fatal(err)
	}
	result = driveSelectionActivationWork(t, ctx, pool, coordinator, fixture.session, fixture.bindingID, result)
	var currentPreparationJobID string
	if err := pool.QueryRow(ctx, `SELECT prepare_job_id::text FROM carlina.source_preparations WHERE preparation_id=$1::uuid`, currentPreparation.Preparation.ID).Scan(&currentPreparationJobID); err != nil {
		t.Fatal(err)
	}
	var preservedJobs, staleQueued, staleRunning int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE job_id=ANY($1::uuid[]) AND state='queued' AND cancel_requested_at IS NULL`, []string{newMaterialization.JobID, currentPreparationJobID}).Scan(&preservedJobs); err != nil {
		t.Fatal(err)
	}
	if preservedJobs != 2 {
		t.Fatalf("cleanup cancelled new-generation jobs: preserved=%d", preservedJobs)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE job.state='cancelled' AND materialization.state='failed'),count(*) FILTER(WHERE job.state='running' AND job.cancel_requested_at IS NOT NULL AND materialization.state='requested')
 FROM carlina.source_materializations materialization JOIN carlina.jobs job ON job.job_id=materialization.materialization_job_id
 WHERE materialization.source_binding_id=$1::uuid AND materialization.selection_generation=$2`, fixture.bindingID, before.SelectionGeneration).Scan(&staleQueued, &staleRunning); err != nil {
		t.Fatal(err)
	}
	if staleQueued != 500 || staleRunning != 1 {
		t.Fatalf("cleanup stale queued=%d running=%d", staleQueued, staleRunning)
	}
	var oldPreparationState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.source_preparations WHERE preparation_id=$1::uuid`, oldPreparation.Preparation.ID).Scan(&oldPreparationState); err != nil || oldPreparationState != "cancelled" {
		t.Fatalf("stale preparation=%s error=%v", oldPreparationState, err)
	}

	if result.State.ActivePolicy.ID != policy.Policy.ID || result.State.SelectionGeneration != before.SelectionGeneration+1 || result.Activation.Passes < 2 {
		t.Fatalf("completed selection=%+v", result)
	}
	if result.Evaluation != (SelectionEvaluation{Included: 1, Excluded: 50001, Changed: 50001, Hidden: 50001, Evaluated: 50002}) {
		t.Fatalf("evaluation=%+v", result.Evaluation)
	}
	var missing int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects object LEFT JOIN carlina.source_selection_decisions decision ON decision.source_object_id=object.source_object_id AND decision.policy_id=$2::uuid WHERE object.source_binding_id=$1::uuid AND (decision.source_object_id IS NULL OR decision.normalized_path<>substring(object.path FROM length('/Existing')+1))`, fixture.bindingID, policy.Policy.ID).Scan(&missing); err != nil || missing != 0 {
		t.Fatalf("current candidate coverage missing=%d error=%v", missing, err)
	}
	t.Run("cancel and authority fences", func(t *testing.T) {
		target := before.ActivePolicy.ID
		startPending := func() SelectionActivationResult {
			value, err := coordinator.ActivateSelectionPolicy(ctx, fixture.session, fixture.bindingID, target, "selection-activation-fence")
			if err != nil || value.Activation == nil {
				t.Fatalf("start fence=%+v error=%v", value, err)
			}
			return value
		}
		cancelled := startPending()
		state, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, cancelled.Activation.ID, "selection-activation-cancel")
		if err != nil || state.Activation.State != "cancelled" {
			t.Fatalf("cancel=%+v error=%v", state, err)
		}
		if _, err := coordinator.CancelSelectionActivation(ctx, fixture.session, fixture.bindingID, cancelled.Activation.ID, "selection-activation-cancel-replay"); err != nil {
			t.Fatal(err)
		}

		exhausted := startPending()
		exhaustedLease, _ := claimSelectionActivationJob(t, ctx, pool, exhausted.Activation.ID)
		if _, err := fixture.sources.jobs.Fail(ctx, exhaustedLease, jobs.Failure{Code: "source.selection_activation_exhausted", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		if recovered, err := fixture.sources.RecoverSelectionActivations(ctx, 10); err != nil || recovered != 1 {
			t.Fatalf("terminal recovery=%d error=%v", recovered, err)
		}
		recoveredState, err := coordinator.GetSelection(ctx, fixture.session, fixture.bindingID)
		if err != nil || recoveredState.Activation.State != "failed" || recoveredState.ActivePolicy.ID != policy.Policy.ID {
			t.Fatalf("terminal recovery state=%+v error=%v", recoveredState, err)
		}
		deadline := startPending()
		deadlineLease, deadlinePayload := claimSelectionActivationJob(t, ctx, pool, deadline.Activation.ID)
		previousClock := fixture.sources.now
		fixture.sources.now = func() time.Time { return deadline.Activation.CreatedAt.Add(61 * time.Minute) }
		_, deadlineErr := fixture.sources.ProcessSelectionActivationBatch(ctx, deadlineLease, deadlinePayload)
		fixture.sources.now = previousClock
		if !errors.Is(deadlineErr, ErrConflict) {
			t.Fatalf("preparation deadline=%v", deadlineErr)
		}
		if _, err := fixture.sources.FailSelectionActivation(ctx, deadlineLease, jobs.Failure{Code: "source.selection_activation_stale", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		drift := startPending()
		lease, payload := claimSelectionActivationJob(t, ctx, pool, drift.Activation.ID)
		authorityTx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := authorityTx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.bindingID); err != nil {
			_ = authorityTx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := authorityTx.Exec(ctx, `UPDATE carlina.source_bindings SET authority_revision=authority_revision+1 WHERE source_binding_id=$1::uuid`, fixture.bindingID); err != nil {
			_ = authorityTx.Rollback(ctx)
			t.Fatal(err)
		}
		if _, err := authorityTx.Exec(ctx, `UPDATE carlina.source_grants SET grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, fixture.bindingID); err != nil {
			_ = authorityTx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := authorityTx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, ErrConflict) {
			t.Fatalf("ABA authority drift=%v", err)
		}
		if _, err := fixture.sources.FailSelectionActivation(ctx, lease, jobs.Failure{Code: "source.selection_activation_stale", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		lost := startPending()
		lease, payload = claimSelectionActivationJob(t, ctx, pool, lost.Activation.ID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test.revoked' WHERE session_id=$1::uuid`, fixture.session.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.sources.ProcessSelectionActivationBatch(ctx, lease, payload); !errors.Is(err, ErrForbidden) {
			t.Fatalf("lost session=%v", err)
		}
		if _, err := fixture.sources.FailSelectionActivation(ctx, lease, jobs.Failure{Code: "source.selection_activation_stale", Retryable: false}); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("selection activation qualified %d objects over %d passes", result.Evaluation.Evaluated, result.Activation.Passes)
}

// Seed schema-valid requested rows without performing media reads or requiring
// a live cache store. Their production generation/decision insertion triggers
// and publication fences remain enabled.
func seedSelectionActivationMaterializations(t *testing.T, ctx context.Context, fixture createGrantBindingLockFixture, count int, current bool) []Materialization {
	t.Helper()
	tx, err := fixture.sources.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `SELECT source_object_id::text,name FROM carlina.source_objects WHERE source_binding_id=$1::uuid
 AND CASE WHEN $2 THEN path='/Existing/photo-50001.jpg' ELSE path<>'/Existing/photo-50001.jpg' END ORDER BY source_object_id LIMIT $3`, fixture.bindingID, current, count)
	if err != nil {
		t.Fatal(err)
	}
	type object struct{ id, name string }
	objects := make([]object, 0, count)
	for rows.Next() {
		var row object
		if err := rows.Scan(&row.id, &row.name); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != count {
		t.Fatalf("seed materialization objects=%d want=%d", len(objects), count)
	}
	result := make([]Materialization, 0, count)
	for _, object := range objects {
		assetID, err := ensureSourceAsset(ctx, tx, object.id, fixture.bindingID, fixture.bindingID, fixture.connectorID, fixture.libraryID)
		if err != nil {
			t.Fatal(err)
		}
		var id string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(map[string]string{"materialization_id": id})
		if err != nil {
			t.Fatal(err)
		}
		job, err := fixture.sources.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: "source.materialize", Payload: payload, MaxAttempts: 5})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_materializations(materialization_id,source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,source_name)
  VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,'v1',1,'image/jpeg',$7)`, id, object.id, assetID, fixture.libraryID, fixture.targetUserID, job.Job.ID, object.name); err != nil {
			t.Fatal(err)
		}
		result = append(result, Materialization{ID: id, JobID: job.Job.ID})
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return result
}

func assertSelectionActivationIntentImmutable(t *testing.T, ctx context.Context, pool *pgxpool.Pool, workID string) {
	t.Helper()
	for _, assignment := range []string{
		"work_id=gen_random_uuid()", "source_binding_id=gen_random_uuid()", "policy_id=gen_random_uuid()", "previous_policy_id=gen_random_uuid()",
		"expected_selection_generation=expected_selection_generation+1", "expected_authority_revision=expected_authority_revision+1",
		"actor_user_id=gen_random_uuid()", "actor_session_id=gen_random_uuid()", "request_id=request_id||'-changed'", "created_at=created_at+interval '1 second'",
	} {
		_, err := pool.Exec(ctx, `UPDATE carlina.source_selection_activation_work SET `+assignment+` WHERE work_id=$1::uuid`, workID)
		var databaseError *pgconn.PgError
		if !errors.As(err, &databaseError) || databaseError.Code != "55000" {
			t.Fatalf("intent mutation %s error=%v", assignment, err)
		}
	}
}

// Exercise the exact row-lock protocols without analysis/provider payloads.
// Analysis publication retains membership SHARE before binding SHARE, while
// credential replacement obtains connector UPDATE before credential UPDATE.
func assertSelectionActivationAuthorityLocks(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture createGrantBindingLockFixture) {
	t.Helper()
	t.Run("activation permits analysis permission witnesses", func(t *testing.T) {
		analysis, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer analysis.Rollback(ctx) //nolint:errcheck
		if _, err := analysis.Exec(ctx, `SELECT user_id FROM carlina.library_memberships WHERE library_id=$1::uuid AND user_id=$2::uuid FOR SHARE`, fixture.libraryID, fixture.targetUserID); err != nil {
			t.Fatal(err)
		}
		activation, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer activation.Rollback(ctx) //nolint:errcheck
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := fixture.sources.lockProcessingSelection(bounded, activation, fixture.session, fixture.bindingID)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			_ = analysis.Rollback(ctx)
			cancel()
			<-done
			t.Fatal("activation permission locks conflict with analysis membership SHARE")
		}
		// The helper retains binding UPDATE until its caller commits, so an
		// analysis binding SHARE finishes immediately after that release.
		queryDone := make(chan error, 1)
		go func() {
			_, err := analysis.Exec(bounded, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR SHARE`, fixture.bindingID)
			queryDone <- err
		}()
		if err := activation.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-queryDone; err != nil {
			t.Fatal(err)
		}
		if err := analysis.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("activation leaves credential free while waiting for connector", func(t *testing.T) {
		replacement, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer replacement.Rollback(ctx) //nolint:errcheck
		if _, err := replacement.Exec(ctx, `SELECT connector_account_id FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid FOR UPDATE`, fixture.connectorID); err != nil {
			t.Fatal(err)
		}
		activation, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer activation.Rollback(ctx) //nolint:errcheck
		var pid int32
		if err := activation.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := fixture.sources.lockProcessingSelection(bounded, activation, fixture.session, fixture.bindingID)
			done <- err
		}()
		// Observe the real connector wait rather than relying on scheduler timing.
		blocked := false
		for attempt := 0; attempt < 100; attempt++ {
			if err := pool.QueryRow(ctx, `SELECT COALESCE(wait_event_type='Lock',FALSE) FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&blocked); err != nil {
				_ = replacement.Rollback(ctx)
				cancel()
				<-done
				t.Fatal(err)
			}
			if blocked {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !blocked {
			_ = replacement.Rollback(ctx)
			cancel()
			<-done
			t.Fatal("activation did not reach the connector lock barrier")
		}
		// A helper that takes credential SHARE before connector SHARE makes this
		// fail with lock_not_available and reproduces the former lock cycle.
		_, credentialErr := replacement.Exec(ctx, `SELECT credential_id FROM carlina.connector_credentials WHERE connector_account_id=$1::uuid AND secret_kind='app_password' AND state='active' ORDER BY credential_id LIMIT 1 FOR UPDATE NOWAIT`, fixture.connectorID)
		if err := replacement.Rollback(ctx); err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
		helperErr := <-done
		if credentialErr != nil {
			t.Fatalf("credential held before connector authority: %v", credentialErr)
		}
		if helperErr != nil {
			t.Fatalf("activation helper after replacement release: %v", helperErr)
		}
	})
}
