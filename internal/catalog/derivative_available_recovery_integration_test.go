//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestDerivativeAvailableRecoveryConcurrentGroupPostgreSQL(t *testing.T) {
	f := newDerivativeAvailableRecoveryFixture(t, false)
	initial, err := f.scheduleGroup()
	if err != nil || !initial.Created {
		t.Fatalf("initial group: %+v, %v", initial, err)
	}
	claim, target := f.claimGroup(t, initial.OperationID)
	for _, item := range target.Items {
		artifact := f.commitArtifact(t, derivativeOperationItemTarget(target, item))
		if err := f.repository.PublishDerivativeOperationTarget(f.ctx, claim.CurrentLease(), target, item, artifact); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.repository.CompleteDerivativeOperation(f.ctx, claim.CurrentLease(), target); err != nil {
		t.Fatal(err)
	}
	before := f.operationSnapshot(t, initial.OperationID)
	if ready, err := f.scheduleGroup(); err != nil || ready.Created || ready.OperationID != initial.OperationID {
		t.Fatalf("all-ready scheduling: %+v, %v", ready, err)
	}
	first := target.Items[0]
	oldBlobID, oldVerified := f.orphanOutput(t, first.DerivativeID)
	if err := f.store.Delete(f.ctx, f.commitArtifact(t, derivativeOperationItemTarget(target, first)).ObjectKey); err != nil {
		t.Fatal(err)
	}
	f.assertGroupHint(t, false)
	results := f.concurrentGroups(t)
	created := 0
	for _, result := range results {
		if result.Created {
			created++
		}
		if result.OperationID == initial.OperationID || result.OperationID != results[0].OperationID {
			t.Fatalf("reconcilers did not converge on one successor: %+v", results)
		}
	}
	if created != 1 {
		t.Fatalf("created groups=%d, want 1", created)
	}
	recoveredID := results[0].OperationID
	f.assertOperationCounts(t, 2, len(f.plan)+1)
	var digest string
	var count, generation int
	if err := f.pool.QueryRow(f.ctx, `SELECT plan_digest,target_count,generation FROM carlina.derivative_operations WHERE operation_id=$1::uuid`, recoveredID).Scan(&digest, &count, &generation); err != nil {
		t.Fatal(err)
	}
	wantDigest, err := canonicalDerivativeOperationDigest(f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if digest != wantDigest || count != 1 || generation <= first.Generation {
		t.Fatalf("recovery digest=%s count=%d generation=%d; want full digest, one missing target, fresh generation", digest, count, generation)
	}
	recoveryClaim, recovery := f.claimGroup(t, recoveredID)
	if len(recovery.Items) != 1 || recovery.Items[0].VariantID != first.VariantID || recovery.Items[0].DerivativeID == first.DerivativeID {
		t.Fatalf("recovery members: %+v", recovery.Items)
	}
	item := recovery.Items[0]
	artifact := f.commitArtifact(t, derivativeOperationItemTarget(recovery, item))
	if err := f.repository.PublishDerivativeOperationTarget(f.ctx, recoveryClaim.CurrentLease(), recovery, item, artifact); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repository.CompleteDerivativeOperation(f.ctx, recoveryClaim.CurrentLease(), recovery); err != nil {
		t.Fatal(err)
	}
	f.assertRestoredBlob(t, item.DerivativeID, oldBlobID, oldVerified)
	if after := f.operationSnapshot(t, initial.OperationID); after != before {
		t.Fatal("recovery changed the previous operation, job or derivative artifacts")
	}
	if ready, err := f.scheduleGroup(); err != nil || ready.Created || ready.OperationID != recoveredID {
		t.Fatalf("recovered all-ready scheduling: %+v, %v", ready, err)
	}
	f.assertGroupHint(t, false) // The hint cannot prove older reused siblings.
	f.assertOperationCounts(t, 2, len(f.plan)+1)

	// A successful one-member replacement must not hide a later loss in an
	// older sibling that replacement reused under the same full-plan digest.
	recoveryBefore := f.operationSnapshot(t, recoveredID)
	second := target.Items[1]
	secondBlobID, secondVerified := f.orphanOutput(t, second.DerivativeID)
	secondResults := f.concurrentGroups(t)
	created = 0
	for _, result := range secondResults {
		if result.Created {
			created++
		}
		if result.OperationID == recoveredID || result.OperationID != secondResults[0].OperationID {
			t.Fatalf("second-loss reconcilers did not converge: %+v", secondResults)
		}
	}
	if created != 1 {
		t.Fatalf("second-loss created=%d, want 1", created)
	}
	secondID := secondResults[0].OperationID
	secondClaim, secondTarget := f.claimGroup(t, secondID)
	if len(secondTarget.Items) != 1 || secondTarget.Items[0].VariantID != second.VariantID || secondTarget.Items[0].Generation <= item.Generation {
		t.Fatalf("second-loss members: %+v", secondTarget.Items)
	}
	secondItem := secondTarget.Items[0]
	if err := f.repository.PublishDerivativeOperationTarget(f.ctx, secondClaim.CurrentLease(), secondTarget, secondItem,
		f.commitArtifact(t, derivativeOperationItemTarget(secondTarget, secondItem))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repository.CompleteDerivativeOperation(f.ctx, secondClaim.CurrentLease(), secondTarget); err != nil {
		t.Fatal(err)
	}
	f.assertRestoredBlob(t, secondItem.DerivativeID, secondBlobID, secondVerified)
	if f.operationSnapshot(t, initial.OperationID) != before || f.operationSnapshot(t, recoveredID) != recoveryBefore {
		t.Fatal("second recovery changed a previous operation or artifact")
	}
	if ready, err := f.scheduleGroup(); err != nil || ready.Created || ready.OperationID != secondID {
		t.Fatalf("second recovered all-ready scheduling: %+v, %v", ready, err)
	}
	f.assertOperationCounts(t, 3, len(f.plan)+2)
}

func TestDerivativeAvailableRecoveryPartialReadyGroupPostgreSQL(t *testing.T) {
	f := newDerivativeAvailableRecoveryFixture(t, false)
	first, err := f.scheduleDirect(f.plan[0])
	if err != nil || !first.Created {
		t.Fatalf("first direct attempt: %+v, %v", first, err)
	}
	claim, target := f.claimDirect(t, first)
	if _, err := f.repository.CompleteDerivative(f.ctx, claim.CurrentLease(), target, f.commitArtifact(t, target)); err != nil {
		t.Fatal(err)
	}
	before := f.derivativeSnapshot(t, first.DerivativeID)
	group, err := f.scheduleGroup()
	if err != nil || !group.Created {
		t.Fatalf("partial-ready scheduling: %+v, %v", group, err)
	}
	var count, duplicate int
	var digest string
	if err := f.pool.QueryRow(f.ctx, `
		SELECT operation.target_count,operation.plan_digest,
		 (SELECT count(*) FROM carlina.derivatives WHERE operation_id=operation.operation_id AND variant_id=$2::uuid)
		FROM carlina.derivative_operations operation WHERE operation_id=$1::uuid`, group.OperationID, f.plan[0].ID).Scan(&count, &digest, &duplicate); err != nil {
		t.Fatal(err)
	}
	wantDigest, err := canonicalDerivativeOperationDigest(f.plan)
	if err != nil {
		t.Fatal(err)
	}
	if count != len(f.plan)-1 || digest != wantDigest || duplicate != 0 {
		t.Fatalf("partial-ready targets=%d duplicate=%d digest=%s", count, duplicate, digest)
	}
	if replay, err := f.scheduleGroup(); err != nil || replay.Created || replay.OperationID != group.OperationID {
		t.Fatalf("live partial group reuse: %+v, %v", replay, err)
	}
	if after := f.derivativeSnapshot(t, first.DerivativeID); after != before {
		t.Fatal("partial group scheduling changed the already-ready direct artifact")
	}
}

func TestDerivativeAvailableRecoveryDirectPostgreSQL(t *testing.T) {
	f := newDerivativeAvailableRecoveryFixture(t, false)
	variant := f.plan[0]
	first, err := f.scheduleDirect(variant)
	if err != nil || !first.Created {
		t.Fatalf("initial direct scheduling: %+v, %v", first, err)
	}
	claim, target := f.claimDirect(t, first)
	artifact := f.commitArtifact(t, target)
	if _, err := f.repository.CompleteDerivative(f.ctx, claim.CurrentLease(), target, artifact); err != nil {
		t.Fatal(err)
	}
	before := f.derivativeSnapshot(t, first.DerivativeID)
	if ready, err := f.scheduleDirect(variant); err != nil || ready.Created || ready.DerivativeID != first.DerivativeID {
		t.Fatalf("available direct reuse: %+v, %v", ready, err)
	}
	blobID, verified := f.orphanOutput(t, first.DerivativeID)
	if err := f.store.Delete(f.ctx, artifact.ObjectKey); err != nil {
		t.Fatal(err)
	}
	results := make(chan derivativeAttemptResult, 2)
	errorsByReconciler := make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			result, err := f.scheduleDirect(variant)
			results <- result
			errorsByReconciler <- err
		}()
	}
	group.Wait()
	close(results)
	close(errorsByReconciler)
	for err := range errorsByReconciler {
		if err != nil {
			t.Fatal(err)
		}
	}
	var recovery derivativeAttemptResult
	created := 0
	for result := range results {
		if result.Created {
			created++
		}
		if result.DerivativeID == first.DerivativeID || (recovery.DerivativeID != "" && recovery.DerivativeID != result.DerivativeID) {
			t.Fatal("concurrent direct recovery did not converge on a fresh attempt")
		}
		recovery = result
	}
	if created != 1 || derivativeAttemptCount(t, f.ctx, f.pool, target.RevisionID, variant.ID) != 2 {
		t.Fatalf("direct recovery created=%d, want one successor and two total attempts", created)
	}
	recoveryClaim, recovered := f.claimDirect(t, recovery)
	if recovered.Generation <= target.Generation {
		t.Fatal("direct recovery did not advance generation")
	}
	if _, err := f.repository.CompleteDerivative(f.ctx, recoveryClaim.CurrentLease(), recovered, f.commitArtifact(t, recovered)); err != nil {
		t.Fatal(err)
	}
	f.assertRestoredBlob(t, recovery.DerivativeID, blobID, verified)
	if after := f.derivativeSnapshot(t, first.DerivativeID); after != before {
		t.Fatal("direct recovery changed the previous derivative artifact or job")
	}
	if ready, err := f.scheduleDirect(variant); err != nil || ready.Created || ready.DerivativeID != recovery.DerivativeID {
		t.Fatalf("recovered direct reuse: %+v, %v", ready, err)
	}
}

