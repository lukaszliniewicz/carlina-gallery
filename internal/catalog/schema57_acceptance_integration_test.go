//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestCurrentFreshMigrationRetainsSchema57ObjectsAndDoctorPostgreSQL is
// intentionally small and read-only after migration. It proves that a fresh
// database reaches the embedded migration ledger head, retains schema 57's
// operation-link column/index/trigger, and passes the database doctor.
func TestCurrentFreshMigrationRetainsSchema57ObjectsAndDoctorPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	migrations, err := database.LoadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) == 0 {
		t.Fatal("embedded migration ledger is empty")
	}
	expectedHead := migrations[len(migrations)-1].Version
	report := database.Inspect(ctx, pool)
	if !report.Healthy() {
		t.Fatalf("fresh database doctor = %+v", report)
	}
	if report.Schema.CurrentVersion != expectedHead || report.Schema.LatestVersion != expectedHead || len(report.Schema.Pending) != 0 {
		t.Fatalf("fresh migration ledger current=%d latest=%d pending=%d, want head=%d and no pending migrations",
			report.Schema.CurrentVersion, report.Schema.LatestVersion, len(report.Schema.Pending), expectedHead)
	}
	var operationColumn, activityIndex, operationTrigger bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema='carlina' AND table_name='library_derivative_preparation_work_items' AND column_name='operation_id'
		), EXISTS (
			SELECT 1 FROM pg_indexes
			WHERE schemaname='carlina' AND indexname='library_derivative_preparation_work_activity'
		), EXISTS (
			SELECT 1 FROM pg_trigger
			WHERE tgrelid='carlina.library_derivative_preparation_work_items'::regclass
			  AND tgname='library_derivative_preparation_work_operation_valid'
		)`).Scan(&operationColumn, &activityIndex, &operationTrigger); err != nil {
		t.Fatal(err)
	}
	if !operationColumn || !activityIndex || !operationTrigger {
		t.Fatalf("schema57 objects column=%t activity_index=%t operation_trigger=%t", operationColumn, activityIndex, operationTrigger)
	}
}

// TestSchema57OperationLinkReuseAndLegacyDirectAttemptPostgreSQL covers the
// two causal paths introduced by schema 57.  A newly scheduled operation is
// linked once and a later preparation reuses that exact operation.  A legacy
// operation-less attempt for every automatic variant is classified stale and
// never manufactures a causal operation link.
func TestSchema57OperationLinkReuseAndLegacyDirectAttemptPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-operation-link")
	fixture, policyID := newSchema56PolicyFixture(t, ctx, pool, suffix)
	firstAsset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-first")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash,
		RequestID: "schema57.operation-link." + suffix,
	}
	firstRun := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-operation-first."+suffix)
	firstOperation := schema57SingleOperation(t, ctx, pool, firstRun, firstAsset.RevisionID)
	if firstOperation == "" {
		t.Fatal("first scheduled work has no operation link")
	}

	// Explicitly close plan1 admission while retaining the original sealed
	// scheduling/operation evidence asserted by this schema57 test.
	if _, err = repository.CancelDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "schema57-refinement-first-cancel." + suffix}); err != nil {
		t.Fatal(err)
	}
	secondRun := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 2, "schema57-operation-second."+suffix)
	var linked, distinct int
	if err := pool.QueryRow(ctx, `
		SELECT count(*),count(DISTINCT operation_id)
		FROM carlina.library_derivative_preparation_work_items
		WHERE run_id IN ($1::uuid,$2::uuid) AND classification='scheduled'`, firstRun, secondRun).Scan(&linked, &distinct); err != nil {
		t.Fatal(err)
	}
	if linked != 2 || distinct != 1 {
		t.Fatalf("reused operation links = linked=%d distinct=%d, want 2/1", linked, distinct)
	}
	var operationCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE revision_id=$1::uuid`, firstAsset.RevisionID).Scan(&operationCount); err != nil {
		t.Fatal(err)
	}
	if operationCount != 1 {
		t.Fatalf("reused operation count=%d, want exactly one", operationCount)
	}

	legacyAsset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-legacy")
	insertSchema57LegacyDirectAttempts(t, ctx, pool, fixture.LibraryID, policyID, legacyAsset, suffix)
	if _, err = repository.CancelDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 3, IdempotencyKey: "schema57-refinement-second-cancel." + suffix}); err != nil {
		t.Fatal(err)
	}
	legacyRun := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 4, "schema57-operation-legacy."+suffix)
	var classification string
	var operationLinks bool
	var legacyOperations int
	if err := pool.QueryRow(ctx, `
		SELECT w.classification,w.operation_id IS NOT NULL,
		       (SELECT count(*) FROM carlina.derivative_operations operation WHERE operation.revision_id=w.revision_id)
		FROM carlina.library_derivative_preparation_work_items w
		WHERE w.run_id=$1::uuid AND w.asset_id=$2::uuid`, legacyRun, legacyAsset.AssetID).Scan(&classification, &operationLinks, &legacyOperations); err != nil {
		t.Fatal(err)
	}
	if classification != "stale" || operationLinks || legacyOperations != 0 {
		t.Fatalf("legacy direct-attempt path = classification=%q linked=%t operations=%d, want stale/false/0", classification, operationLinks, legacyOperations)
	}
}

