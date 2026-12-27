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

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestSharedEmbeddingFactsPostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := NewRepository(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixtureFor := func(t *testing.T) (embeddingFixture, string) {
		t.Helper()
		key := "facts." + hexDigest(suffix + t.Name())[:16]
		f := insertEmbeddingFixture(t, ctx, pool, key)
		return f, insertSchema54SearchDefinitions(t, ctx, pool, repo, key)
	}
	rootFor := func(t *testing.T, f embeddingFixture, space string) (Run, jobs.Job, RunPayload) {
		t.Helper()
		run, err := repo.CreateRun(ctx, CreateRunRequest{LibraryID: f.LibraryID, SpaceID: space, CreatedBy: f.UserID, AllowManaged: true, ApproveExternalProcessing: true})
		if err != nil {
			t.Fatal(err)
		}
		job, found, err := queue.Claim(ctx, Queue, "facts-root")
		if err != nil || !found || job.Kind != JobKindBuildRun {
			t.Fatalf("root=%+v %v", job, err)
		}
		var payload RunPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.RunID != run.ID {
			t.Fatal("unexpected root")
		}
		return run, job, payload
	}
	t.Run("two unchanged inputs share facts without leaf work", func(t *testing.T) {
		f, space := fixtureFor(t)
		baseline := buildEmbeddingRun(t, ctx, repo, queue, f, space, true)
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.AssetIDs[0])
		publishReuseDerivative(t, ctx, pool, f.AssetIDs[0], "", 0)
		run, root, payload := rootFor(t, f, space)
		result, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 0 || result.ReusedItems != 2 || !result.EnumerationComplete {
			t.Fatalf("expansion=%+v %v", result, err)
		}
		var leaves, members, facts, current, jobless int
		if err := pool.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM carlina.jobs WHERE kind='embedding.asset' AND payload->>'run_id'=$1),
 (SELECT count(*) FROM carlina.asset_embeddings successor JOIN carlina.asset_embeddings donor ON donor.run_id=$2::uuid AND donor.asset_id=successor.asset_id WHERE successor.run_id=$1::uuid AND successor.fact_id=donor.fact_id AND successor.embedding_id<>donor.embedding_id),
 (SELECT count(*) FROM carlina.embedding_facts WHERE library_id=$3::uuid),
 (SELECT count(*) FROM carlina.asset_embeddings member JOIN carlina.assets asset ON asset.asset_id=member.asset_id WHERE member.run_id=$1::uuid AND member.input_focal_revision=asset.focal_revision),
 (SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid AND job_id IS NULL AND state='succeeded' AND input_sha256 IS NOT NULL)`, run.ID, baseline.ID, f.LibraryID).Scan(&leaves, &members, &facts, &current, &jobless); err != nil {
			t.Fatal(err)
		}
		if leaves != 0 || members != 2 || facts != 2 || current != 2 || jobless != 2 {
			t.Fatalf("leaf=%d shared=%d facts=%d current=%d jobless=%d", leaves, members, facts, current, jobless)
		}
		got, err := repo.GetRun(ctx, f.UserID, run.ID)
		if err != nil || got.State != RunReady || got.SucceededItems != 2 || got.ReusedItems != 2 {
			t.Fatalf("run=%+v %v", got, err)
		}
		if _, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250); !errors.Is(err, ErrRunFenced) {
			t.Fatalf("replay=%v", err)
		}
		// Immutable origin focal/actor/processing tuple survive origin metadata GC.
		var originFocal int64
		var actor string
		var provenance []byte
		if err := pool.QueryRow(ctx, `SELECT origin_focal_revision,origin_actor_id::text,origin_processing_scope FROM carlina.embedding_facts WHERE origin_run_id=$1::uuid AND asset_id=$2::uuid`, baseline.ID, f.AssetIDs[0]).Scan(&originFocal, &actor, &provenance); err != nil {
			t.Fatal(err)
		}
		if originFocal != 1 || actor != f.UserID || !strings.Contains(string(provenance), "source_attachment_generation") {
			t.Fatal("origin proof was rewritten or lost")
		}
		for _, statement := range []string{
			`UPDATE carlina.embedding_facts SET embedding='[0,0]'::vector WHERE origin_run_id=$1::uuid`,
			`DELETE FROM carlina.embedding_facts WHERE origin_run_id=$1::uuid`,
			`UPDATE carlina.asset_embeddings SET fact_id=gen_random_uuid() WHERE run_id=$1::uuid`,
		} {
			_, err := pool.Exec(ctx, statement, baseline.ID)
			assertSearchResultSQLState(t, err, "55000")
		}
		if _, err := repo.ActivateRun(ctx, f.UserID, run.ID, "facts-successor-select"); err != nil {
			t.Fatal(err)
		}
		purgeReuseRun(t, ctx, repo, queue, f, baseline.ID)
		for range 3 {
			if _, err := repo.ReconcileCPUMaintenance(ctx, 100); err != nil {
				t.Fatal(err)
			}
		}
		var oldItems, oldJobs, remainingFacts int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid),(SELECT count(*) FROM carlina.jobs WHERE queue='embedding' AND payload->>'run_id'=$1::text),(SELECT count(*) FROM carlina.embedding_facts WHERE library_id=$2::uuid)`, baseline.ID, f.LibraryID).Scan(&oldItems, &oldJobs, &remainingFacts); err != nil {
			t.Fatal(err)
		}
		if oldItems != 0 || oldJobs != 0 || remainingFacts != 2 {
			t.Fatalf("origin cleanup items=%d jobs=%d facts=%d", oldItems, oldJobs, remainingFacts)
		}
		scope, err := repo.ActiveRunForLibrary(ctx, f.UserID, f.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		v := make([]float32, 128)
		v[0] = 1
		if results, err := repo.SearchExact(ctx, f.UserID, scope, v, 10); err != nil || len(results) != 2 {
			t.Fatalf("search after origin purge=%d %v", len(results), err)
		}
		if err := repo.CompleteAsset(ctx, jobs.Lease{JobID: root.ID, WorkerID: root.LeaseOwner, Token: root.LeaseToken}, AssetPayload{RunID: baseline.ID, GenerationToken: payload.GenerationToken, AssetID: f.AssetIDs[0], RevisionID: f.RevisionIDs[0]}, 0, strings.Repeat("a", 64), v); err == nil {
			t.Fatal("stale origin worker published")
		}
	})
	t.Run("one new photo queues only one computation", func(t *testing.T) {
		f, space := fixtureFor(t)
		buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
		asset, revision := cloneReuseAsset(t, ctx, pool, f.AssetIDs[0])
		f.AssetIDs = append(f.AssetIDs, asset)
		f.RevisionIDs = append(f.RevisionIDs, revision)
		run, root, payload := rootFor(t, f, space)
		result, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 1 || result.ReusedItems != 2 {
			t.Fatalf("mixed=%+v %v", result, err)
		}
		job, found, err := queue.Claim(ctx, Queue, "facts-new-photo")
		if err != nil || !found || job.Kind != JobKindEmbedAsset {
			t.Fatalf("leaf=%+v %v", job, err)
		}
		completeEmbeddingJob(t, ctx, repo, f, job)
		got, err := repo.GetRun(ctx, f.UserID, run.ID)
		if err != nil || got.SucceededItems != 3 || got.ReusedItems != 2 {
			t.Fatalf("mixed run=%+v %v", got, err)
		}
	})
	for _, fence := range []string{"cancel", "expired", "wrong lease", "revision", "focal", "actor"} {
		t.Run("root fence "+fence, func(t *testing.T) {
			f, space := fixtureFor(t)
			buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
			run, root, payload := rootFor(t, f, space)
			lease := root.CurrentLease()
			want := jobs.ErrLeaseLost
			switch fence {
			case "cancel":
				if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-cancel"); err != nil {
					t.Fatal(err)
				}
				want = ErrRunFenced
			case "expired":
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, root.ID)
			case "wrong lease":
				lease.Token = "00000000-0000-4000-8000-000000000001"
			case "actor":
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.LibraryID, f.UserID)
				want = ErrRunFenced
			case "revision":
				replaceReuseRevision(t, ctx, pool, f.AssetIDs[0])
				want = nil
			case "focal":
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.AssetIDs[0])
				want = nil
			}
			result, err := repo.ExpandRun(ctx, lease, payload, 250)
			if want != nil {
				if !errors.Is(err, want) {
					t.Fatalf("fence=%s result=%+v err=%v want=%v", fence, result, err, want)
				}
			} else {
				if err != nil || result.ReusedItems != 1 || result.CreatedItems != 1 {
					t.Fatalf("changed target=%+v %v", result, err)
				}
			}
			var members int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, run.ID).Scan(&members); err != nil {
				t.Fatal(err)
			}
			if want != nil && members != 0 {
				t.Fatal("fenced root published")
			}
			if fence == "actor" {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.LibraryID, f.UserID)
			}
			if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-fence-cleanup"); err != nil {
				t.Fatal(err)
			}
			if _, err := queue.ReapExpiredJobs(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("fact and member publication seals reject unproven input", func(t *testing.T) {
		f, space := fixtureFor(t)
		baseline := buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
		run, leaves := expandEmbeddingRun(t, ctx, repo, queue, f, space, false)
		job := leaves[0]
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.BeginAsset(ctx, job.CurrentLease(), payload); err != nil {
			t.Fatal(err)
		}
		_, err := pool.Exec(ctx, `UPDATE carlina.embedding_run_items SET state='succeeded',finished_at=clock_timestamp() WHERE run_id=$1::uuid AND asset_id=$2::uuid`, run.ID, payload.AssetID)
		assertSearchResultSQLState(t, err, "23514")
		var factID string
		if err := pool.QueryRow(ctx, `SELECT fact_id::text FROM carlina.asset_embeddings WHERE run_id=$1::uuid AND asset_id=$2::uuid`, baseline.ID, payload.AssetID).Scan(&factID); err != nil {
			t.Fatal(err)
		}
		for _, mutation := range []string{`{"input_sha256":null}`, `{"input_byte_length":null}`, `{"origin_processing_scope":{}}`, `{"origin_actor_id":"00000000-0000-4000-8000-000000000001"}`, `{"origin_runtime_generation":1}`, `{"provider_config_digest":"0000000000000000000000000000000000000000000000000000000000000000"}`, `{"origin_lease_token":"00000000-0000-4000-8000-000000000001"}`} {
			_, err := pool.Exec(ctx, `INSERT INTO carlina.embedding_facts SELECT (jsonb_populate_record(NULL::carlina.embedding_facts,to_jsonb(fact)||jsonb_build_object(
 'fact_id',gen_random_uuid(),'origin_run_id',$2::uuid,'origin_job_id',$3::uuid,'origin_lease_token',$4::uuid)||$5::jsonb)).*
 FROM carlina.embedding_facts fact WHERE fact.fact_id=$1::uuid`, factID, run.ID, job.ID, job.LeaseToken, mutation)
			assertSearchResultSQLState(t, err, "23514")
		}
		for _, wrongFact := range []bool{false, true} {
			_, err := pool.Exec(ctx, `INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision,reused_from_run_id)
 SELECT item.run_id,item.library_id,item.space_id,item.asset_id,item.revision_id,donor.dimension,donor.fact_id,$3::uuid,
 CASE WHEN $5 THEN $4::uuid ELSE gen_random_uuid() END,0,item.input_sha256,item.input_byte_length,item.input_focal_revision,donor.run_id
 FROM carlina.embedding_run_items item JOIN carlina.asset_embeddings donor ON donor.run_id=$6::uuid AND ((NOT $5 AND donor.asset_id=item.asset_id) OR ($5 AND donor.asset_id<>item.asset_id))
 WHERE item.run_id=$1::uuid AND item.asset_id=$2::uuid`, run.ID, payload.AssetID, job.ID, job.LeaseToken, wrongFact, baseline.ID)
			assertSearchResultSQLState(t, err, "23514")
		}
		if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-seal-cleanup"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("retired history preserves live leases then drains expired cancellation", func(t *testing.T) {
		f, space := fixtureFor(t)
		run, leaves := expandEmbeddingRun(t, ctx, repo, queue, f, space, false)
		var payload AssetPayload
		if err := json.Unmarshal(leaves[0].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		var unrelated string
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,result,finished_at) VALUES('media','media.synthetic',jsonb_build_object('run_id',$1::text),'succeeded','{}',clock_timestamp()) RETURNING job_id::text`, run.ID).Scan(&unrelated); err != nil {
			t.Fatal(err)
		}
		purgeReuseRun(t, ctx, repo, queue, f, run.ID)
		if _, err := repo.ReconcileCPUMaintenance(ctx, 100); err != nil {
			t.Fatal(err)
		}
		var live, items int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.jobs WHERE queue='embedding' AND kind='embedding.asset' AND payload->>'run_id'=$1::text AND state='running' AND cancel_requested_at IS NOT NULL AND lease_expires_at>clock_timestamp()),(SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid)`, run.ID).Scan(&live, &items); err != nil {
			t.Fatal(err)
		}
		if live != 2 || items != 2 {
			t.Fatalf("live metadata lost: live=%d items=%d", live, items)
		}
		for _, job := range leaves {
			mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid AND state='running' AND cancel_requested_at IS NOT NULL`, job.ID)
		}
		for range 3 {
			if _, err := repo.ReconcileCPUMaintenance(ctx, 100); err != nil {
				t.Fatal(err)
			}
		}
		var jobsLeft, itemsLeft int
		var other bool
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.jobs WHERE queue='embedding' AND payload->>'run_id'=$1::text),(SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid),EXISTS(SELECT 1 FROM carlina.jobs WHERE job_id=$2::uuid)`, run.ID, unrelated).Scan(&jobsLeft, &itemsLeft, &other); err != nil {
			t.Fatal(err)
		}
		if jobsLeft != 0 || itemsLeft != 0 || !other {
			t.Fatalf("expired drain jobs=%d items=%d unrelated=%t", jobsLeft, itemsLeft, other)
		}
		if _, err := repo.BeginAsset(ctx, leaves[0].CurrentLease(), payload); !errors.Is(err, ErrRunFenced) {
			t.Fatalf("late leaf after metadata GC=%v", err)
		}
		if _, err := queue.AcknowledgeCancellation(ctx, leaves[0].CurrentLease()); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("deleted job acknowledgement=%v", err)
		}
		if _, err := repo.WakeReadyInputs(ctx, 100); err != nil {
			t.Fatalf("idle reconciliation after leaf metadata GC=%v", err)
		}
	})
	for _, order := range []string{"adoption first", "purge first"} {
		t.Run("purge adoption serialization "+order, func(t *testing.T) {
			f, space := fixtureFor(t)
			donor := buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
			run, root, payload := rootFor(t, f, space)
			blocker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(ctx) //nolint:errcheck
			blockedRun := run.ID
			if order == "purge first" {
				blockedRun = donor.ID
			}
			var blockerPID int
			if err := blocker.QueryRow(ctx, `SELECT pg_backend_pid() FROM carlina.embedding_runs WHERE run_id=$1::uuid FOR UPDATE`, blockedRun).Scan(&blockerPID); err != nil {
				t.Fatal(err)
			}
			expansion := make(chan struct {
				result ExpansionResult
				err    error
			}, 1)
			purge := make(chan error, 1)
			expand := func() {
				result, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
				expansion <- struct {
					result ExpansionResult
					err    error
				}{result, err}
			}
			remove := func() { _, err := repo.PurgeRun(ctx, f.UserID, donor.ID, "facts-race"); purge <- err }
			if order == "adoption first" {
				go expand()
			} else {
				go remove()
			}
			firstPID := waitSharedFactBlock(t, ctx, repo, blockerPID)
			if order == "adoption first" {
				go remove()
			} else {
				go expand()
			}
			waitSharedFactBlock(t, ctx, repo, firstPID)
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			got := <-expansion
			if got.err != nil {
				t.Fatal(got.err)
			}
			if err := <-purge; err != nil {
				t.Fatal(err)
			}
			if order == "adoption first" {
				if got.result.ReusedItems != 2 || got.result.CreatedItems != 0 {
					t.Fatalf("adoption result=%+v", got.result)
				}
			} else {
				if got.result.ReusedItems != 0 || got.result.CreatedItems != 2 {
					t.Fatalf("purge result=%+v", got.result)
				}
			}
			finishReusePurge(t, ctx, repo, queue)
			var count int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_facts WHERE library_id=$1::uuid`, f.LibraryID).Scan(&count); err != nil {
				t.Fatal(err)
			}
			expected := 0
			if order == "adoption first" {
				expected = 2
			}
			if count != expected {
				t.Fatalf("purge facts=%d want=%d", count, expected)
			}
			if order == "purge first" {
				if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-race-cleanup"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Run("root cancellation while waiting cannot publish", func(t *testing.T) {
		f, space := fixtureFor(t)
		buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
		run, root, payload := rootFor(t, f, space)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM carlina.embedding_runs WHERE run_id=$1::uuid FOR UPDATE`, run.ID).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250); done <- err }()
		waitSharedFactBlock(t, ctx, repo, pid)
		if _, err := queue.RequestCancellation(ctx, root.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("cancelled root=%v", err)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, run.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatal("cancelled root published")
		}
		if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-cancel-cleanup"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("source purpose cutover excludes only stale source sharing", func(t *testing.T) {
		work := prepareSourceAuthorityEmbeddingWork(t, ctx, pool, "facts.src."+suffix)
		completeEmbeddingJob(t, ctx, work.repository, work.fixture, work.sourceJob)
		finishAuthorityManagedEmbedding(t, ctx, work)
		run, root, payload := rootFor(t, work.fixture, work.run.Space.ID)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		var pid int
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, work.authority.SourceGrantID).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct {
			result ExpansionResult
			err    error
		}, 1)
		go func() {
			result, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
			done <- struct {
				result ExpansionResult
				err    error
			}{result, err}
		}()
		waitSharedFactBlock(t, ctx, repo, pid)
		advanceEmbeddingPurposeTx(t, ctx, tx, work, "")
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		result := <-done
		if result.err != nil || result.result.ReusedItems != 1 || result.result.CreatedItems != 0 {
			t.Fatalf("purpose cutover=%+v %v", result.result, result.err)
		}
		got, err := repo.GetRun(ctx, work.fixture.UserID, run.ID)
		if err != nil || got.SucceededItems != 1 || got.SkippedItems != 1 {
			t.Fatalf("purpose accounting=%+v %v", got, err)
		}
	})

	for _, valid := range []bool{true, false} {
		name := "validated current runtime"
		if !valid {
			name = "mismatched runtime definitions"
		}
		t.Run(name, func(t *testing.T) {
			f, space := fixtureFor(t)
			baseline := buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
			run, root, payload := rootFor(t, f, space)
			var generation int64
			var digest string
			if err := pool.QueryRow(ctx, `SELECT embedding_manifest_generation,embedding_manifest_digest FROM carlina.installation WHERE singleton`).Scan(&generation, &digest); err != nil {
				t.Fatal(err)
			}
			if !valid {
				generation += 100
			}
			activateRuntimeForSearchTest(t, ctx, pool, f.UserID, generation, digest)
			defer resetRuntimeActivationForSearchTest(t, ctx, pool)
			if valid {
				mustSearchAuthorityExec(t, ctx, pool, `INSERT INTO carlina.embedding_run_items(run_id,library_id,space_id,generation_token,asset_id,revision_id,source_attachment_generation,processing_eligible)
 SELECT run.run_id,run.library_id,run.space_id,run.generation_token,asset.asset_id,asset.current_revision_id,asset.source_attachment_generation,true
 FROM carlina.embedding_runs run JOIN carlina.assets asset ON asset.library_id=run.library_id WHERE run.run_id=$1::uuid AND asset.asset_id=$2::uuid`, run.ID, f.AssetIDs[0])
				_, err := pool.Exec(ctx, `INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision,reused_from_run_id)
 SELECT $1::uuid,library_id,space_id,asset_id,revision_id,dimension,fact_id,$3::uuid,$4::uuid,0,input_sha256,input_byte_length,input_focal_revision,run_id FROM carlina.asset_embeddings WHERE run_id=$2::uuid AND asset_id=$5::uuid`, run.ID, baseline.ID, root.ID, root.LeaseToken, f.AssetIDs[0])
				assertSearchResultSQLState(t, err, "23514")
			}
			result, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
			if err != nil {
				t.Fatal(err)
			}
			if valid {
				var count int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid AND publication_runtime_generation=$2`, run.ID, generation).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if result.ReusedItems != 2 || result.CreatedItems != 0 || count != 2 {
					t.Fatalf("validated reuse=%+v generations=%d", result, count)
				}
			} else {
				if result.ReusedItems != 0 || result.CreatedItems != 2 {
					t.Fatalf("invalid definitions shared=%+v", result)
				}
				if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-invalid-runtime-cleanup"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Run("unavailable provider defers ordinary leaf work", func(t *testing.T) {
		f, space := fixtureFor(t)
		buildEmbeddingRun(t, ctx, repo, queue, f, space, false)
		run, root, payload := rootFor(t, f, space)
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles p SET state='unavailable',config_digest=repeat('c',64) FROM carlina.embedding_spaces s WHERE s.space_id=$1::uuid AND s.provider_id=p.provider_id`, space)
		result, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.ReusedItems != 0 || result.CreatedItems != 2 {
			t.Fatalf("unavailable=%+v %v", result, err)
		}
		if _, err := repo.CancelRun(ctx, f.UserID, run.ID, "facts-unavailable-cleanup"); err != nil {
			t.Fatal(err)
		}
	})

}