func TestDerivativeAvailableRecoveryDirectFromTerminalGroupPostgreSQL(t *testing.T) {
	for _, terminal := range []string{"cancelled", "dead"} {
		t.Run(terminal, func(t *testing.T) {
			f := newDerivativeAvailableRecoveryFixture(t, false)
			initial, err := f.scheduleGroup()
			if err != nil {
				t.Fatal(err)
			}
			claim, target := f.claimGroup(t, initial.OperationID)
			first := target.Items[0]
			if err := f.repository.PublishDerivativeOperationTarget(f.ctx, claim.CurrentLease(), target, first,
				f.commitArtifact(t, derivativeOperationItemTarget(target, first))); err != nil {
				t.Fatal(err)
			}
			if terminal == "cancelled" {
				if _, err := f.jobs.RequestCancellation(f.ctx, claim.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := f.jobs.AcknowledgeCancellation(f.ctx, claim.CurrentLease()); err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.jobs.Fail(f.ctx, claim.CurrentLease(), jobs.Failure{
				Code: "fixture_terminal", Message: "synthetic terminal failure", Retryable: false,
			}); err != nil {
				t.Fatal(err)
			}
			before := f.operationSnapshot(t, initial.OperationID)
			f.orphanOutput(t, first.DerivativeID)
			var variant derivativeVariant
			for _, candidate := range f.plan {
				if candidate.ID == first.VariantID {
					variant = candidate
				}
			}
			recovery, err := f.scheduleDirect(variant)
			if err != nil || !recovery.Created || !recovery.Direct || recovery.DerivativeID == first.DerivativeID {
				t.Fatalf("terminal group direct recovery: %+v, %v", recovery, err)
			}
			if replay, err := f.scheduleDirect(variant); err != nil || replay.Created || replay.DerivativeID != recovery.DerivativeID {
				t.Fatalf("terminal group successor reuse: %+v, %v", replay, err)
			}
			if after := f.operationSnapshot(t, initial.OperationID); after != before {
				t.Fatal("direct scheduling changed a previous terminal group or artifact")
			}
		})
	}
}

func TestDerivativeAvailableRecoveryRejectsConflictingBlobPostgreSQL(t *testing.T) {
	for _, scenario := range []string{"deleting", "object_key", "byte_length", "media_type"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDerivativeAvailableRecoveryFixture(t, false)
			attempt, err := f.scheduleDirect(f.plan[0])
			if err != nil {
				t.Fatal(err)
			}
			claim, target := f.claimDirect(t, attempt)
			artifact := f.commitArtifact(t, target)
			key, size, mediaType, state := artifact.ObjectKey, artifact.Bytes, artifact.MediaType, "orphaned"
			switch scenario {
			case "deleting":
				state = "deleting"
			case "object_key":
				key += ".other"
			case "byte_length":
				size++
			case "media_type":
				mediaType = "image/png"
			}
			var blobID, before string
			if err := f.pool.QueryRow(f.ctx, `
				INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type,state)
				SELECT $1::uuid,derivative_store_id,'derivative',$2,$3,$4,$5,$6 FROM carlina.libraries WHERE library_id=$1::uuid
				RETURNING blob_id::text,to_jsonb(blobs)::text`, target.LibraryID, key, artifact.SHA256, size, mediaType, state).Scan(&blobID, &before); err != nil {
				t.Fatal(err)
			}
			if _, err := f.repository.CompleteDerivative(f.ctx, claim.CurrentLease(), target, artifact); !errors.Is(err, ErrConfigurationConflict) {
				t.Fatalf("conflicting blob publication error=%v, want ErrConfigurationConflict", err)
			}
			assertDerivativeUnpublished(t, f.ctx, f.pool, target.DerivativeID, claim.ID)
			var after string
			if err := f.pool.QueryRow(f.ctx, `SELECT to_jsonb(blob)::text FROM carlina.blobs blob WHERE blob_id=$1::uuid`, blobID).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatal("rejected publication modified the conflicting blob")
			}
		})
	}
}