// TestSchema57ExecutionAggregateBucketsPostgreSQL exercises every execution
// state that feeds the public aggregate.  The API deliberately folds queued
// and waiting into Queued, and dead/cancelled into Failed; this test still
// stores one real waiting job and one real queued job so that both paths are
// covered rather than inferred from the folded count.
func TestSchema57ExecutionAggregateBucketsPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-execution-buckets")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	for index := 0; index < 7; index++ {
		insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, fmt.Sprintf("%s-%d", suffix, index))
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.execution." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-execution."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	type operationRow struct{ operationID, jobID, assetID string }
	rows, err := pool.Query(ctx, `
		SELECT operation.operation_id::text,operation.job_id::text,operation.asset_id::text
		FROM carlina.derivative_operations operation
		JOIN carlina.library_derivative_preparation_work_items work ON work.operation_id=operation.operation_id
		WHERE work.run_id=$1::uuid ORDER BY work.ordinal`, runID)
	if err != nil {
		t.Fatal(err)
	}
	operations := make([]operationRow, 0, 7)
	for rows.Next() {
		var row operationRow
		if err := rows.Scan(&row.operationID, &row.jobID, &row.assetID); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		operations = append(operations, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(operations) != 7 {
		t.Fatalf("scheduled operation count=%d, want 7", len(operations))
	}
	if err := schema57MarkJobWaiting(ctx, pool, operations[0].jobID); err != nil {
		t.Fatal(err)
	}
	if err := schema57MarkJobRunning(ctx, pool, operations[1].jobID); err != nil {
		t.Fatal(err)
	}
	if err := schema57PublishMembers(ctx, pool, operations[2].operationID, false); err != nil {
		t.Fatal(err)
	}
	if err := schema57PublishMembers(ctx, pool, operations[3].operationID, true); err != nil {
		t.Fatal(err)
	}
	if err := schema57MarkJobTerminal(ctx, pool, operations[3].jobID, "succeeded"); err != nil {
		t.Fatal(err)
	}
	if err := schema57MarkJobTerminal(ctx, pool, operations[4].jobID, "dead"); err != nil {
		t.Fatal(err)
	}
	if err := schema57MarkJobTerminal(ctx, pool, operations[5].jobID, "cancelled"); err != nil {
		t.Fatal(err)
	}
	status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" {
		t.Fatalf("hot operation/member transitions did not leave a clean projection: %+v", status)
	}
	if status.Run.Execution.Queued != 2 || status.Run.Execution.Running != 1 || status.Run.Execution.Partial != 1 || status.Run.Execution.Completed != 1 || status.Run.Execution.Failed != 2 || status.Run.Execution.Superseded != 0 {
		t.Fatalf("hot operation/member buckets = %+v, want queued=2 running=1 partial=1 completed=1 failed=2 superseded=0", status.Run.Execution)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, operations[6].assetID); err != nil {
		t.Fatal(err)
	}
	status, err = repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil {
		t.Fatalf("execution aggregate omitted from status: %+v", status)
	}
	if status.Run.Execution.State != "refreshing" {
		t.Fatalf("visibility invalidation did not expose refreshing state: %+v", status.Run.Execution)
	}
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	status, err = repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	execution := status.Run.Execution
	if execution.Queued != 1 || execution.Running != 1 || execution.Partial != 1 || execution.Completed != 1 || execution.Failed != 2 || execution.Superseded != 1 {
		t.Fatalf("execution buckets = %+v, want queued=1 running=1 partial=1 completed=1 failed=2 superseded=1", execution)
	}
	if total := execution.Queued + execution.Running + execution.Partial + execution.Completed + execution.Failed + execution.Superseded; total != status.Run.Progress.Scheduled || total != 7 {
		t.Fatalf("execution buckets do not sum to scheduled: total=%d scheduled=%d progress=%+v", total, status.Run.Progress.Scheduled, status.Run.Progress)
	}
}

