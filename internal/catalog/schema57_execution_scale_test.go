//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The repaired shard-only Status read is expected to remain comfortably below this
// deliberately generous CI ceiling on the 140k linked corpus.  It catches a
// regression back to the previous ~30s execution while allowing ordinary
// shared-runner variance.
const schema57ExecutionTimeCeilingMS = 15000.0

// TestDerivativePreparationExecutionStatusPlan140k is opt-in because its
// corpus is intentionally large and belongs in a separate disposable DB.
// It prepares the exact production shard projection and explains the exact
// O(1) Status SQL; it never copies or simplifies that query.
func TestDerivativePreparationExecutionStatusPlan140k(t *testing.T) {
	if os.Getenv("CARLINA_SCHEMA57_SCALE") != "1" {
		t.Skip("CARLINA_SCHEMA57_SCALE=1 is required for the schema57 140k plan gate")
	}
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, MinConnections: 1, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	libraryID, userID := seedCaptureCorrectionScale(t, ctx, pool)
	// The generic scale corpus supplies exactly 140k current revisions.  This
	// explicit scale-history fixture uses replica mode only for bulk immutable
	// history rows; all IDs and scalar witnesses still come from that real
	// catalog.  No product path can use this bypass.
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready' WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := testsupport.EnsureSchema54Runtime(ctx, pool, "schema57-scale"); err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, libraryID, policyID); err != nil {
		t.Fatal(err)
	}
	var sessionID, csrf string
	if err := pool.QueryRow(ctx, `SELECT session_id::text,csrf_hash FROM carlina.sessions WHERE user_id=$1::uuid AND revoked_at IS NULL ORDER BY created_at DESC LIMIT 1`, userID).Scan(&sessionID, &csrf); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema57-scale-policy"}, derivativepolicy.ActivationInput{LibraryID: libraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema57-scale-policy"}); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema57-scale-preparation"}
	if _, err := repository.StartDerivativePreparation(ctx, actor, libraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema57-scale-preparation"}); err != nil {
		t.Fatal(err)
	}
	var runID, bindingID, policyDigest, variantID, historyVariantID string
	var bindingGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT state.latest_run_id::text, binding.binding_id::text, binding.generation,
		       binding.policy_definition_digest
		FROM carlina.library_derivative_preparation_states state
		JOIN carlina.library_derivative_policy_executable_current executable ON executable.library_id=state.library_id
		JOIN carlina.library_derivative_policy_bindings binding ON binding.binding_id=executable.binding_id AND binding.library_id=executable.library_id AND binding.generation=executable.generation
		WHERE state.library_id=$1::uuid`, libraryID).Scan(&runID, &bindingID, &bindingGeneration, &policyDigest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT variant_id::text FROM carlina.derivative_variants WHERE policy_id=$1::uuid ORDER BY variant_id LIMIT 1`, policyID).Scan(&variantID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT variant_id::text FROM carlina.derivative_variants WHERE policy_id=$1::uuid ORDER BY variant_id OFFSET 1 LIMIT 1`, policyID).Scan(&historyVariantID); err != nil {
		t.Fatal("scale history fixture requires a second automatic variant: ", err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		transaction.Rollback(ctx)
		t.Fatal("scale-history replica fixture requires privileged disposable database: ", err)
	}
	if _, err := transaction.Exec(ctx, `
		CREATE TEMP TABLE schema57_execution_scale_ids ON COMMIT DROP AS
		SELECT row_number() OVER (ORDER BY revision.created_at,revision.revision_id)-1 AS ordinal,
		       revision.revision_id,revision.asset_id,revision.blob_id,
		       blob.store_id,revision.sha256,revision.byte_length,revision.source_width,
		       revision.source_height,revision.width,revision.height,revision.orientation,
		       asset.focal_revision,asset.source_attachment_generation,
		       gen_random_uuid() AS operation_id,gen_random_uuid() AS job_id,
		       gen_random_uuid() AS history_operation_id,gen_random_uuid() AS history_job_id
		FROM carlina.asset_revisions revision
		JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		WHERE revision.library_id=$1::uuid AND revision.state='ready'
		ORDER BY revision.created_at,revision.revision_id
		LIMIT 140000`, libraryID); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	var fixtureRows int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM schema57_execution_scale_ids`).Scan(&fixtureRows); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if fixtureRows != 140000 {
		transaction.Rollback(ctx)
		t.Fatalf("schema57 scale-history fixture rows=%d, want 140000", fixtureRows)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs(job_id,queue,kind,payload,state,priority,max_attempts,attempt_count,finished_at)
		SELECT job_id,'media','media.derivative_operation',jsonb_build_object('operation_id',operation_id::text),'succeeded',0,5,1,clock_timestamp()
		FROM schema57_execution_scale_ids`); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	// Keep a substantial unrelated derivative history in the same library.
	// These rows deliberately use a second automatic variant and a distinct
	// plan/operation identity, so the exact 140k linked operation keys must be
	// looked up through the operation-key index rather than scanning history.
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.jobs(job_id,queue,kind,payload,state,priority,max_attempts,attempt_count,finished_at)
		SELECT history_job_id,'media','media.derivative_operation',jsonb_build_object('operation_id',history_operation_id::text),'succeeded',0,5,1,clock_timestamp()
		FROM schema57_execution_scale_ids`); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivative_operations(
			operation_id,revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,
			plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,
			memory_mib,target_count,job_id,derivative_policy_binding_id,derivative_policy_binding_generation)
		SELECT ids.operation_id,ids.revision_id,ids.asset_id,$1::uuid,$2::uuid,2,$3,repeat('a',64),
			'libvips-v1',ids.focal_revision,ids.blob_id,ids.sha256,1,512,1,ids.job_id,$4::uuid,$5
		FROM schema57_execution_scale_ids ids`, libraryID, policyID, policyDigest, bindingID, bindingGeneration); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivative_operations(
			operation_id,revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,
			plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,
			memory_mib,target_count,job_id,derivative_policy_binding_id,derivative_policy_binding_generation)
		SELECT ids.history_operation_id,ids.revision_id,ids.asset_id,$1::uuid,$2::uuid,2,$3,repeat('c',64),
			'libvips-v1',ids.focal_revision,ids.blob_id,ids.sha256,1,512,1,ids.history_job_id,$4::uuid,$5
		FROM schema57_execution_scale_ids ids`, libraryID, policyID, policyDigest, bindingID, bindingGeneration); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivatives(
			revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,
			service_level,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,
			completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
		SELECT ids.revision_id,ids.asset_id,$1::uuid,$2::uuid,1,ids.focal_revision,ids.operation_id,0,
			'browsing',ids.blob_id,1,1,'schema57','schema57-v1',repeat('b',64),clock_timestamp(),$3::uuid,$4
		FROM schema57_execution_scale_ids ids`, libraryID, variantID, bindingID, bindingGeneration); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivatives(
			revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,
			service_level,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,
			completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
		SELECT ids.revision_id,ids.asset_id,$1::uuid,$2::uuid,1,ids.focal_revision,ids.history_operation_id,0,
			'browsing',ids.blob_id,1,1,'schema57-history','schema57-history-v1',repeat('c',64),clock_timestamp(),$3::uuid,$4
		FROM schema57_execution_scale_ids ids`, libraryID, historyVariantID, bindingID, bindingGeneration); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	var unrelatedHistoryRows int
	if err := transaction.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.derivatives member
		JOIN schema57_execution_scale_ids ids ON ids.history_operation_id=member.operation_id`).Scan(&unrelatedHistoryRows); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if unrelatedHistoryRows != 140000 {
		transaction.Rollback(ctx)
		t.Fatalf("schema57 unrelated derivative history rows=%d, want 140000", unrelatedHistoryRows)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_derivative_preparation_work_items(
			run_id,ordinal,library_id,asset_id,revision_id,source_blob_id,source_store_id,source_sha256,
			source_attachment_generation,source_byte_length,source_width,source_height,width,height,orientation,
			focal_revision,plan_digest,classification,operation_id)
		SELECT $1::uuid,ids.ordinal,$2::uuid,ids.asset_id,ids.revision_id,ids.blob_id,ids.store_id,ids.sha256,
			ids.source_attachment_generation,ids.byte_length,ids.source_width,ids.source_height,ids.width,ids.height,
			ids.orientation,ids.focal_revision,repeat('a',64),'scheduled',ids.operation_id
		FROM schema57_execution_scale_ids ids`, runID, libraryID); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.library_derivative_preparation_runs
		SET state='completed',freeze_closed_at=clock_timestamp(),completed_at=clock_timestamp(),
			examined_count=140000,frozen_count=140000,processed_count=140000,scheduled_count=140000,
			schedule_cursor_ordinal=139999,updated_at=clock_timestamp()
		WHERE run_id=$1::uuid`, runID); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL,latest_run_id=$2::uuid WHERE library_id=$1::uuid`, libraryID, runID); err != nil {
		transaction.Rollback(ctx)
		t.Fatal(err)
	}
	for _, table := range []string{"library_derivative_preparation_work_items", "derivative_operations", "derivatives", "jobs"} {
		if _, err := transaction.Exec(ctx, "ANALYZE carlina."+table); err != nil {
			transaction.Rollback(ctx)
			t.Fatal(err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// The bulk rows above are an explicit scale-history fixture. Seed only the
	// private projection under replica mode, then use the real projector for a
	// full 140k epoch replay; ordinary product paths cannot manufacture these
	// rows or bypass the lease proof.
	projectionTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projectionTx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		projectionTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := projectionTx.Exec(ctx, `
		INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id,generation)
		VALUES($1::uuid,0) ON CONFLICT(library_id) DO UPDATE SET generation=0`, libraryID); err != nil {
		projectionTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := projectionTx.Exec(ctx, `
		INSERT INTO carlina.library_derivative_preparation_execution_states(run_id,library_id,observed_visibility_generation,state,cursor_ordinal)
		VALUES($1::uuid,$2::uuid,0,'clean',139999)
		ON CONFLICT(run_id) DO UPDATE SET observed_visibility_generation=0,state='clean',cursor_ordinal=139999,projection_job_id=NULL,projection_lease_token=NULL`, runID, libraryID); err != nil {
		projectionTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := projectionTx.Exec(ctx, `
		INSERT INTO carlina.library_derivative_preparation_execution_shards(run_id,shard)
		SELECT $1::uuid,series::smallint FROM generate_series(0,63) series ON CONFLICT DO NOTHING`, runID); err != nil {
		projectionTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := projectionTx.Exec(ctx, `
		INSERT INTO carlina.library_derivative_preparation_execution_items(run_id,ordinal,library_id,operation_id,bucket,visibility_generation)
		SELECT work.run_id,work.ordinal,work.library_id,work.operation_id,'completed',0
		FROM carlina.library_derivative_preparation_work_items work
		WHERE work.run_id=$1::uuid AND work.classification='scheduled'`, runID); err != nil {
		projectionTx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := projectionTx.Exec(ctx, `
		UPDATE carlina.library_derivative_preparation_execution_shards shard
		SET completed_count=counts.items
		FROM (SELECT mod(abs(hashtextextended(operation_id::text,0)),64)::smallint AS shard,count(*) AS items
		      FROM carlina.library_derivative_preparation_execution_items
		      WHERE run_id=$1::uuid GROUP BY 1) counts
		WHERE shard.run_id=$1::uuid AND shard.shard=counts.shard`, runID); err != nil {
		projectionTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := projectionTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var projectionItems int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_execution_items WHERE run_id=$1::uuid`, runID).Scan(&projectionItems); err != nil {
		t.Fatal(err)
	}
	if projectionItems != 140000 {
		t.Fatalf("scale projection items=%d, want 140000", projectionItems)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	var queuedProjectionJobs int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE queue='media' AND kind=$1 AND state='queued' AND payload->>'run_id'=$2`, DerivativePreparationExecutionProjectionJobKind, runID).Scan(&queuedProjectionJobs); err != nil {
		t.Fatal(err)
	}
	if queuedProjectionJobs != 1 {
		t.Fatalf("140k invalidation queued %d projection jobs, want exactly one", queuedProjectionJobs)
	}
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	var projectionState string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid`, runID).Scan(&projectionState); err != nil {
		t.Fatal(err)
	}
	if projectionState != "clean" {
		t.Fatalf("140k projector state=%q, want clean", projectionState)
	}
	status, err := repository.DerivativePreparationStatus(ctx, actor, libraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" || status.Run.Execution.Superseded != 140000 {
		t.Fatalf("140k projector aggregate=%+v, want clean/all 140000 superseded", status)
	}
	if total := status.Run.Execution.Queued + status.Run.Execution.Running + status.Run.Execution.Partial + status.Run.Execution.Completed + status.Run.Execution.Failed + status.Run.Execution.Superseded; total != 140000 {
		t.Fatalf("140k projector buckets total=%d, want scheduled 140000", total)
	}
	// Explain only the exact O(1) Status query. The old activity CTE is
	// deliberately not accepted: it traverses work, operations, members,
	// source authority and unrelated derivative history.
	var executableSQL strings.Builder
	for _, line := range strings.Split(derivativePreparationExecutionSQL, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			executableSQL.WriteString(line)
			executableSQL.WriteByte('\n')
		}
	}
	upper := strings.ToUpper(executableSQL.String())
	for _, forbidden := range []string{"OFFSET", "SUBPLAN", "WORK_ITEMS", "DERIVATIVE_OPERATIONS", "DERIVATIVES", "SOURCE_ASSETS", "SOURCE_BINDINGS", "SOURCE_OBJECTS", "ASSET_REVISIONS", "BLOBS", "SORT", "TEMP"} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("schema57 execution SQL contains forbidden %s", forbidden)
		}
	}
	explainTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer explainTx.Rollback(ctx) //nolint:errcheck
	if _, err := explainTx.Exec(ctx, `PREPARE schema57_execution_status_plan(uuid) AS `+derivativePreparationExecutionSQL); err != nil {
		t.Fatal(err)
	}
	explain := fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE schema57_execution_status_plan('%s'::uuid)", libraryID)
	var raw []byte
	if err := explainTx.QueryRow(ctx, explain).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []map[string]any
	if err := json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode schema57 execution plan: %v", err)
	}
	evidence := inspectSchema57ExecutionPlan(documents[0])
	t.Logf("schema57 140k Status projection: execution_ms=%.3f planning_ms=%.3f rows=%.0f shard_rows=%.0f work_rows=%.0f operation_rows=%.0f member_rows=%.0f sorts=%d temp_read=%.0f temp_written=%.0f subplans=%d seq_scans=%d", evidence.executionMS, evidence.planningMS, evidence.rootRows, evidence.shardRows, evidence.workRows, evidence.operationRows, evidence.memberRows, evidence.sortNodes, evidence.tempRead, evidence.tempWritten, evidence.subplans, evidence.seqScans)
	if evidence.shardRows > 64 || evidence.workRows != 0 || evidence.operationRows != 0 || evidence.memberRows != 0 {
		t.Fatalf("schema57 Status plan traversed non-projection activity: %+v", evidence)
	}
	if evidence.sortNodes != 0 || evidence.tempRead != 0 || evidence.tempWritten != 0 || evidence.subplans != 0 {
		t.Fatalf("schema57 Status aggregate is not bounded/set-based: %+v", evidence)
	}
	if evidence.executionMS > schema57ExecutionTimeCeilingMS {
		t.Fatalf("schema57 execution exceeded %.0fms ceiling: %+v", schema57ExecutionTimeCeilingMS, evidence)
	}
}

type schema57ExecutionPlanEvidence struct {
	executionMS           float64
	planningMS            float64
	rootRows              float64
	shardRows             float64
	workRows              float64
	operationRows         float64
	memberRows            float64
	jobRows               float64
	indexNodes            int
	indexNames            []string
	derivativesSeqScans   int
	operationKeyIndexUses int
	tempRead              float64
	tempWritten           float64
	sortNodes             int
	subplans              int
	seqScans              int
}

func inspectSchema57ExecutionPlan(document map[string]any) schema57ExecutionPlanEvidence {
	evidence := schema57ExecutionPlanEvidence{
		executionMS: numberFromPlan(document["Execution Time"]),
		planningMS:  numberFromPlan(document["Planning Time"]),
	}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if evidence.rootRows == 0 {
			evidence.rootRows = numberFromPlan(node["Actual Rows"])
		}
		nodeType, _ := node["Node Type"].(string)
		relation, _ := node["Relation Name"].(string)
		actualRows := numberFromPlan(node["Actual Rows"])
		actualLoops := numberFromPlan(node["Actual Loops"])
		if actualLoops < 1 {
			actualLoops = 1
		}
		// EXPLAIN reports rows per loop.  Nested-loop activity therefore
		// needs rows*loops to prove that all 140k linked work/operation/job
		// rows were traversed rather than only the final loop's page.
		traversedRows := actualRows * actualLoops
		switch relation {
		case "library_derivative_preparation_execution_shards":
			evidence.shardRows += traversedRows
		case "library_derivative_preparation_work_items":
			evidence.workRows += traversedRows
		case "derivative_operations":
			evidence.operationRows += traversedRows
		case "derivatives":
			evidence.memberRows += traversedRows
		case "jobs":
			evidence.jobRows += traversedRows
		}
		if indexName, ok := node["Index Name"].(string); ok && indexName != "" {
			evidence.indexNodes++
			evidence.indexNames = append(evidence.indexNames, indexName)
			if relation == "derivatives" && indexName == "derivatives_operation_execution_activity" {
				evidence.operationKeyIndexUses++
			}
		}
		lower := strings.ToLower(nodeType)
		if relation == "derivatives" && strings.Contains(lower, "seq scan") {
			evidence.derivativesSeqScans++
		}
		if strings.Contains(lower, "sort") {
			evidence.sortNodes++
		}
		if nodeType == "SubPlan" || strings.Contains(lower, "subplan") {
			evidence.subplans++
		}
		if strings.Contains(lower, "seq scan") {
			evidence.seqScans++
		}
		evidence.tempRead += numberFromPlan(node["Temp Read Blocks"])
		evidence.tempWritten += numberFromPlan(node["Temp Written Blocks"])
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if childMap, ok := child.(map[string]any); ok {
					walk(childMap)
				}
			}
		}
	}
	if plan, ok := document["Plan"].(map[string]any); ok {
		walk(plan)
	}
	return evidence
}
