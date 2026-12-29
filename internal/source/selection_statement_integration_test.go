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
	result, err := coordinator.ActivateSelectionPolicy(ctx, session, bindingID, policyID, "source-selection-late-page-fault", nil)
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
		`SELECT row_to_json(row)::text FROM carlina.jobs row WHERE $1::uuid IS NOT NULL ORDER BY job_id`,
		`SELECT row_to_json(row)::text FROM carlina.audit_events row WHERE $1::uuid IS NOT NULL ORDER BY event_id`,
	}
	before := make([]string, len(queries))
	for index, query := range queries {
		witness, err := rowWitness(ctx, pool, query, bindingID)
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
		witness, err := rowWitness(ctx, pool, query, bindingID)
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

// rowWitness changes with everything that a query returns.
func rowWitness(ctx context.Context, pool *pgxpool.Pool, query string, arguments ...any) (witness string, err error) {
	err = pool.QueryRow(ctx, `SELECT md5(COALESCE(string_agg(line, E'\n'), '')) FROM (`+query+`) AS lines(line)`, arguments...).Scan(&witness)
	return witness, err
}