// TestSchema57SourceSelectionSupersedesExecutionPostgreSQL proves that an
// otherwise still-visible source-backed asset becomes superseded when its
// binding selection generation advances.  The old frozen witness remains
// private and the aggregate must not report it as queued/completed.
func TestSchema57SourceSelectionSupersedesExecutionPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-source-selection")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "schema57-source-selection-store-"+suffix)
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.derivatives WHERE derivative_id=$1::uuid`, fixture.SourceDerivativeID); err != nil {
		t.Fatal("remove pre-existing source fixture derivative: ", err)
	}
	ensureSchema57SourceSelectionIncluded(t, ctx, pool, fixture)
	tokenHash, csrfHash := schema57SessionHashes(suffix)
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, fixture.SourceOwnerID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{
		UserID: fixture.SourceOwnerID, SessionID: sessionID,
		CSRFHash:  csrfHash,
		RequestID: "schema57.source-selection." + suffix,
	}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-source-selection."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	var sourceOperation, frozenSelectionDigest string
	var frozenSelectionGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT operation_id::text,source_selection_generation,source_selection_digest
		FROM carlina.library_derivative_preparation_work_items
		WHERE run_id=$1::uuid AND asset_id=$2::uuid AND classification='scheduled'`, runID, fixture.SourceAssetID).Scan(&sourceOperation, &frozenSelectionGeneration, &frozenSelectionDigest); err != nil {
		t.Fatal("source-backed scheduled witness: ", err)
	}
	if sourceOperation == "" || frozenSelectionGeneration < 1 || frozenSelectionDigest == "" {
		t.Fatalf("source-backed witness = operation=%q generation=%d digest=%q", sourceOperation, frozenSelectionGeneration, frozenSelectionDigest)
	}
	activateCatalogSourceCacheFencePolicy(t, ctx, pool, fixture, suffix)
	ensureSchema57SourceSelectionIncluded(t, ctx, pool, fixture)
	var currentSelectionGeneration int64
	if err := pool.QueryRow(ctx, `SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, fixture.SourceGrantID).Scan(&currentSelectionGeneration); err != nil {
		t.Fatal(err)
	}
	if currentSelectionGeneration <= frozenSelectionGeneration {
		t.Fatalf("source selection generation did not advance: frozen=%d current=%d", frozenSelectionGeneration, currentSelectionGeneration)
	}
	status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil {
		t.Fatalf("source selection aggregate omitted: %+v", status)
	}
	if status.Run.Execution.State != "refreshing" {
		t.Fatalf("source selection invalidation state=%q, want refreshing before projection replay", status.Run.Execution.State)
	}
	if status.Run.Execution.Queued != 0 || status.Run.Execution.Running != 0 || status.Run.Execution.Partial != 0 || status.Run.Execution.Completed != 0 || status.Run.Execution.Failed != 0 || status.Run.Execution.Superseded != 0 {
		t.Fatalf("refreshing source selection status exposed guessed buckets: %+v", status.Run.Execution)
	}
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	status, err = repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run.Execution.Superseded != 1 {
		t.Fatalf("source selection superseded bucket=%+v, want exactly one source-backed superseded operation", status.Run.Execution)
	}
	if total := status.Run.Execution.Queued + status.Run.Execution.Running + status.Run.Execution.Partial + status.Run.Execution.Completed + status.Run.Execution.Failed + status.Run.Execution.Superseded; total != status.Run.Progress.Scheduled {
		t.Fatalf("source selection aggregate total=%d scheduled=%d", total, status.Run.Progress.Scheduled)
	}
}

// TestSchema57ProjectionBulkInvalidationCoalescesPostgreSQL ensures one
// statement touching many currentness witnesses creates one bounded replay,
// not one queued projection job per row. The epoch is library-scoped, so the
// projector rechecks every frozen item once under that single continuation.
func TestSchema57ProjectionBulkInvalidationCoalescesPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-projection-bulk")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	for index := 0; index < 3; index++ {
		insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, fmt.Sprintf("%s-%d", suffix, index))
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.projection.bulk." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-projection-bulk."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	var beforeEpoch int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&beforeEpoch); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	var afterEpoch int64
	var queuedJobs int
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&afterEpoch); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE kind=$1 AND state='queued' AND payload->>'run_id'=$2`, DerivativePreparationExecutionProjectionJobKind, runID).Scan(&queuedJobs); err != nil {
		t.Fatal(err)
	}
	if afterEpoch != beforeEpoch+1 || queuedJobs != 1 {
		t.Fatalf("bulk invalidation epoch=%d→%d queued_projection_jobs=%d, want one epoch and one job", beforeEpoch, afterEpoch, queuedJobs)
	}
	status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "refreshing" {
		t.Fatalf("bulk invalidation status=%+v, want refreshing", status)
	}
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	status, err = repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" || status.Run.Execution.Superseded != status.Run.Progress.Scheduled {
		t.Fatalf("bulk invalidation projection=%+v, want clean/all superseded", status)
	}
}