// A scoped, trigger-valid synthetic publication helper for tests that exercise
// reads rather than a provider. No historical or NULL input witness is blessed.
func publishSyntheticEmbeddingFactTx(t *testing.T, ctx context.Context, tx pgx.Tx, runID, assetID, vector string) {
	t.Helper()
	_, err := tx.Exec(ctx, `WITH fact AS(INSERT INTO carlina.embedding_facts(library_id,space_id,asset_id,revision_id,dimension,embedding,input_sha256,input_byte_length,origin_focal_revision,
 origin_run_id,origin_job_id,origin_lease_token,origin_runtime_generation,provider_config_digest,derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,origin_actor_id,origin_processing_scope)
 SELECT item.library_id,item.space_id,item.asset_id,item.revision_id,run.dimension,$3::vector,item.input_sha256,item.input_byte_length,item.input_focal_revision,
 item.run_id,item.job_id,job.lease_token,installation.runtime_configuration_activation_generation,provider.config_digest,
 run.derivative_policy_id,run.derivative_policy_binding_id,run.derivative_policy_binding_generation,run.derivative_policy_definition_digest,run.created_by,carlina.embedding_fact_processing_origin(item.run_id,item.asset_id)
 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id JOIN carlina.jobs job ON job.job_id=item.job_id
 JOIN carlina.embedding_spaces space ON space.space_id=item.space_id JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id CROSS JOIN carlina.installation installation
 WHERE item.run_id=$1::uuid AND item.asset_id=$2::uuid AND installation.singleton RETURNING *)
 INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision)
 SELECT origin_run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,origin_job_id,origin_lease_token,origin_runtime_generation,input_sha256,input_byte_length,origin_focal_revision FROM fact`, runID, assetID, vector)
	if err != nil {
		t.Fatal(err)
	}
}

// Observe actual PostgreSQL blocking; time is only the bounded failure deadline.
func waitSharedFactBlock(t *testing.T, ctx context.Context, repo *Repository, blockerPID int) int {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var pid int
		err := repo.pool.QueryRow(ctx, `SELECT pid FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)) ORDER BY pid LIMIT 1`, blockerPID).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected PostgreSQL interleaving did not block")
	return 0
}
