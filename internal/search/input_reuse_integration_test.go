//go:build integration

package search

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// Repository fixtures describe synthetic inputs; worker tests verify actual bytes.
func TestEmbeddingInputReusePostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixtureFor := func(t *testing.T) (embeddingFixture, string) {
		t.Helper()
		key := "reuse." + hexDigest(suffix + t.Name())[:16]
		fixture := insertEmbeddingFixture(t, ctx, pool, key)
		return fixture, insertSchema54SearchDefinitions(t, ctx, pool, repository, key)
	}
	begin := func(t *testing.T, job jobs.Job) (AssetPayload, EmbeddingInput) {
		t.Helper()
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		input, err := repository.BeginAsset(ctx, job.CurrentLease(), payload)
		if err != nil {
			t.Fatal(err)
		}
		return payload, input
	}
	assertUnpublished := func(t *testing.T, runID string) {
		t.Helper()
		var vectors, succeeded, reused int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=run.run_id),succeeded_items,reused_items FROM carlina.embedding_runs run WHERE run_id=$1::uuid`, runID).Scan(&vectors, &succeeded, &reused); err != nil {
			t.Fatal(err)
		}
		if vectors != 0 || succeeded != 0 || reused != 0 {
			t.Fatalf("publication escaped fence: vectors=%d successes=%d reused=%d", vectors, succeeded, reused)
		}
	}
	t.Run("fallback shares immutable facts and retains binding", func(t *testing.T) {
		fixture, spaceID := fixtureFor(t)
		baseline := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, true)
		cancelled, _ := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, true)
		assertReuseActiveRun(t, ctx, repository, fixture, baseline.ID)
		if _, err := repository.CancelRun(ctx, fixture.UserID, cancelled.ID, "reuse-cancel"); err != nil {
			t.Fatal(err)
		}
		assertReuseActiveRun(t, ctx, repository, fixture, baseline.ID)

		// A new focal selection which produces identical JPEG bytes can reuse.
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, fixture.AssetIDs[0])
		publishReuseDerivative(t, ctx, pool, fixture.AssetIDs[0], "", 0)
		successor, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, true)
		assertReuseActiveRun(t, ctx, repository, fixture, baseline.ID)
		for _, job := range assetJobs {
			payload, input := begin(t, job)
			reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest)
			if err != nil || !reused {
				t.Fatalf("unchanged reuse=%t %v", reused, err)
			}
			// A retry after success cannot increment either counter again.
			if reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest); reused || err == nil {
				t.Fatalf("duplicate publication=%t %v", reused, err)
			}
		}
		run, err := repository.GetRun(ctx, fixture.UserID, successor.ID)
		if err != nil || run.State != RunReady || run.SucceededItems != 2 || run.ReusedItems != 2 || !run.Active || run.FailedItems != 0 || run.SkippedItems != 0 {
			t.Fatalf("successor=%+v %v", run, err)
		}
		var identical, provenance, currentFocal int
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE successor.fact_id=donor.fact_id AND successor.embedding_id<>donor.embedding_id),count(*) FILTER(WHERE successor.reused_from_run_id=donor.run_id),count(*) FILTER(WHERE successor.input_focal_revision=asset.focal_revision)
 FROM carlina.asset_embeddings successor JOIN carlina.asset_embeddings donor ON donor.run_id=$2::uuid AND donor.asset_id=successor.asset_id
 JOIN carlina.assets asset ON asset.asset_id=successor.asset_id WHERE successor.run_id=$1::uuid`, run.ID, baseline.ID).Scan(&identical, &provenance, &currentFocal); err != nil {
			t.Fatal(err)
		}
		if identical != 2 || provenance != 2 || currentFocal != 2 {
			t.Fatalf("copy witnesses=%d %d %d", identical, provenance, currentFocal)
		}
		// A third run chooses the highest compatible generation deterministically.
		third, thirdJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
		for _, job := range thirdJobs {
			payload, input := begin(t, job)
			if reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest); err != nil || !reused {
				t.Fatalf("third reuse=%t %v", reused, err)
			}
		}
		var latest int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid AND reused_from_run_id=$2::uuid`, third.ID, successor.ID).Scan(&latest); err != nil || latest != 2 {
			t.Fatalf("latest donor=%d %v", latest, err)
		}
		purgeReuseRun(t, ctx, repository, jobRepository, fixture, baseline.ID)
		scope, err := repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		vector := make([]float32, 128)
		vector[0] = 1
		results, err := repository.SearchExact(ctx, fixture.UserID, scope, vector, 10)
		if err != nil || len(results) != 2 {
			t.Fatalf("independent copy after donor purge: %d %v", len(results), err)
		}
	})
	t.Run("only changed bytes require computation", func(t *testing.T) {
		fixture, spaceID := fixtureFor(t)
		buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, true)
		publishReuseDerivative(t, ctx, pool, fixture.AssetIDs[0], hexDigest(t.Name()), 65)
		newAsset, newRevision := cloneReuseAsset(t, ctx, pool, fixture.AssetIDs[1])
		fixture.AssetIDs = append(fixture.AssetIDs, newAsset)
		fixture.RevisionIDs = append(fixture.RevisionIDs, newRevision)
		run, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
		computed := 0
		for _, job := range assetJobs {
			payload, input := begin(t, job)
			reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest)
			if err != nil {
				t.Fatal(err)
			}
			if payload.AssetID == fixture.AssetIDs[0] || payload.AssetID == newAsset {
				if reused {
					t.Fatal("new or changed input reused")
				}
				computed++
				vector := make([]float32, 128)
				vector[0] = 1
				if err := repository.CompleteAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest, vector); err != nil {
					t.Fatal(err)
				}
			} else if !reused {
				t.Fatal("unchanged input recomputed")
			}
		}
		got, err := repository.GetRun(ctx, fixture.UserID, run.ID)
		if err != nil || computed != 2 || got.ReusedItems != 1 || got.SucceededItems != 3 {
			t.Fatalf("incremental accounting=%+v computed=%d %v", got, computed, err)
		}
	})
	for _, change := range []string{"sha", "length", "revision", "space", "purging", "purged", "building", "cancelled"} {
		t.Run("donor mismatch "+change, func(t *testing.T) {
			fixture, spaceID := fixtureFor(t)
			var donor Run
			if change == "building" || change == "cancelled" {
				var donorJobs []jobs.Job
				donor, donorJobs = expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
				completeEmbeddingJob(t, ctx, repository, fixture, donorJobs[0])
				if change == "cancelled" {
					if _, err := repository.CancelRun(ctx, fixture.UserID, donor.ID, "cancel-donor"); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				donor = buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			}
			switch change {
			case "sha":
				for _, assetID := range fixture.AssetIDs {
					publishReuseDerivative(t, ctx, pool, assetID, hexDigest(assetID+change), 64)
				}
			case "revision":
				for index, assetID := range fixture.AssetIDs {
					fixture.RevisionIDs[index] = replaceReuseRevision(t, ctx, pool, assetID)
				}
			case "space":
				spaceID = insertSchema54SearchDefinitions(t, ctx, pool, repository, "reuse.space."+hexDigest(t.Name() + suffix)[:12])
			}
			successor, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			if change == "purging" || change == "purged" {
				if change == "purged" {
					purgeReuseRun(t, ctx, repository, jobRepository, fixture, donor.ID)
				} else if _, err := repository.PurgeRun(ctx, fixture.UserID, donor.ID, "purging-donor"); err != nil {
					t.Fatal(err)
				}
			}
			for _, job := range assetJobs {
				payload, input := begin(t, job)
				if change == "length" {
					// Catalog content addressing forbids two blobs with the same SHA
					// and different lengths. Isolate the candidate length predicate
					// using a synthetic current execution witness instead.
					mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_run_items SET input_byte_length=input_byte_length+1 WHERE run_id=$1::uuid AND asset_id=$2::uuid`, successor.ID, payload.AssetID)
				}
				if reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest); err != nil || reused {
					t.Fatalf("ineligible donor %s reused=%t %v", change, reused, err)
				}
			}
			assertUnpublished(t, successor.ID)
			if _, err := repository.CancelRun(ctx, fixture.UserID, successor.ID, "mismatch-cleanup"); err != nil {
				t.Fatal(err)
			}
			if change == "building" {
				if _, err := repository.CancelRun(ctx, fixture.UserID, donor.ID, "building-cleanup"); err != nil {
					t.Fatal(err)
				}
			}
			if change == "purging" {
				finishReusePurge(t, ctx, repository, jobRepository)
			}
		})
	}
	for _, fence := range []string{"lease", "cancelled", "generation", "runtime", "provider", "revision", "focal"} {
		t.Run("current authority "+fence, func(t *testing.T) {
			fixture, spaceID := fixtureFor(t)
			buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			run, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			job := assetJobs[0]
			payload, input := begin(t, job)
			lease := job.CurrentLease()
			generation := int64(0)
			digest := input.Space.ProviderConfigDigest
			want := ErrRunFenced
			switch fence {
			case "lease":
				lease.WorkerID = "stale-worker"
				want = jobs.ErrLeaseLost
			case "cancelled":
				if _, err := repository.CancelRun(ctx, fixture.UserID, run.ID, "fence-cancel"); err != nil {
					t.Fatal(err)
				}
			case "generation":
				payload.GenerationToken = "00000000-0000-4000-8000-000000000001"
			case "runtime":
				generation = 1
				want = ErrProviderConfigChanged
			case "provider":
				digest = strings.Repeat("0", 64)
				want = ErrProviderConfigChanged
			case "revision":
				replaceReuseRevision(t, ctx, pool, payload.AssetID)
				want = ErrEmbeddingTargetOld
			case "focal":
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, payload.AssetID)
				want = ErrEmbeddingTargetOld
			}
			if reused, err := repository.TryReuseAsset(ctx, lease, payload, generation, digest); reused || !errors.Is(err, want) {
				t.Fatalf("fence %s=%t %v want %v", fence, reused, err, want)
			}
			assertUnpublished(t, run.ID)
			if fence != "cancelled" {
				if _, err := repository.CancelRun(ctx, fixture.UserID, run.ID, "fence-cleanup"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	for _, withdrawal := range []string{"source revocation", "processing activation contention"} {
		t.Run(withdrawal, func(t *testing.T) {
			work := prepareSourceAuthorityEmbeddingWork(t, ctx, pool, "reuse.src."+hexDigest(suffix + withdrawal)[:12])
			completeEmbeddingJob(t, ctx, work.repository, work.fixture, work.sourceJob)
			finishAuthorityManagedEmbedding(t, ctx, work)
			run, assetJobs := expandEmbeddingRun(t, ctx, work.repository, work.repository.jobs, work.fixture, work.run.Space.ID, false)
			var job jobs.Job
			var payload AssetPayload
			for _, candidate := range assetJobs {
				var p AssetPayload
				if err := json.Unmarshal(candidate.Payload, &p); err != nil {
					t.Fatal(err)
				}
				if p.AssetID == work.sourcePayload.AssetID {
					job, payload = candidate, p
				}
			}
			input, err := work.repository.BeginAsset(ctx, job.CurrentLease(), payload)
			if err != nil {
				t.Fatal(err)
			}
			if withdrawal == "source revocation" {
				revokeSearchSourceGrant(t, ctx, pool, work.authority.SourceGrantID)
				if reused, err := work.repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest); reused || !errors.Is(err, ErrSourceAuthorityLost) {
					t.Fatalf("revoked reuse=%t %v", reused, err)
				}
			} else {
				writer, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback(ctx) //nolint:errcheck
				if _, err := writer.Exec(ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, work.authority.SourceGrantID); err != nil {
					t.Fatal(err)
				}
				advanceEmbeddingPurposeTx(t, ctx, writer, work, "")
				done := make(chan error, 1)
				go func() {
					reused, err := work.repository.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest)
					if reused {
						done <- errors.New("stale purpose reused")
					} else {
						done <- err
					}
				}()
				blocked := false
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%embedding_run_source_scopes%' AND pid<>pg_backend_pid())`).Scan(&blocked); err != nil {
						t.Fatal(err)
					}
					if blocked {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !blocked {
					t.Fatal("reuse did not wait for processing activation lock")
				}
				if err := writer.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					if !errors.Is(err, ErrSourceAuthorityLost) {
						t.Fatalf("reuse after processing activation=%v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("reuse deadlocked with processing activation")
				}
				setEmbeddingPurpose(t, ctx, pool, work, source.SelectionExclude)
			}
			assertUnpublished(t, run.ID)
			if _, err := work.repository.CancelRun(ctx, work.fixture.UserID, run.ID, "source-cleanup"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func assertReuseActiveRun(t *testing.T, ctx context.Context, repository *Repository, fixture embeddingFixture, runID string) {
	t.Helper()
	scope, err := repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || scope.RunID != runID {
		t.Fatalf("active binding=%+v %v want %s", scope, err, runID)
	}
}

func purgeReuseRun(t *testing.T, ctx context.Context, repository *Repository, jobRepository *jobs.Repository, fixture embeddingFixture, runID string) {
	t.Helper()
	if _, err := repository.PurgeRun(ctx, fixture.UserID, runID, "reuse-purge"); err != nil {
		t.Fatal(err)
	}
	finishReusePurge(t, ctx, repository, jobRepository)
}

func finishReusePurge(t *testing.T, ctx context.Context, repository *Repository, jobRepository *jobs.Repository) {
	t.Helper()
	job, found, err := jobRepository.Claim(ctx, Queue, "reuse-purger")
	if err != nil || !found || job.Kind != JobKindPurgeRun {
		t.Fatalf("purge claim=%+v %v", job, err)
	}
	var payload RunPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if complete, _, err := repository.PurgeChunk(ctx, job.CurrentLease(), payload, 100); err != nil || !complete {
		t.Fatalf("purge=%t %v", complete, err)
	}
}

// Publish a fresh derivative generation, preserving all prior immutable inputs.
// Empty digest/zero length retain the donor's bytes/length respectively.
func publishReuseDerivative(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, digest string, length int64) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var blobID string
	if digest != "" || length != 0 {
		err = tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type)
 SELECT blob.library_id,blob.store_id,'derivative','reuse/'||gen_random_uuid()::text,COALESCE(NULLIF($2,''),blob.sha256),COALESCE(NULLIF($3::bigint,0),blob.byte_length),blob.media_type
 FROM carlina.derivatives derivative JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id
 WHERE derivative.asset_id=$1::uuid ORDER BY derivative.generation DESC LIMIT 1 RETURNING blob_id::text`, assetID, digest, length).Scan(&blobID)
	} else {
		err = tx.QueryRow(ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE asset_id=$1::uuid ORDER BY generation DESC LIMIT 1`, assetID).Scan(&blobID)
	}
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `WITH job AS (INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.derivative','succeeded','{}',clock_timestamp()) RETURNING job_id)
 INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,generation,source_focal_revision,job_id,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
 SELECT asset.current_revision_id,old.asset_id,old.library_id,old.variant_id,old.generation+1,asset.focal_revision,job.job_id,$2::uuid,old.output_width,old.output_height,old.encoder,old.encoder_version,old.color_profile_sha256,clock_timestamp(),old.derivative_policy_binding_id,old.derivative_policy_binding_generation
 FROM carlina.derivatives old JOIN carlina.assets asset ON asset.asset_id=old.asset_id CROSS JOIN job WHERE old.asset_id=$1::uuid ORDER BY old.generation DESC LIMIT 1`, assetID, blobID)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func replaceReuseRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID string) string {
	t.Helper()
	var revisionID string
	err := pool.QueryRow(ctx, `WITH job AS (INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id)
 INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id)
 SELECT revision.asset_id,revision.library_id,revision.blob_id,revision.revision_number+1,revision.source_filename,revision.media_type,revision.byte_length,revision.sha256,'ready',revision.width,revision.height,revision.source_width,revision.source_height,revision.orientation,revision.inspection_version,clock_timestamp(),job.job_id
 FROM carlina.asset_revisions revision JOIN carlina.assets asset ON asset.current_revision_id=revision.revision_id CROSS JOIN job WHERE asset.asset_id=$1::uuid RETURNING revision_id::text`, assetID).Scan(&revisionID)
	if err != nil {
		t.Fatal(err)
	}
	mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID)
	publishReuseDerivative(t, ctx, pool, assetID, "", 0)
	return revisionID
}

// The new asset deliberately shares exact input bytes with an existing asset;
// asset identity is still required for reuse.
func cloneReuseAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, donorAssetID string) (string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var assetID, revisionID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) SELECT library_id FROM carlina.assets WHERE asset_id=$1::uuid RETURNING asset_id::text`, donorAssetID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `WITH job AS (INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}',clock_timestamp()) RETURNING job_id)
 INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id)
 SELECT $2::uuid,revision.library_id,revision.blob_id,1,revision.source_filename,revision.media_type,revision.byte_length,revision.sha256,'ready',revision.width,revision.height,revision.source_width,revision.source_height,revision.orientation,revision.inspection_version,clock_timestamp(),job.job_id
 FROM carlina.asset_revisions revision JOIN carlina.assets asset ON asset.current_revision_id=revision.revision_id CROSS JOIN job WHERE asset.asset_id=$1::uuid RETURNING revision_id::text`, donorAssetID, assetID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `WITH job AS (INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.derivative','succeeded','{}',clock_timestamp()) RETURNING job_id)
 INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,source_focal_revision,job_id,blob_id,output_width,output_height,encoder,encoder_version,color_profile_sha256,completed_at,derivative_policy_binding_id,derivative_policy_binding_generation)
 SELECT $3::uuid,$2::uuid,old.library_id,old.variant_id,1,job.job_id,old.blob_id,old.output_width,old.output_height,old.encoder,old.encoder_version,old.color_profile_sha256,clock_timestamp(),old.derivative_policy_binding_id,old.derivative_policy_binding_generation
 FROM carlina.derivatives old CROSS JOIN job WHERE old.asset_id=$1::uuid ORDER BY old.generation DESC LIMIT 1`, donorAssetID, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return assetID, revisionID
}