// TestSchema57ProjectionVisibilityMutationMatrixPostgreSQL exercises both
// sides of the source-authority invalidation boundary. Every mutation is
// followed by a bounded replay; no clean projection may survive an OLD/NEW,
// INSERT, or DELETE source witness transition.
func TestSchema57ProjectionVisibilityMutationMatrixPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("s57-mutations")
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "schema57-projection-mutations-store-"+suffix)
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.derivatives WHERE derivative_id=$1::uuid`, fixture.SourceDerivativeID); err != nil {
		t.Fatal(err)
	}
	ensureSchema57SourceSelectionIncluded(t, ctx, pool, fixture)
	tokenHash, csrfHash := schema57SessionHashes(suffix)
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, fixture.SourceOwnerID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.SourceOwnerID, SessionID: sessionID, CSRFHash: csrfHash, RequestID: "schema57.projection.mutations." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-projection-mutations."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)

	mutate := func(name, statement string, args ...any) {
		t.Helper()
		var before int64
		if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, statement, args...); err != nil {
			t.Fatalf("%s mutation: %v", name, err)
		}
		var after int64
		var queued int
		if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE kind=$1 AND state='queued' AND payload->>'run_id'=$2`, DerivativePreparationExecutionProjectionJobKind, runID).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if after <= before || queued < 1 {
			t.Fatalf("%s invalidation generation=%d→%d queued_jobs=%d", name, before, after, queued)
		}
		status, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "refreshing" {
			t.Fatalf("%s status=%+v, want refreshing", name, status)
		}
		drainSchema57ExecutionProjection(t, ctx, pool, repository)
		status, err = repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		if status.Run == nil || status.Run.Execution == nil || status.Run.Execution.State != "clean" {
			t.Fatalf("%s post-replay status=%+v, want clean", name, status)
		}
	}

	mutate("membership_update", `UPDATE carlina.library_memberships SET role='contributor' WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID)
	mutate("materialization_update", `UPDATE carlina.source_materializations SET source_etag='"catalog-v2"' WHERE materialization_id=$1::uuid`, fixture.SourceMaterializationID)
	var sourceBlobID string
	if err := pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, fixture.SourceRevisionID).Scan(&sourceBlobID); err != nil {
		t.Fatal(err)
	}
	mutate("blob_purpose_identity", `UPDATE carlina.blobs SET purpose=CASE WHEN purpose='cache' THEN 'original' ELSE 'cache' END WHERE blob_id=$1::uuid`, sourceBlobID)
	// External source identity is immutable provenance, not a
	// CurrentAssetSourceVisibility input. It must not dirty the projection;
	// the neighboring etag observation does participate and is tested below.
	var identityEpoch int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&identityEpoch); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET external_id=external_id||'-v2' WHERE source_object_id=$1::uuid`, fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	var identityAfter int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&identityAfter); err != nil {
		t.Fatal(err)
	}
	if identityAfter != identityEpoch {
		t.Fatalf("non-visibility source identity unexpectedly bumped epoch %d→%d", identityEpoch, identityAfter)
	}
	mutate("source_object_observation", `UPDATE carlina.source_objects SET etag=etag||'-v2' WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	credentialID := fixture.CredentialID
	mutate("credential_update", `UPDATE carlina.connector_credentials SET state='revoked',revoked_at=clock_timestamp(),key_id=NULL,nonce=NULL,ciphertext=NULL,envelope_version=envelope_version+1 WHERE credential_id=$1::uuid`, credentialID)
	mutate("credential_delete", `DELETE FROM carlina.connector_credentials WHERE credential_id=$1::uuid`, credentialID)
	mutate("source_asset_delete", `DELETE FROM carlina.source_assets WHERE source_object_id=$1::uuid`, fixture.SourceObjectID)
	mutate("source_asset_insert", `
		INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id)
		VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)`, fixture.SourceObjectID, fixture.SourceGrantID, fixture.ConnectorAccountID, fixture.LibraryID, fixture.SourceAssetID)
}

func ensureSchema57SourceSelectionIncluded(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_selection_decisions(
			source_object_id,policy_id,source_binding_id,normalized_path,action,winning_rule_ordinal,evaluated_at)
		SELECT object.source_object_id,binding.active_policy_id,binding.source_binding_id,object.path,'include',NULL,clock_timestamp()
		FROM carlina.source_objects object
		JOIN carlina.source_bindings binding ON binding.source_binding_id=$2::uuid AND binding.library_id=$3::uuid
		WHERE object.source_object_id=$1::uuid
		ON CONFLICT(source_object_id,policy_id) DO UPDATE
		SET source_binding_id=EXCLUDED.source_binding_id,normalized_path=EXCLUDED.normalized_path,
			action='include',winning_rule_ordinal=NULL,evaluated_at=clock_timestamp()`, fixture.SourceObjectID, fixture.SourceGrantID, fixture.LibraryID); err != nil {
		t.Fatal("ensure source selection include: ", err)
	}
}

