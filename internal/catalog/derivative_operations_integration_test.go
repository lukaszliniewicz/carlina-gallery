//go:build integration

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestDerivativeOperationPublishesDurablyAcrossLeaseRecovery(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{
		LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "operation.lifecycle." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "operation.lifecycle."+suffix, storeKey)
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}

	var target InspectionTarget
	if err := pool.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.asset_id::text,
			revision.library_id::text, revision.blob_id::text, store.backend_key,
			blob.object_key, revision.sha256, revision.byte_length,
			revision.source_width, revision.source_height, revision.width,
			revision.height, revision.orientation
		FROM carlina.asset_revisions AS revision
		JOIN carlina.blobs AS blob
		  ON blob.blob_id = revision.blob_id AND blob.library_id = revision.library_id
		JOIN carlina.stores AS store ON store.store_id = blob.store_id
		WHERE revision.revision_id = $1::uuid
	`, fixture.ManagedRevisionID).Scan(
		&target.RevisionID, &target.AssetID, &target.LibraryID, &target.BlobID,
		&target.BackendKey, &target.ObjectKey, &target.SHA256, &target.Bytes,
		&target.SourceWidth, &target.SourceHeight, &target.Width, &target.Height,
		&target.Orientation,
	); err != nil {
		t.Fatal(err)
	}
	target.SourceFormat = imageformat.FormatJPEG
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scheduleTypedDerivativePlanForTestTx(ctx, repository, transaction, target); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var expectedOperationID, expectedJobID string
	if err := pool.QueryRow(ctx, `
		SELECT operation_id::text, job_id::text
		FROM carlina.derivative_operations
		WHERE revision_id = $1::uuid AND policy_id = $2::uuid
		ORDER BY generation DESC
		LIMIT 1
	`, target.RevisionID, policyID).Scan(&expectedOperationID, &expectedJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs SET priority = 32767, available_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'queued'
	`, expectedJobID); err != nil {
		t.Fatal(err)
	}

	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, expectedJobID,
		"media", "media.derivative_operation", "operation-lifecycle-one", time.Minute)
	if err != nil || claimed.ID != expectedJobID || claimed.Kind != "media.derivative_operation" {
		t.Fatalf("Claim() = %+v, err=%v", claimed, err)
	}
	var payload struct {
		OperationID string `json:"operation_id"`
	}
	if err := json.Unmarshal(claimed.Payload, &payload); err != nil || payload.OperationID == "" {
		t.Fatalf("operation payload = %s, %v", claimed.Payload, err)
	}
	if payload.OperationID != expectedOperationID {
		t.Fatalf("operation payload ID = %q, want %q", payload.OperationID, expectedOperationID)
	}
	loaded, err := repository.LoadDerivativeOperationTarget(ctx, claimed.CurrentLease(), payload.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TotalTargets < 2 || len(loaded.Items) != loaded.TotalTargets || loaded.CompletedTargets != 0 {
		t.Fatalf("initial operation target = %+v", loaded)
	}
	first := loaded.Items[0]
	firstArtifact := derivativeOperationFixtureArtifact(t, loaded, first)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid AND state = 'running'
	`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.PublishDerivativeOperationTarget(ctx, claimed.CurrentLease(), loaded, first, firstArtifact); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("expired-lease PublishDerivativeOperationTarget() error = %v, want ErrLeaseLost", err)
	}
	assertDerivativeOperationMemberUnpublished(t, ctx, pool, first.DerivativeID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET lease_expires_at = clock_timestamp() + interval '1 minute',
			cancel_requested_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'running'
	`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.PublishDerivativeOperationTarget(ctx, claimed.CurrentLease(), loaded, first, firstArtifact); !errors.Is(err, jobs.ErrCancellationRequested) {
		t.Fatalf("cancelled PublishDerivativeOperationTarget() error = %v, want ErrCancellationRequested", err)
	}
	assertDerivativeOperationMemberUnpublished(t, ctx, pool, first.DerivativeID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs SET cancel_requested_at = NULL
		WHERE job_id = $1::uuid AND state = 'running'
	`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	if err := repository.PublishDerivativeOperationTarget(ctx, claimed.CurrentLease(), loaded, first, firstArtifact); err != nil {
		t.Fatal(err)
	}
	readTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	partialStates, err := loadRequestedDerivativeStates(ctx, readTransaction, loaded.RevisionID, []string{first.VariantID}, derivativePolicyScope{
		BindingID: loaded.PolicyBindingID, Generation: loaded.PolicyBindingGeneration,
	})
	_ = readTransaction.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(partialStates) != 1 || partialStates[0].State != "ready" || partialStates[0].Derivative == nil ||
		partialStates[0].Derivative.ID != first.DerivativeID {
		t.Fatalf("browser state for published member under running parent = %+v, want ready %s",
			partialStates, first.DerivativeID)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid AND state = 'running'
	`, claimed.ID); err != nil {
		t.Fatal(err)
	}

	if recovered, err := jobRepository.ReapExpiredJobs(ctx); err != nil || recovered < 1 {
		t.Fatalf("ReapExpiredJobs() = %d, %v", recovered, err)
	}
	time.Sleep(5 * time.Millisecond)
	reclaimed, err := claimCatalogJobByID(ctx, pool, jobRepository, claimed.ID,
		"media", "media.derivative_operation", "operation-lifecycle-two", time.Minute)
	if err != nil || reclaimed.ID != claimed.ID {
		t.Fatalf("reclaimed Claim() = %+v, err=%v; want %s", reclaimed, err, claimed.ID)
	}
	resumed, err := repository.LoadDerivativeOperationTarget(ctx, reclaimed.CurrentLease(), payload.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.CompletedTargets != 1 || len(resumed.Items) != resumed.TotalTargets-1 || resumed.Items[0].Ordinal <= first.Ordinal {
		t.Fatalf("resumed operation target = %+v", resumed)
	}
	for _, item := range resumed.Items {
		if err := repository.PublishDerivativeOperationTarget(ctx, reclaimed.CurrentLease(), resumed, item,
			derivativeOperationFixtureArtifact(t, resumed, item)); err != nil {
			t.Fatal(err)
		}
	}
	completed, err := repository.CompleteDerivativeOperation(ctx, reclaimed.CurrentLease(), resumed)
	if err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("CompleteDerivativeOperation() = %+v, %v", completed, err)
	}
	var readyMembers, readyEvents, operations int
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE member.blob_id IS NOT NULL),
			count(DISTINCT event.event_id),
			count(DISTINCT operation.operation_id)
		FROM carlina.derivative_operations AS operation
		JOIN carlina.derivatives AS member ON member.operation_id = operation.operation_id
		LEFT JOIN carlina.outbox AS event
		  ON event.aggregate_id = member.derivative_id::text AND event.topic = 'derivative.ready'
		WHERE operation.operation_id = $1::uuid
	`, payload.OperationID).Scan(&readyMembers, &readyEvents, &operations); err != nil {
		t.Fatal(err)
	}
	if readyMembers != resumed.TotalTargets || readyEvents != resumed.TotalTargets || operations != 1 {
		t.Fatalf("operation effects ready=%d events=%d operations=%d targets=%d",
			readyMembers, readyEvents, operations, resumed.TotalTargets)
	}

	transaction, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scheduleTypedDerivativePlanForTestTx(ctx, repository, transaction, target); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var operationCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.derivative_operations
		WHERE revision_id = $1::uuid AND policy_id = $2::uuid
	`, target.RevisionID, policyID).Scan(&operationCount); err != nil {
		t.Fatal(err)
	}
	if operationCount != 1 {
		t.Fatalf("idempotent scheduling left %d operations, want 1", operationCount)
	}
}