func TestDerivativeAvailableRecoveryPublicationFencesPostgreSQL(t *testing.T) {
	for _, scenario := range []string{"focal", "binding", "source", "lease"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDerivativeAvailableRecoveryFixture(t, scenario == "source")
			initial, err := f.scheduleGroup()
			if err != nil {
				t.Fatal(err)
			}
			claim, target := f.claimGroup(t, initial.OperationID)
			for _, item := range target.Items {
				if err := f.repository.PublishDerivativeOperationTarget(f.ctx, claim.CurrentLease(), target, item, f.commitArtifact(t, derivativeOperationItemTarget(target, item))); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.repository.CompleteDerivativeOperation(f.ctx, claim.CurrentLease(), target); err != nil {
				t.Fatal(err)
			}
			blobID, verified := f.orphanOutput(t, target.Items[0].DerivativeID)
			recovery, err := f.scheduleGroup()
			if err != nil || !recovery.Created {
				t.Fatalf("recovery scheduling: %+v, %v", recovery, err)
			}
			recoveryClaim, recovered := f.claimGroup(t, recovery.OperationID)
			item := recovered.Items[0]
			artifact := f.commitArtifact(t, derivativeOperationItemTarget(recovered, item))
			wantErr := ErrDerivativeTargetStale
			switch scenario {
			case "focal":
				_, err = f.pool.Exec(f.ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, target.AssetID)
			case "binding":
				reactivatePolicyFixture(t, f.ctx, f.pool, target.LibraryID, testsupport.Schema54Suffix("recovery-binding"))
			case "source":
				_, err = f.pool.Exec(f.ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, f.fixture.SourceGrantID)
				wantErr = ErrSourceAuthorityLost
			case "lease":
				_, err = f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, recoveryClaim.ID)
				wantErr = jobs.ErrLeaseLost
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := f.repository.PublishDerivativeOperationTarget(f.ctx, recoveryClaim.CurrentLease(), recovered, item, artifact); !errors.Is(err, wantErr) {
				t.Fatalf("stale recovery publication error=%v, want %v", err, wantErr)
			}
			assertDerivativeOperationMemberUnpublished(t, f.ctx, f.pool, item.DerivativeID)
			var state string
			var after time.Time
			if err := f.pool.QueryRow(f.ctx, `SELECT state,verified_at FROM carlina.blobs WHERE blob_id=$1::uuid`, blobID).Scan(&state, &after); err != nil {
				t.Fatal(err)
			}
			if state != "orphaned" || !after.Equal(verified) {
				t.Fatalf("stale recovery changed blob availability: state=%s verified_changed=%t", state, !after.Equal(verified))
			}
		})
	}
}