// TestSchema57DirectOperationLinkGuardsPostgreSQL keeps the operation link
// matrix at the SQL boundary.  Missing, rewritten, mismatched identity and
// wrong classification writes must not alter a sealed scheduled witness.
func TestSchema57DirectOperationLinkGuardsPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-operation-guards")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	first := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-first")
	second := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-second")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.operation-guards." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-operation-guards."+suffix)
	var ordinal int64
	var operationID string
	if err := pool.QueryRow(ctx, `SELECT ordinal,operation_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND asset_id=$2::uuid`, runID, first.AssetID).Scan(&ordinal, &operationID); err != nil {
		t.Fatal(err)
	}
	var otherOperation string
	if err := pool.QueryRow(ctx, `SELECT operation_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND asset_id=$2::uuid`, runID, second.AssetID).Scan(&otherOperation); err != nil {
		t.Fatal(err)
	}
	for name, statement := range map[string]string{
		"missing_operation":    `UPDATE carlina.library_derivative_preparation_work_items SET operation_id=NULL WHERE run_id=$1::uuid AND ordinal=$2`,
		"operation_rewrite":    `UPDATE carlina.library_derivative_preparation_work_items SET operation_id=operation_id WHERE run_id=$1::uuid AND ordinal=$2`,
		"mismatched_operation": `UPDATE carlina.library_derivative_preparation_work_items SET operation_id=$3::uuid WHERE run_id=$1::uuid AND ordinal=$2`,
		"wrong_classification": `UPDATE carlina.library_derivative_preparation_work_items SET classification='already_ready' WHERE run_id=$1::uuid AND ordinal=$2`,
		// A linked operation is an immutable causal object.  These direct SQL
		// attempts cover every scalar witness that schema57's deferred link
		// proof binds (the no-op assignments intentionally isolate the
		// immutability guard from FK/check-constraint noise).
		"operation_library":       `UPDATE carlina.derivative_operations SET library_id=library_id WHERE operation_id=$1::uuid`,
		"operation_asset":         `UPDATE carlina.derivative_operations SET asset_id=asset_id WHERE operation_id=$1::uuid`,
		"operation_revision":      `UPDATE carlina.derivative_operations SET revision_id=revision_id WHERE operation_id=$1::uuid`,
		"operation_binding":       `UPDATE carlina.derivative_operations SET derivative_policy_binding_id=derivative_policy_binding_id WHERE operation_id=$1::uuid`,
		"operation_generation":    `UPDATE carlina.derivative_operations SET generation=generation WHERE operation_id=$1::uuid`,
		"operation_policy":        `UPDATE carlina.derivative_operations SET policy_id=policy_id WHERE operation_id=$1::uuid`,
		"operation_policy_digest": `UPDATE carlina.derivative_operations SET policy_definition_digest=policy_definition_digest WHERE operation_id=$1::uuid`,
		"operation_plan_digest":   `UPDATE carlina.derivative_operations SET plan_digest=plan_digest WHERE operation_id=$1::uuid`,
		"operation_focal":         `UPDATE carlina.derivative_operations SET source_focal_revision=source_focal_revision WHERE operation_id=$1::uuid`,
		"operation_blob":          `UPDATE carlina.derivative_operations SET source_blob_id=source_blob_id WHERE operation_id=$1::uuid`,
		"operation_sha":           `UPDATE carlina.derivative_operations SET source_sha256=source_sha256 WHERE operation_id=$1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			args := []any{runID, ordinal}
			if name == "mismatched_operation" {
				args = append(args, otherOperation)
			} else if strings.Contains(statement, "derivative_operations") {
				args = []any{operationID}
			}
			if _, err := pool.Exec(ctx, statement, args...); err == nil {
				t.Fatalf("direct operation-link write unexpectedly committed: %s", name)
			} else if strings.Contains(statement, "derivative_operations") {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "55000" || pgErr.Message != "automatic derivative operation is immutable" {
					t.Fatalf("direct %s error=%v, want SQLSTATE 55000 and immutable-operation message", name, err)
				}
			}
		})
	}
	if operationID == "" {
		t.Fatal("fixture operation link unexpectedly empty")
	}
}

// TestSchema57MissingOperationMemberFailsClosedPostgreSQL covers the member
// side of the causal proof separately from operation identity.  The operation
// row can retain every scalar witness while losing one derivative member;
// schema57 must reject linking that incomplete operation to scheduled work.
func TestSchema57MissingOperationMemberFailsClosedPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-member-proof")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.member-proof." + suffix}
	// Schedule the exact operation first, before it has a preparation link;
	// schema57 permits its member set to be edited only before that causal link.
	operation := scheduleSchema54PlannedOperation(t, ctx, pool, repository, asset)
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.derivatives WHERE operation_id=$1::uuid AND ordinal=(SELECT max(member.ordinal) FROM carlina.derivatives member WHERE member.operation_id=$1::uuid)`, operation.OperationID); err != nil {
		t.Fatal("pre-link operation member deletion: ", err)
	}
	if _, err := repository.StartDerivativePreparation(ctx, actor, fixture.LibraryID, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "schema57-member-open." + suffix}); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := pool.QueryRow(ctx, `SELECT latest_run_id::text FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	root, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema57-member-root")
	if err != nil || !found {
		t.Fatalf("member-proof root claim = job=%+v found=%t err=%v", root, found, err)
	}
	if _, err := repository.ProcessDerivativePreparation(ctx, root); err != nil {
		t.Fatal(err)
	}
	continuation, found, err := jobRepository.ClaimKind(ctx, "media", DerivativePreparationJobKind, "schema57-member-schedule")
	if err != nil || !found {
		t.Fatalf("member-proof schedule claim = job=%+v found=%t err=%v", continuation, found, err)
	}
	t.Cleanup(func() {
		_, _ = repository.FailDerivativePreparation(ctx, continuation, jobs.Failure{Code: "schema57.member.cleanup", Message: "acceptance cleanup", Retryable: false})
	})
	// The frozen work item is the real schema56 witness.  Reproduce the
	// production same-transaction lease and coordinator proof before forging
	// its terminal classification/link transition.  Otherwise schema56's
	// classification guard would reject this statement first and the test
	// would be a false positive for schema57's deferred member proof.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := jobRepository.HeartbeatTx(ctx, tx, continuation.CurrentLease(), json.RawMessage(`{"phase":"derivative_preparation"}`)); err != nil {
		t.Fatal("member-proof heartbeat: ", err)
	}
	if err := markDerivativePreparationCoordinator(ctx, tx, runID, continuation); err != nil {
		t.Fatal("member-proof coordinator marker: ", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_work_items SET classification='scheduled',operation_id=$2::uuid WHERE run_id=$1::uuid AND asset_id=$3::uuid`, runID, operation.OperationID, asset.AssetID); err != nil {
		t.Fatalf("member-proof link update failed before deferred check: %v", err)
	}
	_, err = tx.Exec(ctx, `SET CONSTRAINTS carlina.library_derivative_preparation_work_operation_valid IMMEDIATE`)
	if err == nil {
		t.Fatal("scheduled link with a missing operation member unexpectedly committed")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.Message != "historical derivative preparation scheduled work requires its exact automatic operation" {
		t.Fatalf("missing-member link error=%v, want SQLSTATE 23514 and exact schema57 message", err)
	}
}