func assertDerivativeOperationMemberUnpublished(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, derivativeID string) {
	t.Helper()
	var published bool
	if err := pool.QueryRow(ctx, `
		SELECT blob_id IS NOT NULL FROM carlina.derivatives
		WHERE derivative_id = $1::uuid
	`, derivativeID).Scan(&published); err != nil {
		t.Fatal(err)
	}
	if published {
		t.Fatal("rejected automatic derivative operation publication attached a blob")
	}
}

func derivativeOperationFixtureArtifact(t *testing.T, target DerivativeOperationTarget,
	item DerivativeOperationItem,
) DerivativeArtifact {
	t.Helper()
	digest := fmt.Sprintf("%064x", item.Ordinal+1)
	objectKey, err := storage.DerivativeObjectKey(target.LibraryID, item.Format.Key, item.Format.Extension, digest)
	if err != nil {
		t.Fatal(err)
	}
	width, height := item.Recipe.Width, item.Recipe.Height
	if width > target.SourceWidth || height > target.SourceHeight {
		width, height = target.SourceWidth, target.SourceHeight
	}
	return DerivativeArtifact{
		BackendKey: target.DestinationBackendKey, ObjectKey: objectKey,
		SHA256: digest, Bytes: int64(100 + item.Ordinal), MediaType: item.Format.MediaType,
		Width: width, Height: height, Encoder: "fixture", EncoderVersion: "fixture-v1",
		ProfileSHA256: strings.Repeat("b", 64),
	}
}

