//go:build integration

package search

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The previews of these tests have no files; the tests of the worker read real ones.
func TestEmbeddingVectorReusePostgreSQL(t *testing.T) {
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
		return fixture, insertTestSpace(t, ctx, pool, repository, key)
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

		successor, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, true)
		assertReuseActiveRun(t, ctx, repository, fixture, baseline.ID)
		for _, job := range assetJobs {
			payload, _ := begin(t, job)
			reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload)
			if err != nil || !reused {
				t.Fatalf("unchanged reuse=%t %v", reused, err)
			}
			// A retry after success cannot increment either counter again.
			if reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload); reused || err == nil {
				t.Fatalf("duplicate publication=%t %v", reused, err)
			}
		}
		run, err := repository.GetRun(ctx, fixture.UserID, successor.ID)
		if err != nil || run.State != RunReady || run.SucceededItems != 2 || run.ReusedItems != 2 || !run.Active || run.FailedItems != 0 || run.SkippedItems != 0 {
			t.Fatalf("successor=%+v %v", run, err)
		}
		var shared int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings successor JOIN carlina.asset_embeddings donor USING(fact_id)
 WHERE successor.run_id=$1::uuid AND donor.run_id=$2::uuid`, run.ID, baseline.ID).Scan(&shared); err != nil || shared != 2 {
			t.Fatalf("shared vectors=%d %v", shared, err)
		}
		purgeReuseRun(t, ctx, repository, jobRepository, fixture, baseline.ID)
		scope, err := activeScope(ctx, repository, fixture.UserID, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		vector := make([]float32, 128)
		vector[0] = 1
		results, err := searchPhotos(ctx, repository, fixture.UserID, scope, vector, 10)
		if err != nil || len(results) != 2 {
			t.Fatalf("independent copy after donor purge: %d %v", len(results), err)
		}
	})
	t.Run("only a new revision needs a new vector", func(t *testing.T) {
		fixture, spaceID := fixtureFor(t)
		buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, true)
		// Another preview, or none at all, changes nothing.
		insertTestPreview(t, ctx, pool, fixture.RevisionIDs[0])
		mustSearchAuthorityExec(t, ctx, pool, `DELETE FROM carlina.previews WHERE revision_id=$1::uuid`, fixture.RevisionIDs[1])
		added, addedRevision := cloneReuseAsset(t, ctx, pool, fixture.AssetIDs[1])
		fixture.AssetIDs = append(fixture.AssetIDs, added)
		fixture.RevisionIDs = append(fixture.RevisionIDs, addedRevision)
		run, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
		for _, job := range assetJobs {
			var payload AssetPayload
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload)
			if err != nil || reused == (payload.AssetID == added) {
				t.Fatalf("photo %s reused=%t %v, new photo %s", payload.AssetID, reused, err, added)
			}
			if !reused {
				completeEmbeddingJob(t, ctx, repository, fixture, job)
			}
		}
		got, err := repository.GetRun(ctx, fixture.UserID, run.ID)
		if err != nil || got.ReusedItems != 2 || got.SucceededItems != 3 {
			t.Fatalf("run=%+v %v", got, err)
		}
	})
	// A vector is as good whatever became of the run that asked for it.
	for _, state := range []string{"building", "cancelled", "purging"} {
		t.Run("vectors of a run that is "+state, func(t *testing.T) {
			fixture, spaceID := fixtureFor(t)
			donor, donorJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			completeEmbeddingJob(t, ctx, repository, fixture, donorJobs[0])
			if state == "cancelled" {
				if _, err := repository.CancelRun(ctx, fixture.UserID, donor.ID, "cancel-donor"); err != nil {
					t.Fatal(err)
				}
			}
			successor, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			if state == "purging" {
				if _, err := repository.PurgeRun(ctx, fixture.UserID, donor.ID, "purging-donor"); err != nil {
					t.Fatal(err)
				}
			}
			reused := 0
			for _, job := range assetJobs {
				payload, _ := begin(t, job)
				taken, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload)
				if err != nil {
					t.Fatal(err)
				}
				if taken {
					reused++
				}
			}
			if reused != 1 {
				t.Fatalf("reused %d vectors, want the finished one", reused)
			}
			if state == "purging" {
				finishReusePurge(t, ctx, repository, jobRepository)
			}
			var left int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, successor.ID).Scan(&left); err != nil || left != 1 {
				t.Fatalf("vectors of the successor=%d %v", left, err)
			}
			for _, run := range []Run{successor, donor} {
				if run.ID == donor.ID && state != "building" {
					continue
				}
				if _, err := repository.CancelRun(ctx, fixture.UserID, run.ID, "reuse-cleanup"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	for _, change := range []string{"revision", "space", "purged"} {
		t.Run("no vector for another "+change, func(t *testing.T) {
			fixture, spaceID := fixtureFor(t)
			donor := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			switch change {
			case "revision":
				for index, assetID := range fixture.AssetIDs {
					fixture.RevisionIDs[index] = replaceReuseRevision(t, ctx, pool, assetID)
				}
			case "space":
				spaceID = insertTestSpace(t, ctx, pool, repository, "reuse.space."+hexDigest(t.Name() + suffix)[:12])
			}
			successor, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			if change == "purged" {
				purgeReuseRun(t, ctx, repository, jobRepository, fixture, donor.ID)
			}
			for _, job := range assetJobs {
				payload, _ := begin(t, job)
				if reused, err := repository.TryReuseAsset(ctx, job.CurrentLease(), payload); err != nil || reused {
					t.Fatalf("reused=%t %v", reused, err)
				}
			}
			assertUnpublished(t, successor.ID)
			if _, err := repository.CancelRun(ctx, fixture.UserID, successor.ID, "mismatch-cleanup"); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, fence := range []string{"lease", "cancelled", "generation", "revision"} {
		t.Run("current authority "+fence, func(t *testing.T) {
			fixture, spaceID := fixtureFor(t)
			buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			run, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceID, false)
			job := assetJobs[0]
			payload, _ := begin(t, job)
			lease := job.CurrentLease()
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
			case "revision":
				replaceReuseRevision(t, ctx, pool, payload.AssetID)
				want = ErrEmbeddingTargetOld
			}
			if reused, err := repository.TryReuseAsset(ctx, lease, payload); reused || !errors.Is(err, want) {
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
			if _, err := work.repository.BeginAsset(ctx, job.CurrentLease(), payload); err != nil {
				t.Fatal(err)
			}
			if withdrawal == "source revocation" {
				revokeSearchSourceGrant(t, ctx, pool, work.authority.SourceGrantID)
				if reused, err := work.repository.TryReuseAsset(ctx, job.CurrentLease(), payload); reused || !errors.Is(err, ErrSourceAuthorityLost) {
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
					reused, err := work.repository.TryReuseAsset(ctx, job.CurrentLease(), payload)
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
	scope, err := activeScope(ctx, repository, fixture.UserID, fixture.LibraryID)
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

// insertTestPreview gives a revision another medium preview.
func insertTestPreview(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) {
	t.Helper()
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := testsupport.InsertPreview(ctx, tx, revisionID, "medium", "another preview")
		return err
	}); err != nil {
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
	insertTestPreview(t, ctx, pool, revisionID)
	return revisionID
}

// The new photo has the same original as an existing one. It still needs a vector
// of its own.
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
	if _, err := testsupport.InsertPreview(ctx, tx, revisionID, "medium", "preview"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return assetID, revisionID
}