// TestSchema57MalformedExecutionStateFailsClosedPostgreSQL proves that an
// impossible succeeded operation is an aggregate error, never a guessed
// public bucket.
func TestSchema57MalformedExecutionStateFailsClosedPostgreSQL(t *testing.T) {
	ctx, pool := openSchema57AcceptanceDatabase(t)
	suffix := testsupport.Schema54Suffix("schema57-malformed")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema57.malformed." + suffix}
	runID := startAndDrainSchema57Run(t, ctx, pool, repository, actor, fixture.LibraryID, 0, "schema57-malformed."+suffix)
	drainSchema57ExecutionProjection(t, ctx, pool, repository)
	var operationID string
	if err := pool.QueryRow(ctx, `
		SELECT operation.operation_id::text
		FROM carlina.derivative_operations operation
		JOIN carlina.library_derivative_preparation_work_items work ON work.operation_id=operation.operation_id
		WHERE work.run_id=$1::uuid AND work.asset_id=$2::uuid`, runID, asset.AssetID).Scan(&operationID); err != nil {
		t.Fatal(err)
	}
	// Direct projection writes require the live projector lease. A no-op write
	// must still fail closed rather than becoming an administrative repair path.
	for name, statement := range map[string]string{
		"shard_update": `UPDATE carlina.library_derivative_preparation_execution_shards SET queued_count=queued_count WHERE run_id=$1::uuid`,
		"item_delete":  `DELETE FROM carlina.library_derivative_preparation_execution_items WHERE run_id=$1::uuid`,
		"state_delete": `DELETE FROM carlina.library_derivative_preparation_execution_states WHERE run_id=$1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, statement, runID); err == nil {
				t.Fatal("direct projection mutation unexpectedly committed")
			} else {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "55000" || pgErr.Message != "historical derivative preparation execution projection requires its live lease" {
					t.Fatalf("direct projection mutation error=%v, want SQLSTATE 55000 and lease-proof message", err)
				}
			}
		})
	}
	// A caller must not be able to forge the internal transaction-local seal
	// with ordinary set_config. This deliberately attempts both markers used
	// by publication and projection continuations.
	for _, setting := range []string{"carlina.derivative_preparation_execution_hot", "carlina.derivative_preparation_execution_enqueue"} {
		t.Run("set_config_"+strings.TrimPrefix(setting, "carlina.derivative_preparation_execution_"), func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if _, err := tx.Exec(ctx, `SELECT set_config($1,'1',true)`, setting); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_shards SET queued_count=queued_count WHERE run_id=$1::uuid`, runID); err == nil {
				t.Fatal("set_config forged projection seal")
			} else {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "55000" || pgErr.Message != "historical derivative preparation execution projection requires its live lease" {
					t.Fatalf("set_config=%s mutation error=%v, want lease-proof rejection", setting, err)
				}
			}
		})
	}
	// Model an impossible historical projection only through an explicit
	// replica-mode fixture; ordinary callers cannot bypass the lease guard.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_execution_shards SET queued_count=queued_count-1 WHERE run_id=$1::uuid AND queued_count>0`, runID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.DerivativePreparationStatus(ctx, actor, fixture.LibraryID); !errors.Is(err, ErrConfigurationConflict) {
		t.Fatalf("malformed execution status error=%v, want ErrConfigurationConflict", err)
	}
}

