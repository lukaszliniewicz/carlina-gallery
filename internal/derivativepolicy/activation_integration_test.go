//go:build integration

package derivativepolicy

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestLibraryDerivativePolicyActivationPinsRuntimePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 10, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fx := newStatusIntegrationFixture(t, ctx, pool, "activation-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if _, err = pool.Exec(ctx, `UPDATE carlina.users SET system_role='admin' WHERE user_id=$1::uuid`, fx.owner.UserID); err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := fx.owner
	actor.RequestID = "derivative-policy-activation"
	var runtimeGeneration int64
	if err = pool.QueryRow(ctx, `SELECT media_runtime_activation_generation FROM carlina.installation WHERE singleton`).Scan(&runtimeGeneration); err != nil {
		t.Fatal(err)
	}
	if runtimeGeneration == 0 {
		if _, err = repository.Activate(ctx, actor, ActivationInput{LibraryID: fx.currentLibrary, ExpectedGeneration: 1, Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "activate-inactive"}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("inactive Activate error = %v, want unavailable", err)
		}
	}
	var before int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_policy_bindings WHERE library_id=$1::uuid`, fx.currentLibrary).Scan(&before); err != nil || before != 1 {
		t.Fatalf("inactive binding count = %d, %v", before, err)
	}

	runtime, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	runtimeActor := mediaruntime.Actor{UserID: actor.UserID, SessionID: actor.SessionID, RequestID: actor.RequestID}
	profile, err := runtime.StageProfile(ctx, runtimeActor, mediaruntime.ProfileInput{MediaStackIdentity: "policy54.integration", Limits: mediaruntime.Limits{
		MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes, MaximumSourcePixels: mediaruntime.DefaultMaximumSourcePixels,
		MaximumSourceDimension: mediaruntime.DefaultMaximumSourceDimension, MaximumDerivativeBytes: mediaruntime.DefaultMaximumDerivativeBytes,
		MaximumDecodeBytes: mediaruntime.DefaultMaximumDecodeBytes, MaximumActiveMediaJobs: mediaruntime.DefaultMaximumActiveMediaJobs, MaximumNativeThreadsPerJob: mediaruntime.DefaultMaximumNativeThreadsPerJob,
	}})
	if err != nil {
		t.Fatal(err)
	}
	facts := mediaruntime.CapabilityFacts{ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true, AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true}
	validation, err := runtime.RecordValidation(ctx, runtimeActor, mediaruntime.ValidationInput{ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity, Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: facts})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runtime.Activate(ctx, runtimeActor, mediaruntime.ActivateInput{ExpectedGeneration: runtimeGeneration, ProfileID: profile.ProfileID, ValidationID: validation.ValidationID, Reason: "policy activation test"}); err != nil {
		t.Fatal(err)
	}

	input := ActivationInput{LibraryID: fx.currentLibrary, ExpectedGeneration: 1, Selection: Selection{Mode: SelectionRecommended}, IdempotencyKey: "activate-runtime"}
	status, err := repository.Activate(ctx, actor, input)
	if err != nil || status.State != StateActive || status.Generation != 2 || status.Selection == nil {
		t.Fatalf("Activate = %#v, %v", status, err)
	}
	replayed, err := repository.Activate(ctx, actor, input)
	if err != nil || replayed.State != StateActive || replayed.Generation != 2 {
		t.Fatalf("Activate replay = %#v, %v", replayed, err)
	}
	if _, err = repository.Activate(ctx, actor, ActivationInput{LibraryID: fx.currentLibrary, ExpectedGeneration: 2, Selection: Selection{Mode: SelectionAdvanced, PreferredFormat: FormatAVIF, JPEGCompatibility: JPEGCatalogue, FallbackFormats: []OutputFormat{FormatJPEG}, Quality: QualityBalanced}, IdempotencyKey: input.IdempotencyKey}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent replay = %v, want replay conflict", err)
	}
	var bindings, audits int
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.library_derivative_policy_bindings WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='derivative_policy.activated')`, fx.currentLibrary).Scan(&bindings, &audits); err != nil || bindings != 2 || audits != 1 {
		t.Fatalf("activation facts = bindings %d audits %d err %v", bindings, audits, err)
	}
	operationJob := insertScopedDerivativeOperation(t, ctx, pool, fx.currentLibrary, "scope-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err = insertUnscopedDerivativeOperation(ctx, pool, fx.currentLibrary, "unscoped-"+strconv.FormatInt(time.Now().UnixNano(), 36)); err == nil {
		t.Fatal("unscoped automatic derivative operation was accepted")
	}
	if _, err = runtime.Activate(ctx, runtimeActor, mediaruntime.ActivateInput{ExpectedGeneration: runtimeGeneration + 1, ProfileID: profile.ProfileID, ValidationID: validation.ValidationID, Reason: "runtime changed"}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET state='succeeded',finished_at=clock_timestamp() WHERE job_id=$1::uuid`, operationJob); err == nil {
		t.Fatal("stale scoped derivative operation completed after runtime change")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.jobs SET state='dead',finished_at=clock_timestamp() WHERE job_id=$1::uuid`, operationJob); err != nil {
		t.Fatalf("stale scoped derivative operation could not be safely terminated: %v", err)
	}
	pending, err := repository.Status(ctx, actor, fx.currentLibrary)
	if err != nil || pending.State != StatePendingActivation || pending.Generation != 2 {
		t.Fatalf("status after runtime change = %#v, %v", pending, err)
	}
}

func insertScopedDerivativeOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, suffix string) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var bindingID, policyID, digest, storeID, blobID, assetID, revisionID, variantID, jobID, inspectionJobID, operationID string
	var generation int64
	var policyVersion int
	if err := tx.QueryRow(ctx, `SELECT binding.binding_id::text,binding.generation,binding.policy_id::text,binding.policy_definition_digest,policy.version FROM carlina.library_derivative_policy_executable_current binding JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id WHERE binding.library_id=$1::uuid`, libraryID).Scan(&bindingID, &generation, &policyID, &digest, &policyVersion); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,$4,1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "policy54/"+suffix, strings.Repeat("a", 64)).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('media','media.inspect','{}','queued',1,5) RETURNING job_id::text`).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'scope.jpg','image/jpeg',1,$4,'ready',1,1,1,1,1,'test-v1',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, strings.Repeat("a", 64), inspectionJobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT variant_id::text FROM carlina.derivative_variants WHERE policy_id=$1::uuid ORDER BY variant_id LIMIT 1`, policyID).Scan(&variantID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('media','media.derivative_operation','{}','queued',1,5) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_operations(operation_id,revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,memory_mib,target_count,job_id,derivative_policy_binding_id,derivative_policy_binding_generation) VALUES(gen_random_uuid(),$1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,'libvips-v1',1,$8::uuid,$9,1,512,1,$10::uuid,$11::uuid,$12) RETURNING operation_id::text`, revisionID, assetID, libraryID, policyID, policyVersion, digest, strings.Repeat("b", 64), blobID, strings.Repeat("a", 64), jobID, bindingID, generation).Scan(&operationID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,operation_id,ordinal,service_level,derivative_policy_binding_id,derivative_policy_binding_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,1,1,$5::uuid,0,'browsing',$6::uuid,$7) RETURNING derivative_id::text`, revisionID, assetID, libraryID, variantID, operationID, bindingID, generation).Scan(new(string)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return jobID
}

func insertUnscopedDerivativeOperation(ctx context.Context, pool *pgxpool.Pool, libraryID, suffix string) error {
	var policyID, digest, storeID, blobID, assetID, revisionID, jobID, inspectionJobID string
	var policyVersion int
	if err := pool.QueryRow(ctx, `SELECT binding.policy_id::text,binding.policy_definition_digest,policy.version FROM carlina.library_derivative_policy_current binding JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id WHERE binding.library_id=$1::uuid`, libraryID).Scan(&policyID, &digest, &policyVersion); err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,$4,1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "policy54/"+suffix, strings.Repeat("c", 64)).Scan(&blobID); err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('media','media.inspect','{}','queued',1,5) RETURNING job_id::text`).Scan(&inspectionJobID); err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'unscoped.jpg','image/jpeg',1,$4,'ready',1,1,1,1,1,'test-v1',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, strings.Repeat("c", 64), inspectionJobID).Scan(&revisionID); err != nil {
		return err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts) VALUES('media','media.derivative_operation','{}','queued',1,5) RETURNING job_id::text`).Scan(&jobID); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `INSERT INTO carlina.derivative_operations(revision_id,asset_id,library_id,policy_id,policy_version,policy_definition_digest,plan_digest,render_contract,source_focal_revision,source_blob_id,source_sha256,generation,memory_mib,target_count,job_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,'libvips-v1',1,$8::uuid,$9,1,512,1,$10::uuid)`, revisionID, assetID, libraryID, policyID, policyVersion, digest, strings.Repeat("d", 64), blobID, strings.Repeat("c", 64), jobID)
	return err
}
