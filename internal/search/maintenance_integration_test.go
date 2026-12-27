//go:build integration

package search

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// All inputs, vectors and clock advances in this protocol are synthetic.
// No object reads, provider/model calls, or remote Nextcloud access occur here.
func TestCPUMaintenancePostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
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
	fixtureFor := func(t *testing.T) (embeddingFixture, string, Run) {
		t.Helper()
		fixture := insertEmbeddingFixture(t, ctx, pool, "cpu."+hexDigest(suffix + t.Name())[:14])
		t.Cleanup(func() { cleanupCPUMaintenanceFixture(t, repo, fixture) })
		spaceID := syncCPUMaintenanceFixture(t, ctx, repo, pool)
		baseline := buildCPUMaintenanceFixture(t, ctx, repo, queue, fixture, spaceID, true)
		return fixture, spaceID, baseline
	}
	enable := func(t *testing.T, fixture embeddingFixture, baseline Run) CPUMaintenance {
		t.Helper()
		m, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, FromRunID: baseline.ID, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	status := func(t *testing.T, fixture embeddingFixture) CPUMaintenance {
		t.Helper()
		m, err := repo.GetCPUMaintenance(ctx, fixture.UserID, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	reconcile := func(t *testing.T) {
		t.Helper()
		if _, err := repo.ReconcileCPUMaintenance(ctx, 100); err != nil {
			t.Fatal(err)
		}
	}
	pause := func(t *testing.T, fixture embeddingFixture) {
		t.Helper()
		m := status(t, fixture)
		if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, ExpectedGeneration: m.Generation}); err != nil {
			t.Fatal(err)
		}
	}
	forceCheck := func(t *testing.T, libraryID string) {
		t.Helper()
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_cpu_maintenance SET next_check_at=clock_timestamp()-interval '1 second' WHERE library_id=$1::uuid`, libraryID)
	}
	forceStart := func(t *testing.T, libraryID string) {
		t.Helper()
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_cpu_maintenance SET pending_since=clock_timestamp()-interval '6 minutes',quiet_since=clock_timestamp()-interval '31 seconds',last_start_at=clock_timestamp()-interval '6 minutes',next_check_at=clock_timestamp()-interval '1 second' WHERE library_id=$1::uuid`, libraryID)
	}
	countRuns := func(t *testing.T, libraryID string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_runs WHERE library_id=$1::uuid`, libraryID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("off enable CAS authority and idle coalescing", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		m := status(t, fixture)
		if m.State != "off" || m.Generation != 0 || m.Enabled || m.NextUpdateAt != nil {
			t.Fatalf("absent=%+v", m)
		}
		m = enable(t, fixture, baseline)
		if !m.Enabled || m.Generation != 1 || m.State != "batching" {
			t.Fatalf("enable=%+v", m)
		}
		var pending, quiet, poll time.Time
		var last *time.Time
		if err := pool.QueryRow(ctx, `SELECT pending_since,quiet_since,last_start_at,next_check_at FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&pending, &quiet, &last, &poll); err != nil {
			t.Fatal(err)
		}
		if want := maintenanceReadyAt(pending, quiet, last); m.NextUpdateAt == nil || !m.NextUpdateAt.Equal(want) || m.NextUpdateAt.Equal(poll) {
			t.Fatalf("batch ETA=%v want %s, poll %s", m.NextUpdateAt, want, poll)
		}
		_, err = pool.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET processing_scope_digest=NULL WHERE library_id=$1::uuid`, fixture.LibraryID)
		assertSearchResultSQLState(t, err, "23514")

		if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, ExpectedGeneration: 0}); !errors.Is(err, ErrConflict) {
			t.Fatalf("CAS=%v", err)
		}
		reconcile(t)
		before := countRuns(t, fixture.LibraryID)
		if before != 1 {
			t.Fatal("catch-up did not coalesce")
		}
		if checked, err := repo.ReconcileCPUMaintenance(ctx, 100); err != nil || checked != 0 {
			t.Fatalf("poll throttle=%d %v", checked, err)
		}
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m = status(t, fixture)
		if m.State != "building" || m.CurrentRunID == "" || m.NextUpdateAt != nil || countRuns(t, fixture.LibraryID) != 2 {
			t.Fatalf("dispatch=%+v", m)
		}
		finishCPUMaintenanceRun(t, ctx, repo, queue, fixture, m.CurrentRunID)
		forceCheck(t, fixture.LibraryID)
		reconcile(t)
		var jobsBefore, jobsAfter, vectorsBefore, vectorsAfter int
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.jobs),(SELECT count(*) FROM carlina.asset_embeddings)`).Scan(&jobsBefore, &vectorsBefore); err != nil {
			t.Fatal(err)
		}
		forceCheck(t, fixture.LibraryID)
		reconcile(t)
		if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.jobs),(SELECT count(*) FROM carlina.asset_embeddings)`).Scan(&jobsAfter, &vectorsAfter); err != nil {
			t.Fatal(err)
		}
		if jobsBefore != jobsAfter || vectorsBefore != vectorsAfter || countRuns(t, fixture.LibraryID) != 2 || status(t, fixture).State != "watching" || status(t, fixture).NextUpdateAt != nil {
			t.Fatal("idle tick churned durable work")
		}
		var stranger string
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,'Synthetic outsider') RETURNING user_id::text`, "cpu.out."+suffix).Scan(&stranger); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.GetCPUMaintenance(ctx, stranger, fixture.LibraryID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("management read=%v", err)
		}
		if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: stranger, ExpectedGeneration: 1}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("management write=%v", err)
		}
		pause(t, fixture)
		assertReuseActiveRun(t, ctx, repo, fixture, m.CurrentRunID)
	})
	t.Run("reject custom and cloud baselines", func(t *testing.T) {
		fixture := insertEmbeddingFixture(t, ctx, pool, "cpu.reject."+suffix)
		for _, kind := range []ProviderKind{ProviderOpenCLIP, ProviderOpenAIMultimodal} {
			key := "cpu.custom." + string(kind) + suffix
			spaces, err := repo.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{{Key: key, Kind: kind, DisplayName: "Synthetic custom", ConfigDigest: hexDigest(key), Capabilities: json.RawMessage(`{"image":true,"text":true}`)}}, []SpaceDefinition{{ProviderKey: key, Key: key, Version: 1, DisplayName: "Synthetic custom", ModelID: "custom", ModelRevision: "custom", Dimension: 128, NativeDimension: 128, AdapterContract: "test-v1", PreprocessingDigest: hexDigest(key + "pre"), InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: hexDigest(key + "space")}})
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.RecordSpaceProbe(ctx, 0, spaces[0].ID, hexDigest(key), hexDigest(key+"space"), true); err != nil {
				t.Fatal(err)
			}
			baseline := buildEmbeddingRun(t, ctx, repo, queue, fixture, spaces[0].ID, true)
			if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, FromRunID: baseline.ID, Enabled: true}); !errors.Is(err, ErrConflict) {
				t.Fatalf("custom/cloud enable=%v", err)
			}
		}
	})
	t.Run("pending during build survives restart and minimum interval", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m := status(t, fixture)
		assetJobs := expandCPUMaintenanceRun(t, ctx, repo, queue, m.CurrentRunID)
		// The run has listed its photos, so this one needs the next run.
		cloneReuseAsset(t, ctx, pool, fixture.AssetIDs[0])
		forceCheck(t, fixture.LibraryID)
		reconcile(t)
		if countRuns(t, fixture.LibraryID) != 2 {
			t.Fatal("overlapping automatic build")
		}
		restarted, err := NewRepository(pool, queue)
		if err != nil {
			t.Fatal(err)
		}
		completeCPUMaintenanceJobs(t, ctx, restarted, fixture, assetJobs)
		forceCheck(t, fixture.LibraryID)
		if _, err := restarted.ReconcileCPUMaintenance(ctx, 100); err != nil {
			t.Fatal(err)
		}
		if countRuns(t, fixture.LibraryID) != 2 {
			t.Fatal("minimum interval ignored")
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_cpu_maintenance SET quiet_since=clock_timestamp()-interval '31 seconds',pending_since=clock_timestamp()-interval '1 minute',last_start_at=clock_timestamp()-interval '6 minutes',next_check_at=clock_timestamp()-interval '1 second' WHERE library_id=$1::uuid`, fixture.LibraryID)
		reconcile(t)
		if countRuns(t, fixture.LibraryID) != 3 {
			t.Fatal("pending change lost across restart")
		}
		pause(t, fixture)
	})
	t.Run("changed photos start one run", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		check := func() CPUMaintenance {
			t.Helper()
			forceCheck(t, fixture.LibraryID)
			reconcile(t)
			return status(t, fixture)
		}
		runNow := func() []jobs.Job {
			t.Helper()
			forceStart(t, fixture.LibraryID)
			reconcile(t)
			return expandCPUMaintenanceRun(t, ctx, repo, queue, status(t, fixture).CurrentRunID)
		}
		idle := func(why string) {
			t.Helper()
			before := countRuns(t, fixture.LibraryID)
			// Without the waiting times a run would start at once.
			mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_cpu_maintenance SET last_start_at=clock_timestamp()-interval '6 minutes' WHERE library_id=$1::uuid`, fixture.LibraryID)
			for range 2 {
				if got := check(); got.State != "watching" || got.NextUpdateAt != nil {
					t.Fatalf("%s: %+v", why, got)
				}
			}
			if countRuns(t, fixture.LibraryID) != before {
				t.Fatalf("%s: started another run", why)
			}
		}
		found := func() map[string]bool {
			t.Helper()
			scope, err := repo.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
			if err != nil {
				t.Fatal(err)
			}
			vector := make([]float32, 768)
			vector[0] = 1
			results, err := repo.SearchExact(ctx, fixture.UserID, scope, vector, 10)
			if err != nil {
				t.Fatal(err)
			}
			assets := make(map[string]bool, len(results))
			for _, result := range results {
				assets[result.AssetID] = true
			}
			return assets
		}
		completeCPUMaintenanceJobs(t, ctx, repo, fixture, runNow())
		idle("nothing changed")

		added, _ := cloneReuseAsset(t, ctx, pool, fixture.AssetIDs[0])
		first := check()
		if first.State != "batching" || first.NextUpdateAt == nil {
			t.Fatalf("a new photo with a finished preview was not noticed: %+v", first)
		}
		if again := check(); !again.NextUpdateAt.Equal(*first.NextUpdateAt) {
			t.Fatalf("the same photo moved the start from %s to %s", first.NextUpdateAt, again.NextUpdateAt)
		}
		broken, _ := cloneReuseAsset(t, ctx, pool, fixture.AssetIDs[0])
		if more := check(); !more.NextUpdateAt.After(*first.NextUpdateAt) {
			t.Fatalf("another photo did not move the start from %s", first.NextUpdateAt)
		}
		// One of the two cannot be indexed. That must not start run after run.
		for _, job := range runNow() {
			var payload AssetPayload
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.AssetID != broken {
				completeCPUMaintenanceJobs(t, ctx, repo, fixture, []jobs.Job{job})
				continue
			}
			if _, err := repo.BeginAsset(ctx, job.CurrentLease(), payload); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.FailAsset(ctx, job.CurrentLease(), payload, jobs.Failure{Code: "embedding.synthetic_failure", Message: "Synthetic fixture failure"}); err != nil {
				t.Fatal(err)
			}
		}
		idle("a photo that cannot be indexed")
		if assets := found(); !assets[added] || assets[broken] || len(assets) != 3 {
			t.Fatalf("search finds %v, want the new photo %s and not %s", assets, added, broken)
		}

		// A deleted photo leaves the index without anybody asking.
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, statement := range []string{
			`SET LOCAL session_replication_role=replica`,
			`UPDATE carlina.assets SET state='purged',trashed_at=clock_timestamp(),purged_at=clock_timestamp() WHERE asset_id='` + added + `'`,
		} {
			if _, err := tx.Exec(ctx, statement); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if got := check(); got.State != "batching" {
			t.Fatalf("a deleted photo was not noticed: %+v", got)
		}
		completeCPUMaintenanceJobs(t, ctx, repo, fixture, runNow())
		idle("a deleted photo that is out of the index")
		finishReusePurge(t, ctx, repo, queue) // the oldest of the three runs
		var vectors int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings embedding JOIN carlina.library_embedding_bindings USING(run_id) WHERE asset_id=$1::uuid`, added).Scan(&vectors); err != nil || vectors != 0 {
			t.Fatalf("vectors of the deleted photo in the active index=%d error=%v", vectors, err)
		}
		pause(t, fixture)
	})
	t.Run("concurrent reconcilers start one run", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		forceStart(t, fixture.LibraryID)
		var group sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			group.Add(1)
			go func() { defer group.Done(); _, err := repo.ReconcileCPUMaintenance(ctx, 100); errs <- err }()
		}
		group.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if countRuns(t, fixture.LibraryID) != 2 {
			t.Fatal("concurrent dispatch duplicated a run")
		}
		pause(t, fixture)
	})

	t.Run("CPU pause fences root sharing", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m := status(t, fixture)
		root, found, err := queue.Claim(ctx, Queue, "cpu-paused-root")
		if err != nil || !found || root.Kind != JobKindBuildRun {
			t.Fatalf("root=%+v %v", root, err)
		}
		var payload RunPayload
		if err := json.Unmarshal(root.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		pause(t, fixture)
		if _, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250); !errors.Is(err, ErrRunFenced) && !errors.Is(err, jobs.ErrCancellationRequested) {
			t.Fatalf("paused root=%v", err)
		}
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, m.CurrentRunID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatal("paused CPU root published")
		}
		if _, err := queue.AcknowledgeCancellation(ctx, root.CurrentLease()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("pause fences in-flight egress and publication", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m := status(t, fixture)
		// This scenario exercises in-flight leaf work; changed inputs require leaves.
		for _, assetID := range fixture.AssetIDs {
			publishReuseDerivative(t, ctx, pool, assetID, hexDigest(t.Name()+assetID), 64)
		}
		assetJobs := expandCPUMaintenanceRun(t, ctx, repo, queue, m.CurrentRunID)
		var payload AssetPayload
		if err := json.Unmarshal(assetJobs[0].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		input, err := repo.BeginAsset(ctx, assetJobs[0].CurrentLease(), payload)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ActivateRun(ctx, fixture.UserID, m.CurrentRunID, "invalid-running-selection"); !errors.Is(err, ErrRunNotReady) {
			t.Fatalf("invalid selection=%v", err)
		}
		if !status(t, fixture).Enabled {
			t.Fatal("invalid command paused maintenance")
		}
		pause(t, fixture)
		if err := repo.AuthorizeAssetEgress(ctx, assetJobs[0].CurrentLease(), payload); !errors.Is(err, ErrRunFenced) && !errors.Is(err, jobs.ErrCancellationRequested) {
			t.Fatalf("paused egress=%v", err)
		}
		vector := make([]float32, input.Space.Dimension)
		vector[0] = 1
		if err := repo.CompleteAsset(ctx, assetJobs[0].CurrentLease(), payload, 0, input.Space.ProviderConfigDigest, vector); !errors.Is(err, ErrRunFenced) && !errors.Is(err, jobs.ErrCancellationRequested) {
			t.Fatalf("paused publication=%v", err)
		}
		var vectors int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, m.CurrentRunID).Scan(&vectors); err != nil || vectors != 0 {
			t.Fatalf("paused vectors=%d %v", vectors, err)
		}
		assertReuseActiveRun(t, ctx, repo, fixture, baseline.ID)
	})
	for _, control := range []string{"build", "activate", "cancel automatic", "active purge", "unrelated cancel", "retained purge"} {
		t.Run("manual "+control, func(t *testing.T) {
			fixture, spaceID, baseline := fixtureFor(t)
			var unrelated Run
			if control == "retained purge" {
				unrelated = buildCPUMaintenanceFixture(t, ctx, repo, queue, fixture, spaceID, false)
			}
			if control == "unrelated cancel" {
				unrelated, err = repo.CreateRun(ctx, CreateRunRequest{LibraryID: fixture.LibraryID, CreatedBy: fixture.UserID, SpaceID: spaceID, AllowManaged: true})
				if err != nil {
					t.Fatal(err)
				}

				if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, FromRunID: baseline.ID, Enabled: true}); !errors.Is(err, ErrConflict) {
					t.Fatalf("enable raced manual build: %v", err)
				}
				if got := status(t, fixture); got.Enabled || got.Generation != 0 || got.State != "off" || got.CurrentRunID != "" {
					t.Fatalf("refused enable changed intent: %+v", got)
				}
				if _, err := repo.CancelRun(ctx, fixture.UserID, unrelated.ID, "cancel-pending-before-enable"); err != nil {
					t.Fatal(err)
				}
			}
			enable(t, fixture, baseline)
			if control != "unrelated cancel" {
				forceStart(t, fixture.LibraryID)
				reconcile(t)
			}
			m := status(t, fixture)
			switch control {
			case "build":
				unrelated, err = repo.CreateRun(ctx, CreateRunRequest{LibraryID: fixture.LibraryID, CreatedBy: fixture.UserID, SpaceID: spaceID, AllowManaged: true})
			case "activate":
				_, err = repo.ActivateRun(ctx, fixture.UserID, baseline.ID, "manual-select")
			case "cancel automatic":
				_, err = repo.CancelRun(ctx, fixture.UserID, m.CurrentRunID, "manual-cancel-auto")
			case "active purge":
				_, err = repo.PurgeRun(ctx, fixture.UserID, baseline.ID, "manual-purge-active")
			case "unrelated cancel":
				_, err = repo.CancelRun(ctx, fixture.UserID, unrelated.ID, "manual-cancel-unrelated")
			case "retained purge":
				_, err = repo.PurgeInactiveRun(ctx, fixture.UserID, unrelated.ID, "manual-purge-retained")
			}
			if err != nil {
				t.Fatal(err)
			}
			got := status(t, fixture)
			keep := control == "unrelated cancel" || control == "retained purge"
			if got.Enabled != keep {
				t.Fatalf("manual %s=%+v", control, got)
			}
			if keep {
				pause(t, fixture)
			}
			if control == "build" {
				if _, err := repo.CancelRun(ctx, fixture.UserID, unrelated.ID, "cleanup-manual"); err != nil {
					t.Fatal(err)
				}
			}
			if control == "active purge" || control == "retained purge" {
				finishReusePurge(t, ctx, repo, queue)
			}
		})
	}
	t.Run("provider wait recovery and neutral queued-item defer", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		if err := repo.RecordSpaceProbe(ctx, 0, baseline.Space.ID, baseline.Space.ProviderConfigDigest, baseline.Space.DefinitionDigest, false); err != nil {
			t.Fatal(err)
		}
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m := status(t, fixture)
		if !m.Enabled || m.State != "waiting" || m.Reason != "provider_unavailable" || m.NextUpdateAt != nil || countRuns(t, fixture.LibraryID) != 1 {
			t.Fatalf("unavailable=%+v", m)
		}
		if err := repo.RecordSpaceProbe(ctx, 0, baseline.Space.ID, baseline.Space.ProviderConfigDigest, baseline.Space.DefinitionDigest, true); err != nil {
			t.Fatal(err)
		}
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m = status(t, fixture)
		// This scenario exercises in-flight leaf work; changed inputs require leaves.
		for _, assetID := range fixture.AssetIDs {
			publishReuseDerivative(t, ctx, pool, assetID, hexDigest(t.Name()+assetID), 64)
		}
		assetJobs := expandCPUMaintenanceRun(t, ctx, repo, queue, m.CurrentRunID)
		if err := repo.RecordSpaceProbe(ctx, 0, baseline.Space.ID, baseline.Space.ProviderConfigDigest, baseline.Space.DefinitionDigest, false); err != nil {
			t.Fatal(err)
		}
		var payload AssetPayload
		if err := json.Unmarshal(assetJobs[0].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.BeginAsset(ctx, assetJobs[0].CurrentLease(), payload); !errors.Is(err, ErrEmbeddingUnavailable) {
			t.Fatalf("known health=%v", err)
		}
		wrong := assetJobs[0].CurrentLease()
		wrong.Token = "00000000-0000-4000-8000-000000000001"
		if _, err := repo.DeferUnavailableAsset(ctx, wrong, payload); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("wrong deferral lease=%v", err)
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, assetJobs[0].ID)
		if _, err := repo.DeferAsset(ctx, assetJobs[0].CurrentLease(), payload); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("expired deferral lease=%v", err)
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()+interval '5 minutes' WHERE job_id=$1::uuid`, assetJobs[0].ID)
		job, err := repo.DeferUnavailableAsset(ctx, assetJobs[0].CurrentLease(), payload)
		if err != nil || job.State != jobs.StateQueued || job.FailureCount != 0 {
			t.Fatalf("neutral defer=%+v %v", job, err)
		}
		if err := json.Unmarshal(assetJobs[1].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		job, err = repo.DeferAsset(ctx, assetJobs[1].CurrentLease(), payload)
		if err != nil || job.State != jobs.StateQueued || job.FailureCount != 0 {
			t.Fatalf("pre-Begin configuration defer=%+v %v", job, err)
		}
		var unpublished int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, m.CurrentRunID).Scan(&unpublished); err != nil || unpublished != 0 {
			t.Fatalf("deferral published=%d %v", unpublished, err)
		}
		pause(t, fixture)
		if err := repo.RecordSpaceProbe(ctx, 0, baseline.Space.ID, baseline.Space.ProviderConfigDigest, baseline.Space.DefinitionDigest, true); err != nil {
			t.Fatal(err)
		}
	})
	for _, loss := range []string{"authorization", "cancelled", "failed"} {
		t.Run("pause on "+loss, func(t *testing.T) {
			fixture, _, baseline := fixtureFor(t)
			enable(t, fixture, baseline)
			forceStart(t, fixture.LibraryID)
			reconcile(t)
			m := status(t, fixture)
			want := "authorization_lost"
			switch loss {
			case "authorization":
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID)
			case "cancelled":
				want = "build_cancelled"
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				run, err := lockManagedRun(ctx, tx, m.CurrentRunID)
				if err != nil {
					t.Fatal(err)
				}
				if err := cancelMaintenanceRunTx(ctx, tx, run); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			case "failed":
				want = "build_failed"
				root, found, err := queue.Claim(ctx, Queue, "cpu-failing-fixture")
				if err != nil || !found {
					t.Fatal(err)
				}
				var payload RunPayload
				if err := json.Unmarshal(root.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.FailRun(ctx, root.CurrentLease(), payload, jobs.Failure{Code: "embedding.synthetic_failure", Message: "Synthetic fixture failure", Retryable: false}); err != nil {
					t.Fatal(err)
				}
			}
			forceCheck(t, fixture.LibraryID)
			reconcile(t)
			if loss == "authorization" {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.UserID)
			}
			got := status(t, fixture)
			if got.Enabled || got.Reason != want {
				t.Fatalf("loss %s=%+v", loss, got)
			}
			if loss == "failed" {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.jobs SET state='cancelled',cancel_requested_at=clock_timestamp(),finished_at=clock_timestamp() WHERE queue='embedding' AND payload->>'run_id'=$1 AND state='queued'`, m.CurrentRunID)
			}
		})
	}

	for _, outcome := range []string{"failed", "cancelled"} {
		t.Run("resume retires old "+outcome+" attempt", func(t *testing.T) {
			fixture, _, baseline := fixtureFor(t)
			enable(t, fixture, baseline)
			forceStart(t, fixture.LibraryID)
			reconcile(t)
			m := status(t, fixture)
			oldID := m.CurrentRunID
			if outcome == "cancelled" {
				if _, err := repo.CancelRun(ctx, fixture.UserID, oldID, "cpu-old-attempt"); err != nil {
					t.Fatal(err)
				}
			} else {
				root, found, err := queue.Claim(ctx, Queue, "cpu-old-failure")
				if err != nil || !found || root.Kind != JobKindBuildRun {
					t.Fatalf("failed root=%+v %v", root, err)
				}
				var payload RunPayload
				if err := json.Unmarshal(root.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.FailRun(ctx, root.CurrentLease(), payload, jobs.Failure{Code: "embedding.synthetic_failure", Message: "Synthetic fixture failure"}); err != nil {
					t.Fatal(err)
				}
				forceCheck(t, fixture.LibraryID)
				reconcile(t)
			}
			m = status(t, fixture)
			if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, FromRunID: baseline.ID, ExpectedGeneration: m.Generation, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			forceStart(t, fixture.LibraryID)
			reconcile(t)
			var state string
			if err := pool.QueryRow(ctx, `SELECT state FROM carlina.embedding_runs WHERE run_id=$1::uuid`, oldID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if state != "purging" {
				t.Fatalf("old %s attempt retained in %s", outcome, state)
			}
			finishReusePurge(t, ctx, repo, queue)
			for range 3 {
				reconcile(t)
			}
			var oldJobs, oldItems int
			if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.jobs WHERE queue='embedding' AND payload->>'run_id'=$1::text),(SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid)`, oldID).Scan(&oldJobs, &oldItems); err != nil {
				t.Fatal(err)
			}
			if oldJobs != 0 || oldItems != 0 {
				t.Fatalf("old attempt jobs=%d items=%d", oldJobs, oldItems)
			}
			pause(t, fixture)
		})
	}
	t.Run("retention owns only automatic inactive history", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		// Cleaned manual history is deliberately retained. It must not consume
		// the bounded candidate window used to prune old automatic headers.
		manualPurged := make([]string, 0, 10)
		for range 10 {
			manual := buildCPUMaintenanceFixture(t, ctx, repo, queue, fixture, baseline.Space.ID, false)
			manualPurged = append(manualPurged, manual.ID)
			purgeReuseRun(t, ctx, repo, queue, fixture, manual.ID)
			reconcile(t)
		}
		enable(t, fixture, baseline)
		sessionID := insertSearchResultSession(t, ctx, pool, fixture.UserID, "retention."+suffix)
		createScope := func(runID string, expired bool) string {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			var id string
			if err := tx.QueryRow(ctx, `INSERT INTO carlina.search_result_scopes(selector_digest,activation_generation,user_id,session_id,created_at,expires_at)
   VALUES($1,1,$2::uuid,$3::uuid,clock_timestamp()-interval '2 hours',CASE WHEN $4 THEN clock_timestamp()-interval '1 hour' ELSE clock_timestamp()+interval '1 hour' END) RETURNING result_id::text`, hexDigest(runID), fixture.UserID, sessionID, expired).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO carlina.search_result_scope_bindings(result_id,library_id,run_id,space_id,provider_id,provider_config_digest,space_definition_digest)
   SELECT $1::uuid,run.library_id,run.run_id,space.space_id,provider.provider_id,provider.config_digest,space.definition_digest
   FROM carlina.embedding_runs run JOIN carlina.embedding_spaces space ON space.space_id=run.space_id JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id WHERE run.run_id=$2::uuid`, id, runID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			return id
		}
		var protectedRun, protectedScope, expiredRun, expiredScope string
		var latest, firstRun, firstJob, firstToken string
		for round := range 55 {
			forceStart(t, fixture.LibraryID)
			reconcile(t)
			m := status(t, fixture)
			latest = m.CurrentRunID
			if firstRun == "" {
				firstRun = latest
				if err := pool.QueryRow(ctx, `SELECT root_job_id::text,generation_token::text FROM carlina.embedding_runs WHERE run_id=$1::uuid`, firstRun).Scan(&firstJob, &firstToken); err != nil {
					t.Fatal(err)
				}
			}
			finishCPUMaintenanceRun(t, ctx, repo, queue, fixture, latest)
			if round == 1 {
				protectedRun = latest
				protectedScope = createScope(latest, false)
			}
			if round == 2 {
				expiredRun = latest
				expiredScope = createScope(latest, true)
			}

			forceCheck(t, fixture.LibraryID)
			reconcile(t)
			var purging int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_runs WHERE library_id=$1::uuid AND state='purging'`, fixture.LibraryID).Scan(&purging); err != nil {
				t.Fatal(err)
			}
			for range purging {
				finishReusePurge(t, ctx, repo, queue)
			}
		}
		// Idle ticks reclaim terminal jobs/items and prune automatic headers only.
		for range 8 {
			reconcile(t)
		}
		var headers, oldItems, oldJobs int
		if err := pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM carlina.embedding_runs WHERE library_id=$1::uuid AND maintenance_generation IS NOT NULL AND state='purged'),
  (SELECT count(*) FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id WHERE run.library_id=$1::uuid AND run.state='purged'),
  (SELECT count(*) FROM carlina.jobs job JOIN carlina.embedding_runs run ON run.run_id::text=job.payload->>'run_id' WHERE run.library_id=$1::uuid AND run.state='purged' AND job.queue='embedding')`, fixture.LibraryID).Scan(&headers, &oldItems, &oldJobs); err != nil {
			t.Fatal(err)
		}
		if headers > 51 || oldItems != 0 || oldJobs != 0 {
			t.Fatalf("bounded history headers=%d items=%d jobs=%d", headers, oldItems, oldJobs)
		}
		var protected, liveScope, expiredHeader, expiredParent bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE run_id=$1::uuid),EXISTS(SELECT 1 FROM carlina.search_result_scopes WHERE result_id=$2::uuid),EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE run_id=$3::uuid),EXISTS(SELECT 1 FROM carlina.search_result_scopes WHERE result_id=$4::uuid)`, protectedRun, protectedScope, expiredRun, expiredScope).Scan(&protected, &liveScope, &expiredHeader, &expiredParent); err != nil {
			t.Fatal(err)
		}
		if !protected || !liveScope || expiredHeader || expiredParent {
			t.Fatalf("scope retention protected=%t live=%t expiredHeader=%t expiredScope=%t", protected, liveScope, expiredHeader, expiredParent)
		}
		var firstExists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE run_id=$1::uuid)`, firstRun).Scan(&firstExists); err != nil {
			t.Fatal(err)
		}
		if firstExists {
			t.Fatal("oldest unprotected automatic header was not pruned")
		}
		oldLease := jobs.Lease{JobID: firstJob, WorkerID: "old-gc-worker", Token: firstToken}
		if _, err := repo.ExpandRun(ctx, oldLease, RunPayload{RunID: firstRun, GenerationToken: firstToken}, 250); !errors.Is(err, ErrRunFenced) {
			t.Fatalf("late root after header GC=%v", err)
		}
		if _, err := queue.AcknowledgeCancellation(ctx, oldLease); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("late queue acknowledgement after GC=%v", err)
		}
		if _, err := repo.WakeReadyInputs(ctx, 100); err != nil {
			t.Fatalf("idle reconciliation after header GC=%v", err)
		}
		var retainedManual int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_runs WHERE run_id=ANY($1::uuid[]) AND maintenance_generation IS NULL AND state='purged'`, manualPurged).Scan(&retainedManual); err != nil {
			t.Fatal(err)
		}
		if retainedManual != 10 {
			t.Fatalf("manual purged headers retained=%d want10", retainedManual)
		}
		var automatic, manual int
		if err := pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE maintenance_generation IS NOT NULL AND state IN ('ready','ready_partial')),count(*) FILTER(WHERE maintenance_generation IS NULL AND state IN ('ready','ready_partial')) FROM carlina.embedding_runs WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&automatic, &manual); err != nil {
			t.Fatal(err)
		}
		if automatic != 2 || manual != 1 {
			t.Fatalf("retention automatic=%d manual=%d", automatic, manual)
		}
		assertReuseActiveRun(t, ctx, repo, fixture, latest)
		scope, err := repo.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		v := make([]float32, 768)
		v[0] = 1
		if results, err := repo.SearchExact(ctx, fixture.UserID, scope, v, 10); err != nil || len(results) != 2 {
			t.Fatalf("copies after retention=%d %v", len(results), err)
		}
		pause(t, fixture)
	})
	t.Run("re-enable processes retained backlog before another start", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		latest := baseline.ID
		for range 3 {
			forceStart(t, fixture.LibraryID)
			reconcile(t)
			latest = status(t, fixture).CurrentRunID
			finishCPUMaintenanceRun(t, ctx, repo, queue, fixture, latest)
		}
		before := countRuns(t, fixture.LibraryID)
		pause(t, fixture)
		current, err := repo.GetRun(ctx, fixture.UserID, latest)
		if err != nil {
			t.Fatal(err)
		}
		m := status(t, fixture)
		if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: fixture.LibraryID, ActorID: fixture.UserID, FromRunID: current.ID, ExpectedGeneration: m.Generation, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		if countRuns(t, fixture.LibraryID) != before {
			t.Fatal("re-enable skipped retirement backlog")
		}
		var retiring int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_runs WHERE library_id=$1::uuid AND maintenance_generation IS NOT NULL AND state='purging'`, fixture.LibraryID).Scan(&retiring); err != nil || retiring != 1 {
			t.Fatalf("retirement backlog=%d %v", retiring, err)
		}
		forceCheck(t, fixture.LibraryID)
		reconcile(t)
		if countRuns(t, fixture.LibraryID) != before {
			t.Fatal("new build overlapped unfinished retirement")
		}
		finishReusePurge(t, ctx, repo, queue)
		forceCheck(t, fixture.LibraryID)
		reconcile(t)
		if countRuns(t, fixture.LibraryID) != before+1 {
			t.Fatal("maintenance did not resume after retirement")
		}
		pause(t, fixture)
	})
	t.Run("purpose-only reset wakes otherwise idle maintenance", func(t *testing.T) {
		work := prepareSourceAuthorityEmbeddingWork(t, ctx, pool, "cpu.digest."+suffix)
		if _, err := work.repository.CancelRun(ctx, work.fixture.UserID, work.run.ID, "replace-digest-fixture-space"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cleanupCPUMaintenanceFixture(t, repo, work.fixture) })
		sourceRepo, err := source.NewRepository(pool)
		if err != nil {
			t.Fatal(err)
		}
		coordinator, err := source.NewCoordinatorWithOptions(sourceRepo, nil, nil, source.CoordinatorOptions{RemoteConcurrency: 1})
		if err != nil {
			t.Fatal(err)
		}
		// The shared source fixture starts with a contributor. Public policy
		// activation requires its synthetic connector owner to be a manager.
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET role='manager' WHERE library_id=$1::uuid AND user_id=$2::uuid`, work.fixture.LibraryID, work.authority.SourceOwnerID)
		session := identity.Session{ID: insertSearchResultSession(t, ctx, pool, work.authority.SourceOwnerID, "cpu.digest."+suffix), User: identity.User{ID: work.authority.SourceOwnerID}}
		policy, err := coordinator.CreateProcessingSelectionPolicy(ctx, session, work.authority.SourceGrantID, source.ProcessingEmbedding, source.CreateSelectionPolicyInput{Definition: source.SelectionDefinition{Name: "Synthetic exclude", DefaultAction: source.SelectionExclude, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}}}, "cpu-digest-policy")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := coordinator.ActivateProcessingSelection(ctx, session, work.authority.SourceGrantID, source.ProcessingEmbedding, source.ActivateProcessingSelectionInput{PolicyID: policy.Policy.ID}, "cpu-digest-exclude"); err != nil {
			t.Fatal(err)
		}
		spaceID := syncCPUMaintenanceFixture(t, ctx, repo, pool)
		baseline := buildCPUMaintenanceFixture(t, ctx, repo, queue, work.fixture, spaceID, true)
		enable(t, work.fixture, baseline)
		forceStart(t, work.fixture.LibraryID)
		reconcile(t)
		current := status(t, work.fixture)
		finishCPUMaintenanceRun(t, ctx, repo, queue, work.fixture, current.CurrentRunID)
		forceCheck(t, work.fixture.LibraryID)
		reconcile(t)
		if got := status(t, work.fixture); got.State != "watching" || got.NextUpdateAt != nil {
			t.Fatalf("not idle: %+v", got)
		}
		before := countRuns(t, work.fixture.LibraryID)
		var beforeDigest, afterDigest string
		if err := pool.QueryRow(ctx, `SELECT processing_scope_digest FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid`, work.fixture.LibraryID).Scan(&beforeDigest); err != nil {
			t.Fatal(err)
		}
		reset, err := coordinator.ActivateProcessingSelection(ctx, session, work.authority.SourceGrantID, source.ProcessingEmbedding, source.ActivateProcessingSelectionInput{FollowGeneral: true, ExpectedGeneration: 1}, "cpu-digest-reset")
		if err != nil || !reset.Activated {
			t.Fatalf("real processing reset=%+v %v", reset, err)
		}
		forceCheck(t, work.fixture.LibraryID)
		reconcile(t)
		if got := status(t, work.fixture); got.State != "batching" || got.NextUpdateAt == nil || countRuns(t, work.fixture.LibraryID) != before {
			t.Fatalf("digest did not coalesce: %+v", got)
		}
		var pendingBefore, quietBefore, pendingAfter, quietAfter time.Time
		if err := pool.QueryRow(ctx, `SELECT processing_scope_digest,pending_since,quiet_since FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid`, work.fixture.LibraryID).Scan(&afterDigest, &pendingBefore, &quietBefore); err != nil {
			t.Fatal(err)
		}
		if afterDigest == beforeDigest {
			t.Fatal("processing digest unchanged after reset")
		}
		forceCheck(t, work.fixture.LibraryID)
		reconcile(t)
		if err := pool.QueryRow(ctx, `SELECT pending_since,quiet_since FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid`, work.fixture.LibraryID).Scan(&pendingAfter, &quietAfter); err != nil {
			t.Fatal(err)
		}
		if !pendingBefore.Equal(pendingAfter) || !quietBefore.Equal(quietAfter) {
			t.Fatal("unchanged digest reset coalescing clocks")
		}
		forceStart(t, work.fixture.LibraryID)
		reconcile(t)
		current = status(t, work.fixture)
		if countRuns(t, work.fixture.LibraryID) != before+1 {
			t.Fatal("purpose reset did not start one successor")
		}
		finishCPUMaintenanceRun(t, ctx, repo, queue, work.fixture, current.CurrentRunID)
		run, err := repo.GetRun(ctx, work.fixture.UserID, current.CurrentRunID)
		if err != nil || run.TotalItems != 2 {
			t.Fatalf("reset successor did not include fresh purpose scope: %+v %v", run, err)
		}
		forceCheck(t, work.fixture.LibraryID)
		reconcile(t)
		if countRuns(t, work.fixture.LibraryID) != before+1 || status(t, work.fixture).State != "watching" {
			t.Fatal("unchanged processing scope churned successors")
		}
		pause(t, work.fixture)
	})
	t.Run("pause consumes blocked provider recovery activation", func(t *testing.T) {
		fixture, _, baseline := fixtureFor(t)
		enable(t, fixture, baseline)
		forceStart(t, fixture.LibraryID)
		reconcile(t)
		m := status(t, fixture)
		// This scenario exercises in-flight leaf work; changed inputs require leaves.
		for _, assetID := range fixture.AssetIDs {
			publishReuseDerivative(t, ctx, pool, assetID, hexDigest(t.Name()+assetID), 64)
		}
		assetJobs := expandCPUMaintenanceRun(t, ctx, repo, queue, m.CurrentRunID)
		inputs := make([]EmbeddingInput, len(assetJobs))
		payloads := make([]AssetPayload, len(assetJobs))
		for index, job := range assetJobs {
			if err := json.Unmarshal(job.Payload, &payloads[index]); err != nil {
				t.Fatal(err)
			}
			var err error
			inputs[index], err = repo.BeginAsset(ctx, job.CurrentLease(), payloads[index])
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := repo.RecordSpaceProbe(ctx, 0, baseline.Space.ID, baseline.Space.ProviderConfigDigest, baseline.Space.DefinitionDigest, false); err != nil {
			t.Fatal(err)
		}
		for index, job := range assetJobs {
			v := make([]float32, inputs[index].Space.Dimension)
			v[0] = 1
			if err := repo.CompleteAsset(ctx, job.CurrentLease(), payloads[index], 0, inputs[index].Space.ProviderConfigDigest, v); err != nil {
				t.Fatal(err)
			}
		}
		var state string
		var flag, activated bool
		if err := pool.QueryRow(ctx, `SELECT state,activate_when_ready,activated_at IS NOT NULL FROM carlina.embedding_runs WHERE run_id=$1::uuid`, m.CurrentRunID).Scan(&state, &flag, &activated); err != nil || state != "ready" || !flag || activated {
			t.Fatalf("pending recovery fixture=%s %t %t %v", state, flag, activated, err)
		}
		paused, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer paused.Rollback(ctx) //nolint:errcheck
		if err := lockCPULifecycleTx(ctx, paused, m.CurrentRunID); err != nil {
			t.Fatal(err)
		}
		if err := pauseCPUMaintenanceTx(ctx, paused, fixture.LibraryID, "user_paused", ""); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- repo.RecordSpaceProbe(ctx, 0, baseline.Space.ID, baseline.Space.ProviderConfigDigest, baseline.Space.DefinitionDigest, true)
		}()
		blocked := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%WITH candidate_rows AS MATERIALIZED%' AND pid<>pg_backend_pid())`).Scan(&blocked); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !blocked {
			t.Fatal("provider recovery did not wait on the paused ready run")
		}
		if err := paused.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("provider recovery remained blocked")
		}
		assertReuseActiveRun(t, ctx, repo, fixture, baseline.ID)
		var vectors int
		if err := pool.QueryRow(ctx, `SELECT activate_when_ready,activated_at IS NOT NULL,(SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=run.run_id) FROM carlina.embedding_runs run WHERE run_id=$1::uuid`, m.CurrentRunID).Scan(&flag, &activated, &vectors); err != nil || flag || activated || vectors != 2 {
			t.Fatalf("post-pause activation=%t %t vectors=%d %v", flag, activated, vectors, err)
		}
		if got := status(t, fixture); got.Enabled || got.State != "paused" || got.NextUpdateAt != nil {
			t.Fatalf("paused status=%+v", got)
		}
	})
	t.Run("source enrollment is frozen with fresh purpose", func(t *testing.T) {
		work := prepareSourceAuthorityEmbeddingWork(t, ctx, pool, "cpu.src."+suffix)
		if _, err := work.repository.CancelRun(ctx, work.fixture.UserID, work.run.ID, "replace-synthetic-space"); err != nil {
			t.Fatal(err)
		}
		spaceID := syncCPUMaintenanceFixture(t, ctx, repo, pool)
		baseline := buildCPUMaintenanceFixture(t, ctx, repo, queue, work.fixture, spaceID, true)
		enable(t, work.fixture, baseline)
		newAsset, newRevision := cloneReuseAsset(t, ctx, pool, work.sourcePayload.AssetID)
		extra := work.fixture
		extra.AssetIDs = append([]string(nil), extra.AssetIDs...)
		extra.RevisionIDs = append([]string(nil), extra.RevisionIDs...)
		extra.AssetIDs[1] = newAsset
		extra.RevisionIDs[1] = newRevision
		_ = insertSearchSourceAuthority(t, ctx, pool, extra, "cpu.extra."+suffix, work.authority.SourceOwnerID)
		setEmbeddingPurpose(t, ctx, pool, work, source.SelectionExclude)
		forceStart(t, work.fixture.LibraryID)
		reconcile(t)
		m := status(t, work.fixture)
		// This scenario exercises in-flight leaf work; changed inputs require leaves.
		for _, assetID := range work.fixture.AssetIDs {
			publishReuseDerivative(t, ctx, pool, assetID, hexDigest(t.Name()+assetID), 64)
		}
		assetJobs := expandCPUMaintenanceRun(t, ctx, repo, queue, m.CurrentRunID)
		if len(assetJobs) != 1 {
			t.Fatalf("fresh purpose did not restrict successor: %d", len(assetJobs))
		}
		pause(t, work.fixture)
		// Restoring a source rule is explicit; revocation of a pinned enrollment
		// cannot silently become a managed-only snapshot.
		setEmbeddingPurpose(t, ctx, pool, work, source.SelectionInclude)
		m = status(t, work.fixture)
		if _, err := repo.SetCPUMaintenance(ctx, SetCPUMaintenanceRequest{LibraryID: work.fixture.LibraryID, ActorID: work.fixture.UserID, FromRunID: baseline.ID, ExpectedGeneration: m.Generation, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		revokeSearchSourceGrant(t, ctx, pool, work.authority.SourceGrantID)
		forceCheck(t, work.fixture.LibraryID)
		reconcile(t)
		got := status(t, work.fixture)
		if got.Enabled || got.Reason != "source_changed" {
			t.Fatalf("revoked enrollment=%+v", got)
		}
	})
}

func syncCPUMaintenanceFixture(t *testing.T, ctx context.Context, repo *Repository, pool *pgxpool.Pool) string {
	t.Helper()
	key := "openclip-siglip2-local"
	provider := ProviderDefinition{Key: key, Kind: ProviderOpenCLIP, DisplayName: "Synthetic canonical CPU", ConfigDigest: hexDigest("cpu-maintenance-provider"), Capabilities: json.RawMessage(`{"image":true,"text":true}`)}
	space := SpaceDefinition{ProviderKey: key, Key: "siglip2-b-webli", Version: 1, DisplayName: "Synthetic canonical CPU", ModelID: "timm/ViT-B-16-SigLIP2", ModelRevision: cpuModelRevision, Dimension: 768, NativeDimension: 768, AdapterContract: "carlina-openclip-v1", PreprocessingDigest: hexDigest("cpu-maintenance-preprocessing"), InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: hexDigest("cpu-maintenance-space")}
	spaces, err := repo.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.RecordSpaceProbe(ctx, 0, spaces[0].ID, provider.ConfigDigest, space.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	return spaces[0].ID
}
func buildCPUMaintenanceFixture(t *testing.T, ctx context.Context, repo *Repository, queue *jobs.Repository, fixture embeddingFixture, spaceID string, activate bool) Run {
	t.Helper()
	run, err := repo.CreateRun(ctx, CreateRunRequest{LibraryID: fixture.LibraryID, CreatedBy: fixture.UserID, SpaceID: spaceID, AllowManaged: true, ActivateWhenReady: activate})
	if err != nil {
		t.Fatal(err)
	}
	finishCPUMaintenanceRun(t, ctx, repo, queue, fixture, run.ID)
	run, err = repo.GetRun(ctx, fixture.UserID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return run
}
func expandCPUMaintenanceRun(t *testing.T, ctx context.Context, repo *Repository, queue *jobs.Repository, runID string) []jobs.Job {
	t.Helper()
	root, found, err := queue.Claim(ctx, Queue, "cpu-fixture-builder")
	if err != nil || !found || root.Kind != JobKindBuildRun {
		t.Fatalf("claim root=%+v %v", root, err)
	}
	var payload RunPayload
	if err := json.Unmarshal(root.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.RunID != runID {
		t.Fatalf("root run=%s want %s", payload.RunID, runID)
	}
	expansion, err := repo.ExpandRun(ctx, root.CurrentLease(), payload, 250)
	if err != nil || !expansion.EnumerationComplete {
		t.Fatalf("expand=%+v %v", expansion, err)
	}
	assetJobs := make([]jobs.Job, 0, expansion.CreatedItems)
	for range expansion.CreatedItems {
		job, found, err := queue.Claim(ctx, Queue, "cpu-fixture-embedder")
		if err != nil || !found || job.Kind != JobKindEmbedAsset {
			t.Fatalf("claim asset=%+v %v", job, err)
		}
		assetJobs = append(assetJobs, job)
	}
	return assetJobs
}
func finishCPUMaintenanceRun(t *testing.T, ctx context.Context, repo *Repository, queue *jobs.Repository, fixture embeddingFixture, runID string) {
	t.Helper()
	completeCPUMaintenanceJobs(t, ctx, repo, fixture, expandCPUMaintenanceRun(t, ctx, repo, queue, runID))
}

func completeCPUMaintenanceJobs(t *testing.T, ctx context.Context, repo *Repository, fixture embeddingFixture, assetJobs []jobs.Job) {
	t.Helper()
	for _, job := range assetJobs {
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		input, err := repo.BeginAsset(ctx, job.CurrentLease(), payload)
		if err != nil {
			t.Fatal(err)
		}
		reused, err := repo.TryReuseAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest)
		if err != nil {
			t.Fatal(err)
		}
		if !reused {
			v := make([]float32, input.Space.Dimension)
			if payload.AssetID == fixture.AssetIDs[0] {
				v[0] = 1
			} else {
				v[1] = 1
			}
			if err := repo.CompleteAsset(ctx, job.CurrentLease(), payload, 0, input.Space.ProviderConfigDigest, v); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func cleanupCPUMaintenanceFixture(t *testing.T, repo *Repository, fixture embeddingFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := repo.pool.Query(ctx, `SELECT run_id::text FROM carlina.embedding_runs WHERE library_id=$1::uuid AND state='building'`, fixture.LibraryID)
	if err != nil {
		t.Error(err)
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Error(err)
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if _, err := repo.CancelRun(ctx, fixture.UserID, id, "fixture-cleanup"); err != nil {
			t.Error(err)
		}
	}
}