func openSchema57AcceptanceDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 12, MinConnections: 2, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func startAndDrainSchema57Run(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, actor DerivativePreparationActor, libraryID string, generation int64, key string) string {
	t.Helper()
	if _, err := repository.StartDerivativePreparation(ctx, actor, libraryID, DerivativePreparationInput{ExpectedGeneration: generation, IdempotencyKey: key}); err != nil {
		t.Fatalf("schema57 start generation %d: %v", generation, err)
	}
	var runID string
	if err := pool.QueryRow(ctx, `SELECT latest_run_id::text FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, libraryID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for iteration := 0; iteration < 64; iteration++ {
		var state, jobID string
		if err := pool.QueryRow(ctx, `SELECT state,current_job_id::text FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid`, runID).Scan(&state, &jobID); err != nil {
			t.Fatal(err)
		}
		if state == "completed" || state == "cancelled" || state == "superseded" || state == "dead" {
			return runID
		}
		if jobID == "" {
			t.Fatalf("schema57 run %s has no current coordinator in state %q", runID, state)
		}
		job, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID, "media", DerivativePreparationJobKind,
			"schema57-coordinator", time.Minute)
		if err != nil {
			t.Fatalf("claim schema57 run %s coordinator job id=%s in state %q: %v", runID, jobID, state, err)
		}
		if _, err := repository.ProcessDerivativePreparation(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("schema57 run %s did not reach a terminal state", runID)
	return ""
}

// drainSchema57ExecutionProjection runs the exact bounded media continuation
// until all queued projection pages reach clean. Claiming by kind also drains
// orphaned epoch jobs left by fixtures created before a latest run; the
// production processor safely terminalizes those jobs.
func drainSchema57ExecutionProjection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository) {
	t.Helper()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for iteration := 0; iteration < 2048; iteration++ {
		var jobID string
		err := pool.QueryRow(ctx, `
			SELECT projection.projection_job_id::text
			FROM carlina.library_derivative_preparation_execution_states projection
			JOIN carlina.library_derivative_preparation_states state ON state.latest_run_id=projection.run_id AND state.library_id=projection.library_id
			JOIN carlina.jobs job ON job.job_id=projection.projection_job_id
			WHERE job.queue='media' AND job.kind=$1 AND job.state='queued'
			ORDER BY job.created_at,job.job_id LIMIT 1`, DerivativePreparationExecutionProjectionJobKind).Scan(&jobID)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET priority=32767,available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, jobID); err != nil {
			t.Fatal(err)
		}
		job, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID, "media", DerivativePreparationExecutionProjectionJobKind, "schema57-execution-projector", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ProcessDerivativePreparationExecutionProjection(ctx, job); err != nil {
			t.Fatalf("schema57 execution projection iteration %d: %v", iteration, err)
		}
	}
	t.Fatal("schema57 execution projection did not drain within 2048 pages")
}

func schema57SingleOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID, revisionID string) string {
	t.Helper()
	var operationID string
	if err := pool.QueryRow(ctx, `SELECT operation_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND revision_id=$2::uuid AND classification='scheduled'`, runID, revisionID).Scan(&operationID); err != nil {
		t.Fatal(err)
	}
	return operationID
}

func insertSchema57LegacyDirectAttempts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, policyID string, asset schema54Asset, suffix string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var bindingID string
	var generation, focal int64
	if err := tx.QueryRow(ctx, `
		SELECT binding_id::text,generation
		FROM carlina.library_derivative_policy_executable_current WHERE library_id=$1::uuid`, libraryID).Scan(&bindingID, &generation); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT focal_revision FROM carlina.assets WHERE asset_id=$1::uuid`, asset.AssetID).Scan(&focal); err != nil {
		t.Fatal(err)
	}
	variants, err := loadAutomaticV2Variants(ctx, tx, policyID)
	if err != nil {
		t.Fatal(err)
	}
	for index, variant := range variants {
		var jobID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.jobs(queue,kind,payload,state,priority,max_attempts,idempotency_key)
			VALUES('media','media.legacy.derivative','{}'::jsonb,'queued',100,5,$1)
			RETURNING job_id::text`, fmt.Sprintf("schema57-legacy-%s-%d", suffix, index)).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.derivatives(
				revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,job_id,
				derivative_policy_binding_id,derivative_policy_binding_generation)
			VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,1,$5,$6::uuid,$7::uuid,$8)`, asset.RevisionID, asset.AssetID, libraryID, variant.ID, focal, jobID, bindingID, generation); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func schema57MarkJobRunning(ctx context.Context, pool *pgxpool.Pool, jobID string) error {
	var queue, kind string
	if err := pool.QueryRow(ctx, `SELECT queue,kind FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&queue, &kind); err != nil {
		return fmt.Errorf("load status fixture job %s: %w", jobID, err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		return fmt.Errorf("create status fixture job repository: %w", err)
	}
	if _, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID, queue, kind, "schema57-status", time.Minute); err != nil {
		return fmt.Errorf("claim status fixture job %s kind=%s: %w", jobID, kind, err)
	}
	return nil
}

func schema57MarkJobWaiting(ctx context.Context, pool *pgxpool.Pool, jobID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET state='waiting',lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,finished_at=NULL
		WHERE job_id=$1::uuid AND state='queued'`, jobID)
	return err
}

func schema57MarkJobTerminal(ctx context.Context, pool *pgxpool.Pool, jobID, state string) error {
	_, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET state=$2,lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,cancel_requested_at=NULL,finished_at=clock_timestamp()
		WHERE job_id=$1::uuid AND state IN ('queued','running')`, jobID, state)
	return err
}

func schema57PublishMembers(ctx context.Context, pool *pgxpool.Pool, operationID string, all bool) error {
	where := "d.ordinal=(SELECT min(member.ordinal) FROM carlina.derivatives member WHERE member.operation_id=d.operation_id)"
	if all {
		where = "TRUE"
	}
	_, err := pool.Exec(ctx, fmt.Sprintf(`
		UPDATE carlina.derivatives d
		SET blob_id=operation.source_blob_id,output_width=1,output_height=1,encoder='schema57',encoder_version='schema57-v1',color_profile_sha256=repeat('b',64),completed_at=clock_timestamp()
		FROM carlina.derivative_operations operation
		WHERE d.operation_id=operation.operation_id AND d.operation_id=$1::uuid AND %s`, where), operationID)
	return err
}

func schema57SessionHashes(suffix string) (string, string) {
	makeHash := func(label string) string {
		digest := sha256.Sum256([]byte(label + ":" + suffix))
		return hex.EncodeToString(digest[:])
	}
	return makeHash("schema57-token"), makeHash("schema57-csrf")
}
