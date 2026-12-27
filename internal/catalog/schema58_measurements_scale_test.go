//go:build integration && scale

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A measurement is deliberately an on-demand exact-run aggregate, so this
// limit is much looser than Schema 57's shard-only status read.  It protects
// against the prior unbounded history plan without turning ordinary CI noise
// into an architecture decision.
const schema58MeasurementsTimeCeilingMS = 60000.0

// PostgreSQL defaults work_mem to 4 MiB in the disposable acceptance image.
// This explicit, admission-limited owner/manager report is allowed to spill
// its bounded 140k exact-run evidence, but root counters keep that trade-off
// finite rather than silently admitting an unbounded history sort.  PostgreSQL
// reports these counters in 8 KiB blocks (256 MiB per direction here).
const schema58MeasurementsRootTempBlocksCeiling = 32768.0
const schema58MeasurementsExactRunVisitCeiling = 145000.0

// TestSchema58DerivativePreparationMeasurementsPlan140k explains the exact
// production query against 140k causal operations plus an equally large,
// unrelated derivative history.  The fixture uses replica mode only for bulk
// immutable history in a fresh disposable database; no application path can
// manufacture it or bypass its guards.
func TestSchema58DerivativePreparationMeasurementsPlan140k(t *testing.T) {
	if os.Getenv("CARLINA_SCHEMA58_SCALE") != "1" {
		t.Skip("CARLINA_SCHEMA58_SCALE=1 is required for the schema58 140k plan gate")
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
	if _, err = pool.Exec(ctx, `UPDATE carlina.asset_revisions SET state='ready' WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = testsupport.EnsureSchema54Runtime(ctx, pool, "schema58-scale"); err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err = testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, libraryID, policyID); err != nil {
		t.Fatal(err)
	}
	var sessionID, csrf string
	if err = pool.QueryRow(ctx, `SELECT session_id::text,csrf_hash FROM carlina.sessions WHERE user_id=$1::uuid AND revoked_at IS NULL ORDER BY created_at DESC LIMIT 1`, userID).Scan(&sessionID, &csrf); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = policyRepository.Activate(ctx, derivativepolicy.Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema58-scale-policy"}, derivativepolicy.ActivationInput{LibraryID: libraryID, ExpectedGeneration: 1, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended}, IdempotencyKey: "schema58-scale-policy"}); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "schema58-scale-preparation"}
	if _, err = repository.StartDerivativePreparation(ctx, actor, libraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema58-scale-preparation"}); err != nil {
		t.Fatal(err)
	}

	var runID, historyRunID, bindingID, policyDigest, variantID, historyVariantID, storeID string
	var bindingGeneration int64
	if err = pool.QueryRow(ctx, `
		SELECT run.run_id::text,binding.binding_id::text,binding.generation,binding.policy_definition_digest,
		       library.original_store_id::text
		FROM carlina.library_derivative_preparation_states state
		JOIN carlina.library_derivative_preparation_runs run ON run.run_id=state.latest_run_id AND run.library_id=state.library_id
		JOIN carlina.library_derivative_policy_bindings binding ON binding.binding_id=run.derivative_policy_binding_id AND binding.library_id=run.library_id AND binding.generation=run.derivative_policy_binding_generation
		JOIN carlina.libraries library ON library.library_id=state.library_id
		WHERE state.library_id=$1::uuid`, libraryID).Scan(&runID, &bindingID, &bindingGeneration, &policyDigest, &storeID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT variant_id::text FROM carlina.derivative_variants WHERE policy_id=$1::uuid ORDER BY variant_id LIMIT 1`, policyID).Scan(&variantID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT variant_id::text FROM carlina.derivative_variants WHERE policy_id=$1::uuid ORDER BY variant_id OFFSET 1 LIMIT 1`, policyID).Scan(&historyVariantID); err != nil {
		t.Fatal("schema58 scale history requires a second automatic variant: ", err)
	}
	if err = pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&historyRunID); err != nil {
		t.Fatal(err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TEMP TABLE schema58_measurements_scale_ids ON COMMIT DROP AS
		 SELECT row_number() OVER (ORDER BY revision.created_at,revision.revision_id)-1 AS ordinal,
		        revision.revision_id,revision.asset_id,revision.blob_id,blob.store_id,revision.sha256,
		        revision.byte_length,revision.source_width,revision.source_height,revision.width,revision.height,
		        revision.orientation,asset.focal_revision,asset.source_attachment_generation,
		        gen_random_uuid() AS operation_id,gen_random_uuid() AS job_id,
		        gen_random_uuid() AS history_operation_id,gen_random_uuid() AS history_job_id
		 FROM carlina.asset_revisions revision
		 JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		 JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		 WHERE revision.library_id='` + libraryID + `'::uuid AND revision.state='ready'
		 ORDER BY revision.created_at,revision.revision_id LIMIT 140000`,
		`INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type)
		 VALUES('` + libraryID + `'::uuid,'` + storeID + `'::uuid,'derivative','schema58/scale/shared-output.jpg',repeat('f',64),1024,'image/jpeg')`,
		`INSERT INTO carlina.jobs(job_id,queue,kind,payload,state,priority,max_attempts,attempt_count,created_at,finished_at)
		 SELECT job_id,'media','media.derivative_operation',jsonb_build_object('operation_id',operation_id::text),'succeeded',0,5,1,clock_timestamp()-interval '2 seconds',clock_timestamp()
		 FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.jobs(job_id,queue,kind,payload,state,priority,max_attempts,attempt_count,created_at,finished_at)
		 SELECT history_job_id,'media','media.derivative_operation',jsonb_build_object('operation_id',history_operation_id::text),'succeeded',0,5,1,clock_timestamp()-interval '2 seconds',clock_timestamp()
		 FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.derivative_operations(operation_id,revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,memory_mib,target_count,job_id,derivative_policy_binding_id,derivative_policy_binding_generation)
		 SELECT operation_id,revision_id,asset_id,'` + libraryID + `'::uuid,'` + policyID + `'::uuid,2,'` + policyDigest + `',repeat('a',64),'libvips-v1',focal_revision,blob_id,sha256,1,512,1,job_id,'` + bindingID + `'::uuid,` + fmt.Sprint(bindingGeneration) + ` FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.derivative_operations(operation_id,revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,memory_mib,target_count,job_id,derivative_policy_binding_id,derivative_policy_binding_generation)
			 SELECT history_operation_id,revision_id,asset_id,'` + libraryID + `'::uuid,'` + policyID + `'::uuid,2,'` + policyDigest + `',repeat('c',64),'libvips-v1',focal_revision,blob_id,sha256,1,512,1,history_job_id,'` + bindingID + `'::uuid,` + fmt.Sprint(bindingGeneration) + ` FROM schema58_measurements_scale_ids`,
		// Give unrelated operations a complete, FK-valid prior preparation run.
		// Replica mode is restricted to this disposable history corpus: normal
		// application paths cannot manufacture sealed work or terminal attempts.
		`INSERT INTO carlina.library_derivative_preparation_runs(run_id,library_id,state,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_id,derivative_policy_definition_digest,runtime_activation_generation,runtime_profile_id,runtime_profile_version,runtime_profile_digest,runtime_validation_id,runtime_capability_digest,plan_digest,schedule_cursor_ordinal,freeze_closed_at,examined_count,frozen_count,processed_count,scheduled_count,run_revision,root_job_id,current_job_id,created_by_user_id,created_by_session_id,created_by_csrf_hash,request_id,completed_at,updated_at)
			 SELECT '` + historyRunID + `'::uuid,library_id,'completed',derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_id,derivative_policy_definition_digest,runtime_activation_generation,runtime_profile_id,runtime_profile_version,runtime_profile_digest,runtime_validation_id,runtime_capability_digest,repeat('c',64),139999,clock_timestamp(),140000,140000,140000,140000,1,root_job_id,current_job_id,created_by_user_id,created_by_session_id,created_by_csrf_hash,'schema58-scale-history',clock_timestamp(),clock_timestamp()
			 FROM carlina.library_derivative_preparation_runs WHERE run_id='` + runID + `'::uuid`,
		`INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
		 SELECT ids.revision_id,ids.asset_id,'` + libraryID + `'::uuid,'` + variantID + `'::uuid,1,ids.focal_revision,ids.operation_id,0,'browsing',output.blob_id,1,1,'schema58','schema58-v1',repeat('b',64),clock_timestamp(),'` + bindingID + `'::uuid,` + fmt.Sprint(bindingGeneration) + ` FROM schema58_measurements_scale_ids ids CROSS JOIN (SELECT blob_id FROM carlina.blobs WHERE library_id='` + libraryID + `'::uuid AND purpose='derivative' LIMIT 1) output`,
		`INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
		 SELECT ids.revision_id,ids.asset_id,'` + libraryID + `'::uuid,'` + historyVariantID + `'::uuid,1,ids.focal_revision,ids.history_operation_id,0,'browsing',output.blob_id,1,1,'schema58-history','schema58-history-v1',repeat('c',64),clock_timestamp(),'` + bindingID + `'::uuid,` + fmt.Sprint(bindingGeneration) + ` FROM schema58_measurements_scale_ids ids CROSS JOIN (SELECT blob_id FROM carlina.blobs WHERE library_id='` + libraryID + `'::uuid AND purpose='derivative' LIMIT 1) output`,
		`INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token,status,started_at,last_heartbeat_at,finished_at)
			 SELECT job.job_id,1,'schema58-scale',gen_random_uuid(),'succeeded',job.created_at+interval '1 second',job.created_at+interval '1 second',job.created_at+interval '2 seconds'
			 FROM carlina.jobs job JOIN schema58_measurements_scale_ids ids ON ids.job_id=job.job_id`,
		`INSERT INTO carlina.job_attempts(job_id,attempt_number,worker_id,lease_token,status,started_at,last_heartbeat_at,finished_at)
			 SELECT job.job_id,1,'schema58-scale-history',gen_random_uuid(),'succeeded',job.created_at+interval '1 second',job.created_at+interval '1 second',job.created_at+interval '2 seconds'
			 FROM carlina.jobs job JOIN schema58_measurements_scale_ids ids ON ids.history_job_id=job.job_id`,
		`INSERT INTO carlina.library_derivative_preparation_work_items(run_id,ordinal,library_id,asset_id,revision_id,source_blob_id,source_store_id,source_sha256,source_attachment_generation,source_byte_length,source_width,source_height,width,height,orientation,focal_revision,plan_digest,classification,operation_id)
		 SELECT '` + runID + `'::uuid,ordinal,'` + libraryID + `'::uuid,asset_id,revision_id,blob_id,store_id,sha256,source_attachment_generation,byte_length,source_width,source_height,width,height,orientation,focal_revision,repeat('a',64),'scheduled',operation_id FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.library_derivative_preparation_work_item_variants(run_id,work_ordinal,variant_ordinal,variant_id,priority,service_level)
			 SELECT '` + runID + `'::uuid,ordinal,0,'` + variantID + `'::uuid,0,'browsing' FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.library_derivative_preparation_work_items(run_id,ordinal,library_id,asset_id,revision_id,source_blob_id,source_store_id,source_sha256,source_attachment_generation,source_byte_length,source_width,source_height,width,height,orientation,focal_revision,plan_digest,classification,operation_id)
			 SELECT '` + historyRunID + `'::uuid,ordinal,'` + libraryID + `'::uuid,asset_id,revision_id,blob_id,store_id,sha256,source_attachment_generation,byte_length,source_width,source_height,width,height,orientation,focal_revision,repeat('c',64),'scheduled',history_operation_id FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.library_derivative_preparation_work_item_variants(run_id,work_ordinal,variant_ordinal,variant_id,priority,service_level)
			 SELECT '` + historyRunID + `'::uuid,ordinal,0,'` + historyVariantID + `'::uuid,0,'browsing' FROM schema58_measurements_scale_ids`,
		`UPDATE carlina.library_derivative_preparation_runs SET state='completed',freeze_closed_at=clock_timestamp(),completed_at=clock_timestamp(),examined_count=140000,frozen_count=140000,processed_count=140000,scheduled_count=140000,schedule_cursor_ordinal=139999,updated_at=clock_timestamp() WHERE run_id='` + runID + `'::uuid`,
		`UPDATE carlina.library_derivative_preparation_states SET current_run_id=NULL,latest_run_id='` + runID + `'::uuid WHERE library_id='` + libraryID + `'::uuid`,
		`INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id,generation) VALUES('` + libraryID + `'::uuid,0) ON CONFLICT(library_id) DO UPDATE SET generation=0`,
		`INSERT INTO carlina.library_derivative_preparation_execution_states(run_id,library_id,observed_visibility_generation,state,cursor_ordinal) VALUES('` + runID + `'::uuid,'` + libraryID + `'::uuid,0,'clean',139999)`,
		`INSERT INTO carlina.library_derivative_preparation_execution_states(run_id,library_id,observed_visibility_generation,state,cursor_ordinal) VALUES('` + historyRunID + `'::uuid,'` + libraryID + `'::uuid,0,'clean',139999)`,
		`INSERT INTO carlina.library_derivative_preparation_execution_items(run_id,ordinal,library_id,operation_id,bucket,visibility_generation) SELECT '` + runID + `'::uuid,ordinal,'` + libraryID + `'::uuid,operation_id,'completed',0 FROM schema58_measurements_scale_ids`,
		`INSERT INTO carlina.library_derivative_preparation_execution_items(run_id,ordinal,library_id,operation_id,bucket,visibility_generation) SELECT '` + historyRunID + `'::uuid,ordinal,'` + libraryID + `'::uuid,history_operation_id,'completed',0 FROM schema58_measurements_scale_ids`,
	} {
		if _, err = tx.Exec(ctx, statement); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
	}
	for _, table := range []string{"library_derivative_preparation_work_items", "library_derivative_preparation_work_item_variants", "library_derivative_preparation_execution_items", "derivative_operations", "derivatives", "jobs", "job_attempts", "blobs"} {
		if _, err = tx.Exec(ctx, "ANALYZE carlina."+table); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Provisioning the 280k-row fixture is allowed its larger deadline above;
	// the actual user-triggered aggregate and plan proof are not. This catches a
	// catastrophic planner regression promptly while retaining the 60s contract.
	measurementCtx, cancelMeasurements := context.WithTimeout(ctx, 75*time.Second)
	defer cancelMeasurements()
	measurements, err := repository.DerivativePreparationMeasurements(measurementCtx, actor, libraryID)
	if err != nil {
		t.Fatal(err)
	}
	if measurements.State != "observed" || measurements.CompletedOperations != 140000 || measurements.FailedOperations != 0 || measurements.QueueWait == nil || measurements.WorkerElapsed == nil {
		t.Fatalf("schema58 140k measurements=%+v, want complete observed aggregate", measurements)
	}

	explainTx, err := pool.Begin(measurementCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer explainTx.Rollback(ctx) //nolint:errcheck
	if _, err = explainTx.Exec(measurementCtx, `PREPARE schema58_measurements_plan(uuid) AS `+derivativePreparationMeasurementsSQL); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err = explainTx.QueryRow(measurementCtx, fmt.Sprintf("EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE schema58_measurements_plan('%s'::uuid)", libraryID)).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var documents []map[string]any
	if err = json.Unmarshal(raw, &documents); err != nil || len(documents) != 1 {
		t.Fatalf("decode schema58 plan: %v", err)
	}
	evidence := inspectSchema58MeasurementsPlan(documents[0])
	t.Logf("schema58 140k measurements: execution_ms=%.3f planning_ms=%.3f work_visits=%.0f execution_visits=%.0f operation_visits=%.0f job_visits=%.0f member_visits=%.0f variant_visits=%.0f attempt_visits=%.0f subplans=%d evidence_nested_loops=%d full_history_seq_scans=%d root_temp_read=%.0f root_temp_written=%.0f", evidence.executionMS, evidence.planningMS, evidence.workRows, evidence.executionRows, evidence.operationRows, evidence.jobRows, evidence.memberRows, evidence.variantRows, evidence.attemptRows, evidence.subplans, evidence.largeEvidenceNestedLoops, evidence.fullHistorySeqScans, evidence.rootTempRead, evidence.rootTempWritten)
	if evidence.subplans != 0 || evidence.largeEvidenceNestedLoops != 0 || evidence.fullHistorySeqScans != 0 {
		t.Fatalf("schema58 measurement plan has correlated or nested large evidence aggregation: %+v", evidence)
	}
	if evidence.rootTempRead > schema58MeasurementsRootTempBlocksCeiling || evidence.rootTempWritten > schema58MeasurementsRootTempBlocksCeiling {
		t.Fatalf("schema58 measurement spill exceeds the bounded 4MiB-work_mem allowance: %+v", evidence)
	}
	for relation, visits := range map[string]float64{
		"work": evidence.workRows, "execution": evidence.executionRows,
		"operation": evidence.operationRows, "job": evidence.jobRows,
		"member": evidence.memberRows, "variant": evidence.variantRows,
		"attempt": evidence.attemptRows,
	} {
		if visits > schema58MeasurementsExactRunVisitCeiling {
			t.Fatalf("schema58 measurement traversed %s %.0f times, above the exact-run ceiling %.0f: %+v", relation, visits, schema58MeasurementsExactRunVisitCeiling, evidence)
		}
	}
	if evidence.executionMS > schema58MeasurementsTimeCeilingMS {
		t.Fatalf("schema58 measurements exceeded %.0fms: %+v", schema58MeasurementsTimeCeilingMS, evidence)
	}
}

type schema58MeasurementsPlanEvidence struct {
	executionMS, planningMS                                 float64
	workRows, executionRows, operationRows, jobRows         float64
	memberRows, variantRows, attemptRows                    float64
	rootTempRead, rootTempWritten                           float64
	subplans, largeEvidenceNestedLoops, fullHistorySeqScans int
}

func inspectSchema58MeasurementsPlan(document map[string]any) schema58MeasurementsPlanEvidence {
	evidence := schema58MeasurementsPlanEvidence{}
	evidence.executionMS, _ = document["Execution Time"].(float64)
	evidence.planningMS, _ = document["Planning Time"].(float64)
	if root, ok := document["Plan"].(map[string]any); ok {
		evidence.rootTempRead, _ = root["Temp Read Blocks"].(float64)
		evidence.rootTempWritten, _ = root["Temp Written Blocks"].(float64)
	}
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if nodeType, _ := node["Node Type"].(string); nodeType == "Nested Loop" && schema58EvidenceCTEs(node) == 2 {
			evidence.largeEvidenceNestedLoops++
		}
		nodeType, _ := node["Node Type"].(string)
		name, _ := node["Relation Name"].(string)
		rows, _ := node["Actual Rows"].(float64)
		removed, _ := node["Rows Removed by Filter"].(float64)
		loops, _ := node["Actual Loops"].(float64)
		// PostgreSQL omits filtered rows from Actual Rows. Count both values so a
		// 280k history scan that returns the 140k exact run cannot pass the
		// exact-run ceiling below.
		visits := (rows + removed) * loops
		if nodeType == "Seq Scan" && schema58MeasurementFullHistoryRelation(name) {
			evidence.fullHistorySeqScans++
		}
		switch name {
		case "library_derivative_preparation_work_items":
			evidence.workRows += visits
		case "library_derivative_preparation_execution_items":
			evidence.executionRows += visits
		case "derivative_operations":
			evidence.operationRows += visits
		case "jobs":
			evidence.jobRows += visits
		case "derivatives":
			evidence.memberRows += visits
		case "library_derivative_preparation_work_item_variants":
			evidence.variantRows += visits
		case "job_attempts":
			evidence.attemptRows += visits
		}
		if parent, _ := node["Parent Relationship"].(string); parent == "SubPlan" {
			evidence.subplans++
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if typed, ok := child.(map[string]any); ok {
					walk(typed)
				}
			}
		}
	}
	if plan, ok := document["Plan"].(map[string]any); ok {
		walk(plan)
	}
	return evidence
}

// schema58MeasurementFullHistoryRelation names the ledger relations whose
// exact-run branches must never fall back to global derivative/job history.
// The visit ceilings catch filtered scans quantitatively; this explicit shape
// guard makes the index dependency equally deliberate.
func schema58MeasurementFullHistoryRelation(name string) bool {
	switch name {
	case "library_derivative_preparation_work_items", "library_derivative_preparation_work_item_variants",
		"library_derivative_preparation_execution_items", "derivative_operations", "jobs", "derivatives", "job_attempts":
		return true
	default:
		return false
	}
}

// schema58EvidenceCTEs deliberately inspects only the direct join inputs.
// Both evidence branches are explicit materialized CTEs; if PostgreSQL ever
// chooses a nested-loop join between them, the 140k scale gate must fail even
// when a small fixture makes that choice look harmless.
func schema58EvidenceCTEs(node map[string]any) int {
	seen := map[string]bool{}
	children, _ := node["Plans"].([]any)
	for _, child := range children {
		typed, ok := child.(map[string]any)
		if !ok {
			continue
		}
		if nodeType, _ := typed["Node Type"].(string); nodeType == "CTE Scan" {
			if name, _ := typed["CTE Name"].(string); name == "member_evidence" || name == "attempt_evidence" {
				seen[name] = true
			}
		}
	}
	return len(seen)
}