type derivativeAvailableRecoveryFixture struct {
	ctx        context.Context
	pool       *pgxpool.Pool
	repository *Repository
	jobs       *jobs.Repository
	store      *storage.LocalStore
	fixture    catalogSourceVisibilityFixture
	target     InspectionTarget
	scope      derivativePolicyScope
	plan       []derivativeVariant
}

func newDerivativeAvailableRecoveryFixture(t *testing.T, source bool) *derivativeAvailableRecoveryFixture {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := testsupport.Schema54Suffix("available-recovery")
	storeKey := "catalog.available-recovery." + suffix
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore(storeKey, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	revisionID := fixture.ManagedRevisionID
	if source {
		revisionID = fixture.SourceRevisionID
	}
	target := inspectionTargetFixture(t, ctx, pool, revisionID)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	scope, policy, typed, err := loadAutomaticDerivativePolicy(ctx, tx, fixture.LibraryID)
	if err != nil || !typed {
		t.Fatalf("current typed policy: typed=%t err=%v", typed, err)
	}
	sourceFacts, err := automaticDerivativeSourceFacts(target)
	if err != nil {
		t.Fatal(err)
	}
	automatic, err := derivativepolicy.Automatic(sourceFacts, policy)
	if err != nil {
		t.Fatal(err)
	}
	variants, err := loadAutomaticV2Variants(ctx, tx, scope.PolicyID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := automaticV2ScheduledVariants(automatic, variants)
	if err != nil || len(plan) < 2 {
		t.Fatalf("automatic fixture plan: targets=%d err=%v", len(plan), err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupQueuedSourceVisibilityDerivativeJobs(t, pool, revisionID)
	return &derivativeAvailableRecoveryFixture{ctx: ctx, pool: pool, repository: repository,
		jobs: jobRepository, store: store, fixture: fixture, target: target, scope: scope, plan: plan}
}

func (f *derivativeAvailableRecoveryFixture) scheduleGroup() (derivativeOperationScheduleResult, error) {
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	result, err := f.repository.scheduleAutomaticDerivativeOperation(f.ctx, tx, f.target, f.scope, f.plan)
	if err != nil {
		return derivativeOperationScheduleResult{}, err
	}
	return result, tx.Commit(f.ctx)
}

func (f *derivativeAvailableRecoveryFixture) scheduleDirect(variant derivativeVariant) (derivativeAttemptResult, error) {
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		return derivativeAttemptResult{}, err
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	var revision derivativeRevision
	if err := tx.QueryRow(f.ctx, `SELECT revision.revision_id::text,revision.asset_id::text,revision.library_id::text,asset.focal_revision
		FROM carlina.asset_revisions revision JOIN carlina.assets asset USING(asset_id,library_id)
		WHERE revision_id=$1::uuid`, f.target.RevisionID).Scan(&revision.RevisionID, &revision.AssetID, &revision.LibraryID, &revision.FocalRevision); err != nil {
		return derivativeAttemptResult{}, err
	}
	result, err := scheduleDerivativeAttemptResultWithPurpose(f.ctx, tx, f.jobs, revision, variant, f.scope, 0, "ordinary")
	if err != nil {
		return derivativeAttemptResult{}, err
	}
	return result, tx.Commit(f.ctx)
}

func (f *derivativeAvailableRecoveryFixture) claimGroup(t *testing.T, operationID string) (jobs.Job, DerivativeOperationTarget) {
	t.Helper()
	var jobID string
	if err := f.pool.QueryRow(f.ctx, `SELECT job_id::text FROM carlina.derivative_operations WHERE operation_id=$1::uuid`, operationID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	claim, err := claimCatalogJobByID(f.ctx, f.pool, f.jobs, jobID, "media", "media.derivative_operation", "available-recovery", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	target, err := f.repository.LoadDerivativeOperationTarget(f.ctx, claim.CurrentLease(), operationID)
	if err != nil || len(target.Items) == 0 {
		t.Fatalf("load recovery operation: targets=%d err=%v", len(target.Items), err)
	}
	return claim, target
}

func (f *derivativeAvailableRecoveryFixture) claimDirect(t *testing.T, attempt derivativeAttemptResult) (jobs.Job, DerivativeTarget) {
	t.Helper()
	claim, err := claimCatalogJobByID(f.ctx, f.pool, f.jobs, attempt.JobID, "media", "media.derivative", "available-recovery-direct", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	target, err := f.repository.LoadDerivativeTarget(f.ctx, claim.CurrentLease(), attempt.DerivativeID)
	if err != nil {
		t.Fatal(err)
	}
	return claim, target
}

// Content is synthetic; these catalog fixtures do not qualify native encoding.
// Hash, length, canonical key and the durable object-store commit are real.
func (f *derivativeAvailableRecoveryFixture) commitArtifact(t *testing.T, target DerivativeTarget) DerivativeArtifact {
	t.Helper()
	body := strings.Repeat("synthetic-"+target.VariantID+"-", 4)
	digest := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(digest[:])
	key, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key, target.Format.Extension, sha)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := f.store.Stage(f.ctx, strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Commit(f.ctx, staged, key); err != nil {
		t.Fatal(err)
	}
	return DerivativeArtifact{BackendKey: target.DestinationBackendKey, ObjectKey: key, SHA256: sha, Bytes: int64(len(body)),
		MediaType: target.Format.MediaType, Width: min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height),
		Encoder: "fixture", EncoderVersion: "available-recovery-v1", ProfileSHA256: strings.Repeat("b", 64)}
}

func (f *derivativeAvailableRecoveryFixture) orphanOutput(t *testing.T, derivativeID string) (string, time.Time) {
	t.Helper()
	var blobID string
	var verified time.Time
	if err := f.pool.QueryRow(f.ctx, `UPDATE carlina.blobs blob SET state='orphaned'
		FROM carlina.derivatives derivative WHERE derivative.derivative_id=$1::uuid AND blob.blob_id=derivative.blob_id
		RETURNING blob.blob_id::text,blob.verified_at`, derivativeID).Scan(&blobID, &verified); err != nil {
		t.Fatal(err)
	}
	return blobID, verified
}

func (f *derivativeAvailableRecoveryFixture) assertRestoredBlob(t *testing.T, derivativeID, wantBlobID string, previous time.Time) {
	t.Helper()
	var blobID, state string
	var verified time.Time
	if err := f.pool.QueryRow(f.ctx, `SELECT blob.blob_id::text,blob.state,blob.verified_at FROM carlina.derivatives derivative
		JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id WHERE derivative.derivative_id=$1::uuid`, derivativeID).Scan(&blobID, &state, &verified); err != nil {
		t.Fatal(err)
	}
	if blobID != wantBlobID || state != "available" || !verified.After(previous) {
		t.Fatalf("restored blob state=%s same_identity=%t verified_advanced=%t", state, blobID == wantBlobID, verified.After(previous))
	}
}

func (f *derivativeAvailableRecoveryFixture) operationSnapshot(t *testing.T, operationID string) string {
	t.Helper()
	var snapshot string
	if err := f.pool.QueryRow(f.ctx, `SELECT jsonb_build_object('operation',to_jsonb(operation),'job',to_jsonb(job),'members',
		(SELECT jsonb_agg(to_jsonb(member) ORDER BY member.derivative_id) FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id),'blob_identities',
		(SELECT jsonb_agg(to_jsonb(blob)-'state'-'verified_at' ORDER BY member.derivative_id) FROM carlina.derivatives member
		 JOIN carlina.blobs blob ON blob.blob_id=member.blob_id WHERE member.operation_id=operation.operation_id))::text
		FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.operation_id=$1::uuid`, operationID).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f *derivativeAvailableRecoveryFixture) derivativeSnapshot(t *testing.T, derivativeID string) string {
	t.Helper()
	var snapshot string
	if err := f.pool.QueryRow(f.ctx, `SELECT jsonb_build_object('derivative',to_jsonb(derivative),'job',to_jsonb(job),'blob_identity',to_jsonb(blob)-'state'-'verified_at')::text
		FROM carlina.derivatives derivative JOIN carlina.jobs job ON job.job_id=derivative.job_id
		LEFT JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id WHERE derivative_id=$1::uuid`, derivativeID).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f *derivativeAvailableRecoveryFixture) assertOperationCounts(t *testing.T, wantOperations, wantMembers int) {
	t.Helper()
	var operations, members int
	if err := f.pool.QueryRow(f.ctx, `SELECT (SELECT count(*) FROM carlina.derivative_operations WHERE revision_id=$1::uuid),
		(SELECT count(*) FROM carlina.derivatives WHERE revision_id=$1::uuid)`, f.target.RevisionID).Scan(&operations, &members); err != nil {
		t.Fatal(err)
	}
	if operations != wantOperations || members != wantMembers {
		t.Fatalf("operations=%d members=%d, want %d/%d", operations, members, wantOperations, wantMembers)
	}
}

func (f *derivativeAvailableRecoveryFixture) assertGroupHint(t *testing.T, want bool) {
	t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	var focal int64
	if err := tx.QueryRow(f.ctx, `SELECT focal_revision FROM carlina.assets WHERE asset_id=$1::uuid`, f.target.AssetID).Scan(&focal); err != nil {
		t.Fatal(err)
	}
	got, err := automaticDerivativeOperationAlreadyScheduled(f.ctx, tx, f.target, focal, f.scope, f.plan)
	if err != nil || got != want {
		t.Fatalf("already-scheduled hint=%t err=%v, want %t", got, err, want)
	}
}

func (f *derivativeAvailableRecoveryFixture) concurrentGroups(t *testing.T) []derivativeOperationScheduleResult {
	t.Helper()
	results := make(chan derivativeOperationScheduleResult, 2)
	errorsByReconciler := make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			result, err := f.scheduleGroup()
			results <- result
			errorsByReconciler <- err
		}()
	}
	group.Wait()
	close(results)
	close(errorsByReconciler)
	for err := range errorsByReconciler {
		if err != nil {
			t.Fatal(err)
		}
	}
	var collected []derivativeOperationScheduleResult
	for result := range results {
		collected = append(collected, result)
	}
	if len(collected) != 2 {
		t.Fatalf("reconciler result count=%d, want 2", len(collected))
	}
	return collected
}

func reactivatePolicyFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, suffix string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var policyID string
	if err := tx.QueryRow(ctx, `SELECT derivative_policy_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if _, err := testsupport.ActivateTypedBindingFixtureTx(ctx, tx, libraryID, policyID, suffix); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func assertDerivativeUnpublished(t *testing.T, ctx context.Context, pool *pgxpool.Pool, derivativeID, jobID string) {
	t.Helper()
	var blobID *string
	if err := pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE derivative_id=$1::uuid`, derivativeID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if blobID != nil {
		t.Fatalf("stale derivative retained blob %q", *blobID)
	}
	if jobID != "" {
		var state string
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "running" {
			t.Fatalf("stale derivative job state=%s, want running", state)
		}
	}
}