func TestExactSchedulerAndBrowserStateReuseLiveDerivativeOperationMember(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "operation.reuse."+suffix, "operation.reuse."+suffix)
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}
	variantID := derivativeVariantForTest(t, ctx, pool, policyID, "micro", "jpeg")

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var revision derivativeRevision
	var sourceBlobID, sourceSHA256, definitionDigest, operationID, operationJobID, derivativeID string
	var bindingID string
	var bindingGeneration int64
	if err := transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.asset_id::text, revision.library_id::text,
			asset.focal_revision, revision.blob_id::text, revision.sha256
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
		WHERE revision.revision_id = $1::uuid
	`, fixture.SourceRevisionID).Scan(
		&revision.RevisionID, &revision.AssetID, &revision.LibraryID, &revision.FocalRevision,
		&sourceBlobID, &sourceSHA256,
	); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT definition_digest FROM carlina.derivative_policy_v3_definitions
		WHERE policy_id = $1::uuid
	`, policyID).Scan(&definitionDigest); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT binding_id::text, generation
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&bindingID, &bindingGeneration); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, payload, priority, state)
		VALUES ('media', 'media.derivative_operation', '{}'::jsonb, 700, 'queued')
		RETURNING job_id::text
	`).Scan(&operationJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.derivative_operations (
			revision_id, asset_id, library_id, policy_id, policy_version,
			policy_definition_digest, plan_digest, render_contract, source_focal_revision,
			source_blob_id, source_sha256, generation, memory_mib, target_count, job_id,
			derivative_policy_binding_id, derivative_policy_binding_generation
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 2,
			$5, $6, 'libvips-v1', $7, $8::uuid, $9, 1, 512, 1, $10::uuid, $11::uuid, $12)
		RETURNING operation_id::text
	`, revision.RevisionID, revision.AssetID, revision.LibraryID, policyID,
		definitionDigest, strings.Repeat("a", 64), revision.FocalRevision, sourceBlobID,
		sourceSHA256, operationJobID, bindingID, bindingGeneration).Scan(&operationID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.derivatives (
			revision_id, asset_id, library_id, variant_id, generation,
			source_focal_revision, operation_id, ordinal, service_level,
			derivative_policy_binding_id, derivative_policy_binding_generation
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, $5, $6::uuid, 0, 'browsing', $7::uuid, $8)
		RETURNING derivative_id::text
	`, revision.RevisionID, revision.AssetID, revision.LibraryID, variantID,
		revision.FocalRevision, operationID, bindingID, bindingGeneration).Scan(&derivativeID); err != nil {
		t.Fatal(err)
	}

	gotID, created, err := scheduleDerivativeAttempt(ctx, transaction, nil, revision,
		derivativeVariant{ID: variantID, Priority: derivativeInteractivePriority}, derivativePolicyScope{
			BindingID: bindingID, Generation: bindingGeneration, PolicyID: policyID, DefinitionDigest: definitionDigest,
		}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if created || gotID != derivativeID {
		t.Fatalf("scheduleDerivativeAttempt() = %q, created=%t; want existing operation member %q", gotID, created, derivativeID)
	}
	var promotedPriority int16
	if err := transaction.QueryRow(ctx, `
		SELECT priority FROM carlina.jobs WHERE job_id = $1::uuid
	`, operationJobID).Scan(&promotedPriority); err != nil {
		t.Fatal(err)
	}
	if promotedPriority != derivativeInteractivePriority {
		t.Fatalf("reused operation priority = %d, want %d", promotedPriority, derivativeInteractivePriority)
	}
	states, err := loadRequestedDerivativeStates(ctx, transaction, revision.RevisionID, []string{variantID}, derivativePolicyScope{
		BindingID: bindingID, Generation: bindingGeneration, PolicyID: policyID, DefinitionDigest: definitionDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].State != "queued" {
		t.Fatalf("browser state for live operation member = %+v, want one queued item", states)
	}
}
