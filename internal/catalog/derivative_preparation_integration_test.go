//go:build integration

package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestDerivativePreparationManagedFreezeAndSchedulePostgreSQL executes the
// private frontier against a managed row.  In particular it protects the
// outer aliases required by CurrentAssetSourceVisibilitySQL and the schedule
// recheck's nullable source joins; a compile-only migration cannot exercise
// either of those paths.
func TestDerivativePreparationManagedFreezeAndSchedulePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, MinConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := testsupport.Schema54Suffix("derivative-preparation")
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, suffix)
	if err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err = testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "derivative-preparation.acceptance"}
	if _, err = policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{LibraryID: fixture.LibraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "derivative-preparation-policy"}); err != nil {
		t.Fatal(err)
	}
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix)
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET width=6000,height=4000,source_width=6000,source_height=4000 WHERE revision_id=$1::uuid`, asset.RevisionID); err != nil {
		t.Fatal(err)
	}
	definition, err := derivativepolicy.Build(derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	seededFacts, err := automaticDerivativeSourceFacts(InspectionTarget{RevisionID: asset.RevisionID, SourceFormat: imageformat.FormatJPEG, Bytes: 128, SourceWidth: 6000, SourceHeight: 4000, Width: 6000, Height: 4000, Orientation: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = derivativepolicy.Automatic(seededFacts, definition.Policy); err != nil {
		t.Fatalf("seeded automatic plan: %v", err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	controlActor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "derivative-preparation.start"}
	// A newly activated library has no latest preparation run. Both the first
	// status read and its persisted empty head must remain usable before Start.
	for index := 0; index < 2; index++ {
		initial, statusErr := repository.DerivativePreparationStatus(ctx, controlActor, fixture.LibraryID)
		if statusErr != nil {
			t.Fatalf("fresh preparation status read %d: %v", index+1, statusErr)
		}
		if initial.Generation != 0 || initial.Run != nil {
			t.Fatalf("fresh preparation status read %d: generation=%d run=%+v", index+1, initial.Generation, initial.Run)
		}
	}
	if _, err = repository.StartDerivativePreparation(ctx, controlActor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "derivative-preparation-start"}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		job, found, claimErr := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "derivative-preparation-worker")
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if !found {
			break
		}
		if _, processErr := repository.ProcessDerivativePreparation(ctx, job); processErr != nil {
			t.Fatal(processErr)
		}
	}
	var runID, state string
	var frozen, processed, scheduled, examined, ineligible int64
	if err = pool.QueryRow(ctx, `SELECT run_id::text,state,examined_count,frozen_count,processed_count,scheduled_count,ineligible_count FROM carlina.library_derivative_preparation_runs WHERE library_id=$1::uuid ORDER BY created_at DESC LIMIT 1`, fixture.LibraryID).Scan(&runID, &state, &examined, &frozen, &processed, &scheduled, &ineligible); err != nil {
		t.Fatal(err)
	}
	if state != "completed" || frozen != 1 || processed != 1 || scheduled != 1 {
		t.Fatalf("preparation run = state=%q examined=%d frozen=%d processed=%d scheduled=%d ineligible=%d", state, examined, frozen, processed, scheduled, ineligible)
	}
	var firstOperation string
	if err = pool.QueryRow(ctx, `SELECT operation_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification='scheduled'`, runID).Scan(&firstOperation); err != nil {
		t.Fatal(err)
	}
	if firstOperation == "" {
		t.Fatal("scheduled preparation work did not retain its exact derivative operation")
	}
	status, err := repository.DerivativePreparationStatus(ctx, controlActor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.Queued != 1 {
		t.Fatalf("preparation execution status = %+v, want one queued linked operation", status)
	}
	// Plan1 remains active after the scheduling-only base facts complete.
	if _, err = repository.CancelDerivativePreparation(ctx, controlActor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "derivative-preparation-cancel-refinement"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.StartDerivativePreparation(ctx, controlActor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 2, IdempotencyKey: "derivative-preparation-second-start"}); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	for index := 0; index < 3; index++ {
		job, found, claimErr := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "derivative-preparation-reuse-worker")
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if !found {
			break
		}
		if _, processErr := repository.ProcessDerivativePreparation(ctx, job); processErr != nil {
			t.Fatal(processErr)
		}
	}
	var reusedOperation string
	if err = pool.QueryRow(ctx, `SELECT work.operation_id::text FROM carlina.library_derivative_preparation_runs run JOIN carlina.library_derivative_preparation_work_items work ON work.run_id=run.run_id WHERE run.library_id=$1::uuid AND run.run_id<>$2::uuid AND work.classification='scheduled' ORDER BY run.created_at DESC LIMIT 1`, fixture.LibraryID, runID).Scan(&reusedOperation); err != nil {
		t.Fatal(err)
	}
	if reusedOperation != firstOperation {
		t.Fatal("preparation retry did not retain the exact reusable derivative operation")
	}
	operationJob, found, claimErr := jobRepository.ClaimKind(ctx, "media", "media.derivative_operation", "derivative-preparation-finalizing-worker")
	if claimErr != nil || !found {
		t.Fatalf("claim linked derivative operation = job=%+v found=%t err=%v", operationJob, found, claimErr)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.derivatives SET blob_id=(SELECT source_blob_id FROM carlina.derivative_operations WHERE operation_id=$1::uuid),output_width=1,output_height=1,encoder='test',encoder_version='1',color_profile_sha256=repeat('0',64),completed_at=clock_timestamp() WHERE operation_id=$1::uuid`, firstOperation); err != nil {
		t.Fatal(err)
	}
	status, err = repository.DerivativePreparationStatus(ctx, controlActor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.Partial != 1 || status.Run.Execution.Completed != 0 {
		t.Fatalf("finalizing execution status = %+v, want one partial linked operation", status)
	}
	// An operation-backed member may only accompany a newly inserted operation
	// in its parent's transaction.  In particular, a later no-op/update cannot
	// refresh xmin and create a route for a stale operation to gain members.
	var unlinkedOperation string
	if err = pool.QueryRow(ctx, `
		WITH new_job AS (
			INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts,idempotency_key)
			VALUES('media','media.derivative_operation','{}'::jsonb,'queued',1,1,'schema57-unlinked-operation-'||gen_random_uuid()::text)
			RETURNING job_id
		)
		INSERT INTO carlina.derivative_operations(
			revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,
			plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,
			generation,memory_mib,target_count,job_id,
			derivative_policy_binding_id,derivative_policy_binding_generation
		)
		SELECT operation.revision_id,operation.asset_id,operation.library_id,operation.policy_id,operation.policy_version,operation.policy_definition_digest,
			operation.plan_digest,operation.render_contract,operation.source_focal_revision,operation.source_blob_id,operation.source_sha256,
			operation.generation+100,operation.memory_mib,operation.target_count,new_job.job_id,
			operation.derivative_policy_binding_id,operation.derivative_policy_binding_generation
		FROM carlina.derivative_operations operation CROSS JOIN new_job
		WHERE operation.operation_id=$1::uuid
		RETURNING operation_id::text`, firstOperation).Scan(&unlinkedOperation); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.derivative_operations SET memory_mib=memory_mib WHERE operation_id=$1::uuid`, unlinkedOperation); err == nil {
		t.Fatal("unlinked automatic derivative operation update unexpectedly committed")
	}
	if _, err = pool.Exec(ctx, `INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,derivative_policy_binding_id,derivative_policy_binding_generation) SELECT revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,$2::uuid,ordinal,service_level,derivative_policy_binding_id,derivative_policy_binding_generation FROM carlina.derivatives WHERE operation_id=$1::uuid LIMIT 1`, firstOperation, unlinkedOperation); err == nil {
		t.Fatal("late member insert for an old unlinked operation unexpectedly committed")
	}
	for name, attempt := range map[string]struct {
		query string
		args  []any
	}{
		"state_head":            {`UPDATE carlina.library_derivative_preparation_states SET latest_run_id=NULL WHERE library_id=$1::uuid`, []any{fixture.LibraryID}},
		"state_delete":          {`DELETE FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, []any{fixture.LibraryID}},
		"run_progress":          {`UPDATE carlina.library_derivative_preparation_runs SET updated_at=clock_timestamp() WHERE run_id=$1::uuid`, []any{runID}},
		"command":               {`INSERT INTO carlina.library_derivative_preparation_commands(library_id,run_id,command,command_sha256,expected_generation,resulting_generation,actor_user_id,actor_session_id,actor_csrf_hash,request_id,idempotency_key) VALUES($1::uuid,$2::uuid,'cancel',repeat('a',64),1,2,$3::uuid,$4::uuid,$5,'forged-command','forged-command')`, []any{fixture.LibraryID, runID, fixture.Actor.UserID, fixture.Actor.SessionID, fixture.Actor.CSRFHash}},
		"job_link":              {`DELETE FROM carlina.library_derivative_preparation_jobs WHERE run_id=$1::uuid`, []any{runID}},
		"classification":        {`UPDATE carlina.library_derivative_preparation_work_items SET classification='stale' WHERE run_id=$1::uuid`, []any{runID}},
		"operation_no_link":     {`UPDATE carlina.library_derivative_preparation_work_items SET operation_id=NULL WHERE run_id=$1::uuid AND classification='scheduled'`, []any{runID}},
		"operation_rewrite":     {`UPDATE carlina.library_derivative_preparation_work_items SET operation_id=operation_id WHERE run_id=$1::uuid AND classification='scheduled'`, []any{runID}},
		"member_generation":     {`UPDATE carlina.derivatives SET generation=generation+1 WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"member_variant":        {`UPDATE carlina.derivatives SET variant_id=gen_random_uuid() WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"member_ordinal":        {`UPDATE carlina.derivatives SET ordinal=ordinal+1 WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"member_delete":         {`DELETE FROM carlina.derivatives WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"member_late_insert":    {`INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,derivative_policy_binding_id,derivative_policy_binding_generation) SELECT revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,derivative_policy_binding_id,derivative_policy_binding_generation FROM carlina.derivatives WHERE operation_id=$1::uuid LIMIT 1`, []any{firstOperation}},
		"operation_mutation":    {`UPDATE carlina.derivative_operations SET memory_mib=memory_mib WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"operation_contract":    {`UPDATE carlina.derivative_operations SET render_contract='not-libvips' WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"operation_memory":      {`UPDATE carlina.derivative_operations SET memory_mib=memory_mib+1 WHERE operation_id=$1::uuid`, []any{firstOperation}},
		"operation_job_payload": {`UPDATE carlina.jobs SET payload='{}'::jsonb WHERE job_id=(SELECT job_id FROM carlina.derivative_operations WHERE operation_id=$1::uuid)`, []any{firstOperation}},
		"operation_job_kind":    {`UPDATE carlina.jobs SET kind='media.other' WHERE job_id=(SELECT job_id FROM carlina.derivative_operations WHERE operation_id=$1::uuid)`, []any{firstOperation}},
		"terminal":              {`UPDATE carlina.library_derivative_preparation_runs SET state='dead',completed_at=clock_timestamp() WHERE run_id=$1::uuid`, []any{runID}},
	} {
		if _, forgedErr := pool.Exec(ctx, attempt.query, attempt.args...); forgedErr == nil {
			t.Fatalf("forged %s direct DML unexpectedly committed", name)
		}
	}
}

// TestDerivativePreparationSourceBackedFreezeAndSchedulePostgreSQL proves
// that both freeze and issuance execute the source-backed authority branch.
// Its companion managed test would not catch accidental nullable-side locks or
// a missing source binding/selection witness.
func TestDerivativePreparationSourceBackedFreezeAndSchedulePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, MinConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := testsupport.Schema54Suffix("derprep-src")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "derivative-preparation-source-store-"+suffix)
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET width=6000,height=4000,source_width=6000,source_height=4000 WHERE revision_id=$1::uuid`, fixture.SourceRevisionID); err != nil {
		t.Fatal(err)
	}
	var sessionID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,repeat('b',64),repeat('a',64),auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, fixture.SourceOwnerID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.SourceOwnerID, SessionID: sessionID, CSRFHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RequestID: "derivative-preparation.source.start"}
	if _, err = repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "derivative-preparation-source-start"}); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		job, found, claimErr := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "derivative-preparation-source-worker")
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if !found {
			break
		}
		if _, processErr := repository.ProcessDerivativePreparation(ctx, job); processErr != nil {
			t.Fatal(processErr)
		}
	}
	var state, binding string
	var frozen, scheduled int64
	if err = pool.QueryRow(ctx, `SELECT r.state,r.frozen_count,r.scheduled_count,w.source_binding_id::text FROM carlina.library_derivative_preparation_runs r JOIN carlina.library_derivative_preparation_work_items w ON w.run_id=r.run_id WHERE r.library_id=$1::uuid AND w.asset_id=$2::uuid`, fixture.LibraryID, fixture.SourceAssetID).Scan(&state, &frozen, &scheduled, &binding); err != nil {
		t.Fatal(err)
	}
	if state != "completed" || frozen < 1 || scheduled < 1 || binding == "" {
		t.Fatalf("source-backed preparation = state=%q frozen=%d scheduled=%d has_binding=%t", state, frozen, scheduled, binding != "")
	}
}
