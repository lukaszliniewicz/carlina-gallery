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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestDerivativeAvailableRecoveryDirectPostgreSQL(t *testing.T) {
	f := newDerivativeAvailableRecoveryFixture(t, false)
	variant := f.variant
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
	results := make(chan derivativeAttempt, 2)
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
	var recovery derivativeAttempt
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

// Older versions made several derivatives in one operation. What such an
// operation did not finish has to be made again.
func TestDerivativeOfACancelledOperationIsMadeAgain(t *testing.T) {
	f := newDerivativeAvailableRecoveryFixture(t, false)
	first, err := f.scheduleDirect(f.variant)
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error {
		var operationID string
		if err := tx.QueryRow(f.ctx, `
			INSERT INTO carlina.derivative_operations (
				revision_id, asset_id, library_id, policy_id, policy_version, policy_definition_digest, plan_digest,
				render_contract, source_focal_revision, source_blob_id, source_sha256, generation, memory_mib, target_count,
				job_id, derivative_policy_binding_id, derivative_policy_binding_generation
			)
			SELECT revision.revision_id, revision.asset_id, revision.library_id, $2::uuid, 3, $3, repeat('c', 64),
				'libvips-v1', asset.focal_revision, revision.blob_id, revision.sha256, 1, 512, 1, $4::uuid, $5::uuid, $6
			FROM carlina.asset_revisions AS revision JOIN carlina.assets AS asset USING (asset_id, library_id)
			WHERE revision.revision_id = $1::uuid
			RETURNING operation_id::text`,
			f.target.RevisionID, f.scope.PolicyID, f.scope.DefinitionDigest, first.JobID, f.scope.BindingID, f.scope.Generation).Scan(&operationID); err != nil {
			return err
		}
		if _, err := tx.Exec(f.ctx, `
			UPDATE carlina.derivatives SET job_id = NULL, operation_id = $2::uuid, ordinal = 0, service_level = 'immediate_catalogue'
			WHERE derivative_id = $1::uuid`, first.DerivativeID, operationID); err != nil {
			return err
		}
		_, err := tx.Exec(f.ctx, `
			UPDATE carlina.jobs SET kind = 'media.derivative_operation', state = 'cancelled', cancel_requested_at = now(), finished_at = now()
			WHERE job_id = $1::uuid`, first.JobID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	second, err := f.scheduleDirect(f.variant)
	if err != nil || !second.Created || second.DerivativeID == first.DerivativeID {
		t.Fatalf("after a cancelled operation: %+v, %v", second, err)
	}
	if third, err := f.scheduleDirect(f.variant); err != nil || third.Created || third.DerivativeID != second.DerivativeID {
		t.Fatalf("while the new job waits: %+v, %v", third, err)
	}
}

func TestDerivativeAvailableRecoveryRejectsConflictingBlobPostgreSQL(t *testing.T) {
	for _, scenario := range []string{"deleting", "object_key", "byte_length", "media_type"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDerivativeAvailableRecoveryFixture(t, false)
			attempt, err := f.scheduleDirect(f.variant)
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
			initial, err := f.scheduleDirect(f.variant)
			if err != nil {
				t.Fatal(err)
			}
			claim, target := f.claimDirect(t, initial)
			if _, err := f.repository.CompleteDerivative(f.ctx, claim.CurrentLease(), target, f.commitArtifact(t, target)); err != nil {
				t.Fatal(err)
			}
			blobID, verified := f.orphanOutput(t, target.DerivativeID)
			recovery, err := f.scheduleDirect(f.variant)
			if err != nil || !recovery.Created {
				t.Fatalf("recovery scheduling: %+v, %v", recovery, err)
			}
			recoveryClaim, recovered := f.claimDirect(t, recovery)
			artifact := f.commitArtifact(t, recovered)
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
			if _, err := f.repository.CompleteDerivative(f.ctx, recoveryClaim.CurrentLease(), recovered, artifact); !errors.Is(err, wantErr) {
				t.Fatalf("stale recovery publication error=%v, want %v", err, wantErr)
			}
			assertDerivativeUnpublished(t, f.ctx, f.pool, recovered.DerivativeID, recoveryClaim.ID)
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
	variant    derivativeVariant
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
	scope, err := loadExecutableDerivativePolicyScope(ctx, pool, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	return &derivativeAvailableRecoveryFixture{
		ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, store: store, fixture: fixture,
		target: target, scope: scope, variant: loadVariant(t, ctx, pool, scope.PolicyID, "dense", "jpeg"),
	}
}

type derivativeAttempt struct {
	DerivativeID, JobID string
	Created             bool
}

func (f *derivativeAvailableRecoveryFixture) scheduleDirect(variant derivativeVariant) (derivativeAttempt, error) {
	var attempt derivativeAttempt
	err := pgx.BeginFunc(f.ctx, f.pool, func(tx pgx.Tx) error {
		revision := derivativeRevision{RevisionID: f.target.RevisionID, AssetID: f.target.AssetID, LibraryID: f.target.LibraryID}
		err := tx.QueryRow(f.ctx, `SELECT focal_revision FROM carlina.assets WHERE asset_id = $1::uuid`, revision.AssetID).Scan(&revision.FocalRevision)
		if err != nil {
			return err
		}
		if attempt.Created, err = scheduleDerivativeAttempt(f.ctx, tx, f.jobs, revision, variant, f.scope); err != nil {
			return err
		}
		return tx.QueryRow(f.ctx, `
			SELECT derivative_id::text, job_id::text FROM carlina.derivatives
			WHERE revision_id = $1::uuid AND variant_id = $2::uuid
			ORDER BY generation DESC LIMIT 1`, revision.RevisionID, variant.ID).Scan(&attempt.DerivativeID, &attempt.JobID)
	})
	return attempt, err
}

func (f *derivativeAvailableRecoveryFixture) claimDirect(t *testing.T, attempt derivativeAttempt) (jobs.Job, DerivativeTarget) {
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
