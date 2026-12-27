//go:build integration

package source

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func assertSelectionDecisionStatementFence(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	coordinator *Coordinator, session identity.Session, bindingID, preparationID, libraryID string, initialGeneration int64,
) {
	t.Helper()
	policy, err := coordinator.CreateSelectionPolicy(ctx, session, bindingID,
		CreateSelectionPolicyInput{Definition: SelectionDefinition{
			Name: "Statement fence fixture", DefaultAction: SelectionExclude, CaseMode: SelectionCaseSensitive,
			Rules: []SelectionRule{{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/statement-fence-unused"}},
		}}, "source-selection-statement-fence")
	if err != nil || !policy.Created {
		t.Fatalf("create statement fence policy: created=%t error=%v", policy.Created, err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	var epochBefore int64
	if err := tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, libraryID).Scan(&epochBefore); err != nil {
		t.Fatal(err)
	}
	// Source-stage generations still advance, while schema 97 excludes this
	// uncaptured fixture from derivative-cohort invalidation.
	var captured bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM carlina.library_derivative_preparation_states latest
		JOIN carlina.library_derivative_preparation_work_items work ON work.run_id=latest.latest_run_id
		WHERE latest.library_id=$1::uuid)`, libraryID).Scan(&captured); err != nil || captured {
		t.Fatalf("source-only fixture has captured derivative work=%t: %v", captured, err)
	}
	for index, action := range []string{"exclude", "include"} {
		result, err := tx.Exec(ctx, `UPDATE carlina.source_selection_decisions decision SET action=$2
   FROM carlina.source_bindings binding WHERE decision.source_binding_id=$1::uuid
   AND binding.source_binding_id=decision.source_binding_id AND decision.policy_id=binding.active_policy_id`, bindingID, action)
		if err != nil || result.RowsAffected() < 2 {
			t.Fatalf("bulk selection update affected %d rows: %v", result.RowsAffected(), err)
		}
		var generation int64
		want := initialGeneration + int64(index) + 1
		if err := tx.QueryRow(ctx, `SELECT dirty_generation FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, preparationID).Scan(&generation); err != nil || generation != want {
			t.Fatalf("selection statement generation=%d want=%d error=%v", generation, want, err)
		}
	}
	// Seed one new-policy decision, then exercise a single UPSERT containing
	// both a real action UPDATE and INSERTs. Each event invalidates once.
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_selection_decisions
		(source_object_id,policy_id,source_binding_id,normalized_path,action)
		SELECT source_object_id,$2::uuid,source_binding_id,normalized_path,'include'
		FROM carlina.source_selection_decisions WHERE source_binding_id=$1::uuid
		AND policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid)
		ORDER BY source_object_id LIMIT 1`, bindingID, policy.Policy.ID); err != nil {
		t.Fatal(err)
	}
	if command, err := tx.Exec(ctx, `INSERT INTO carlina.source_selection_decisions
		(source_object_id,policy_id,source_binding_id,normalized_path,action)
		SELECT source_object_id,$2::uuid,source_binding_id,normalized_path,'exclude'
		FROM carlina.source_selection_decisions WHERE source_binding_id=$1::uuid
		AND policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid)
		ON CONFLICT(source_object_id,policy_id) DO UPDATE SET action=EXCLUDED.action`, bindingID, policy.Policy.ID); err != nil || command.RowsAffected() < 2 {
		t.Fatalf("mixed selection UPSERT affected=%d error=%v", command.RowsAffected(), err)
	}
	var mixedGeneration int64
	if err := tx.QueryRow(ctx, `SELECT dirty_generation FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, preparationID).Scan(&mixedGeneration); err != nil || mixedGeneration != initialGeneration+5 {
		t.Fatalf("mixed selection generation=%d want=%d error=%v", mixedGeneration, initialGeneration+5, err)
	}
	if command, err := tx.Exec(ctx, `DELETE FROM carlina.source_selection_decisions WHERE source_binding_id=$1::uuid AND policy_id=$2::uuid`, bindingID, policy.Policy.ID); err != nil || command.RowsAffected() < 2 {
		t.Fatalf("bulk selection delete affected=%d error=%v", command.RowsAffected(), err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action=action,evaluated_at=clock_timestamp() WHERE source_binding_id=$1::uuid`, bindingID); err != nil {
		t.Fatal(err)
	}
	var generation, epochAfter int64
	if err := tx.QueryRow(ctx, `SELECT dirty_generation FROM carlina.source_preparation_stage_projections WHERE preparation_id=$1::uuid`, preparationID).Scan(&generation); err != nil || generation != initialGeneration+6 {
		t.Fatalf("no-op selection generation=%d want=%d error=%v", generation, initialGeneration+6, err)
	}
	if err := tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, libraryID).Scan(&epochAfter); err != nil || epochAfter != epochBefore {
		t.Fatalf("uncaptured selection derivative epoch=%d want=%d error=%v", epochAfter, epochBefore, err)
	}
}

// An actual second-page database failure rolls back that batch while preserving
// the durable first-page cursor and old active policy. This runs only in the fresh source
// integration target; its fault trigger never enters application migrations.
func assertSelectionActivationLatePageRollback(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	coordinator *Coordinator, session identity.Session, bindingID, policyID string,
) {
	t.Helper()
	if !uuidPattern.MatchString(policyID) {
		t.Fatal("invalid synthetic fault policy")
	}
	statement := fmt.Sprintf(`CREATE FUNCTION carlina.source_selection_page_test_fault() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  IF EXISTS(SELECT 1 FROM selection_fault_new WHERE policy_id='%s'::uuid)
   AND (SELECT count(*) FROM carlina.source_selection_decisions WHERE policy_id='%s'::uuid)>500 THEN
   RAISE EXCEPTION 'synthetic selection page fault' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
 END; $$`, policyID, policyID)
	if _, err := pool.Exec(ctx, statement); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanup, `DROP TRIGGER IF EXISTS zz_source_selection_page_fault ON carlina.source_selection_decisions; DROP FUNCTION carlina.source_selection_page_test_fault()`); err != nil {
			t.Error("remove synthetic selection fault:", err)
		}
	}()
	if _, err := pool.Exec(ctx, `CREATE TRIGGER zz_source_selection_page_fault AFTER INSERT ON carlina.source_selection_decisions REFERENCING NEW TABLE AS selection_fault_new FOR EACH STATEMENT EXECUTE FUNCTION carlina.source_selection_page_test_fault()`); err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.ActivateSelectionPolicy(ctx, session, bindingID, policyID, "source-selection-late-page-fault")
	if err != nil || result.Activation == nil || result.Activated {
		t.Fatalf("enqueue late-page activation: %+v error=%v", result, err)
	}
	lease, payload := claimSelectionActivationJob(t, ctx, pool, result.Activation.ID)
	first, err := coordinator.ProcessSelectionActivationBatch(ctx, lease, payload)
	if err != nil || first.ChecksCompleted != 500 || first.State != "running" {
		t.Fatalf("first page=%+v error=%v", first, err)
	}
	lease, payload = claimSelectionActivationJob(t, ctx, pool, result.Activation.ID)
	queries := []string{
		`SELECT row_to_json(row)::text FROM carlina.source_selection_activation_work row WHERE source_binding_id=$1::uuid ORDER BY work_id`,
		`SELECT row_to_json(row)::text FROM carlina.source_bindings row WHERE source_binding_id=$1::uuid`,
		`SELECT row_to_json(row)::text FROM carlina.source_grants row WHERE source_grant_id=$1::uuid`,
		`SELECT row_to_json(row)::text FROM carlina.source_selection_decisions row WHERE source_binding_id=$1::uuid ORDER BY source_object_id,policy_id`,
		`SELECT row_to_json(row)::text FROM carlina.source_selection_activations row WHERE source_binding_id=$1::uuid ORDER BY activation_id`,
		`SELECT row_to_json(row)::text FROM carlina.source_scans row WHERE source_binding_id=$1::uuid ORDER BY scan_id`,
		`SELECT row_to_json(row)::text FROM carlina.source_preparations row WHERE source_binding_id=$1::uuid ORDER BY preparation_id`,
		`SELECT row_to_json(row)::text FROM carlina.source_preparation_stage_projections row WHERE preparation_id IN (SELECT preparation_id FROM carlina.source_preparations WHERE source_binding_id=$1::uuid) ORDER BY preparation_id`,
		`SELECT row_to_json(row)::text FROM carlina.library_derivative_preparation_execution_visibility_epochs row WHERE library_id=(SELECT library_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid)`,
		`SELECT row_to_json(row)::text FROM carlina.jobs row WHERE $1::uuid IS NOT NULL ORDER BY job_id`,
		`SELECT row_to_json(row)::text FROM carlina.audit_events row WHERE $1::uuid IS NOT NULL ORDER BY event_id`,
	}
	before := make([]denseWitness, len(queries))
	for index, query := range queries {
		witness, err := denseRowWitness(ctx, pool, query, bindingID)
		if err != nil {
			t.Fatal(err)
		}
		before[index] = witness
	}
	_, err = coordinator.ProcessSelectionActivationBatch(ctx, lease, payload)
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) || databaseError.Code != "23514" || databaseError.Message != "synthetic selection page fault" {
		t.Fatalf("late-page fault=%v", err)
	}
	for index, query := range queries {
		witness, err := denseRowWitness(ctx, pool, query, bindingID)
		if err != nil {
			t.Fatal(err)
		}
		if witness != before[index] {
			t.Fatalf("late activation rollback changed row witness %d", index)
		}
	}
	current, err := coordinator.GetSelection(ctx, session, bindingID)
	if err != nil || current.ActivePolicy.ID == policyID {
		t.Fatalf("failed page changed active policy: %+v error=%v", current, err)
	}
	if _, err := coordinator.FailSelectionActivation(ctx, lease, jobs.Failure{Code: "source.selection_activation_test_fault", Retryable: false}); err != nil {
		t.Fatal(err)
	}

}
