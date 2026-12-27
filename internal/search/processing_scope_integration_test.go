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
)

func TestEmbeddingProcessingScopesPostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	makeWork := func(t *testing.T, label string) sourceAuthorityEmbeddingWork {
		t.Helper()
		// Shared fixture constructors add their own username prefixes. Keep
		// this component bounded independently of the subtest's label length.
		fixtureSuffix := "ep." + hexDigest(suffix + "\x00" + label)[:16]
		work := prepareSourceAuthorityEmbeddingWork(t, ctx, pool, fixtureSuffix)
		t.Cleanup(func() {
			_, _ = work.repository.CancelRun(context.Background(), work.fixture.UserID, work.run.ID, "processing-cleanup")
		})
		return work
	}
	t.Run("default follows general and explicit managed choice", func(t *testing.T) {
		work := makeWork(t, "defaults")
		var generation int64
		var policy *string
		if err := pool.QueryRow(ctx, `SELECT processing_generation,processing_policy_id::text FROM carlina.embedding_run_source_scopes WHERE run_id=$1::uuid AND source_binding_id=$2::uuid`, work.run.ID, work.authority.SourceGrantID).Scan(&generation, &policy); err != nil {
			t.Fatal(err)
		}
		if generation != 0 || policy != nil {
			t.Fatalf("default purpose snapshot=%d %v", generation, policy)
		}
		run, root, payload := createProcessingRun(t, ctx, work, CreateRunRequest{})
		result, err := work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 1 {
			t.Fatalf("default must omit managed targets: %+v %v", result, err)
		}
		var total, managed int
		if err := pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE processing_source_binding_id IS NULL) FROM carlina.embedding_run_items WHERE run_id=$1::uuid`, run.ID).Scan(&total, &managed); err != nil {
			t.Fatal(err)
		}
		if total != 1 || managed != 0 {
			t.Fatalf("default target counts total=%d managed=%d", total, managed)
		}
		cancelProcessingRun(t, ctx, work, run)
		run, root, payload = createProcessingRun(t, ctx, work, CreateRunRequest{AllowManaged: true, SourceBindingIDs: []string{}})
		result, err = work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 1 {
			t.Fatalf("explicit managed-only targets: %+v %v", result, err)
		}
		cancelProcessingRun(t, ctx, work, run)
	})
	t.Run("purpose exclusion comes before any request for a preview", func(t *testing.T) {
		work := makeWork(t, "exclude")
		setEmbeddingPurpose(t, ctx, pool, work, source.SelectionExclude)
		mustSearchAuthorityExec(t, ctx, pool, `DELETE FROM carlina.previews WHERE asset_id=$1::uuid`, work.sourcePayload.AssetID)
		var before, after int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE queue='media'`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		run, root, payload := createProcessingRun(t, ctx, work, CreateRunRequest{})
		result, err := work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 0 {
			t.Fatalf("excluded target scheduled: %+v %v", result, err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs WHERE queue='media'`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		var state string
		var eligible bool
		if err := pool.QueryRow(ctx, `SELECT state,processing_eligible FROM carlina.embedding_run_items WHERE run_id=$1::uuid AND asset_id=$2::uuid`, run.ID, work.sourcePayload.AssetID).Scan(&state, &eligible); err != nil {
			t.Fatal(err)
		}
		if before != after || state != "skipped" || eligible {
			t.Fatalf("exclusion media=%d->%d state=%s eligible=%v", before, after, state, eligible)
		}
	})
	for _, cause := range []string{"source", "general", "purpose"} {
		for _, phase := range []string{"expansion", "begin", "egress", "completion"} {
			t.Run(cause+" ABA before "+phase, func(t *testing.T) {
				work := makeWork(t, cause+phase)
				if phase == "expansion" {
					run, root, payload := createProcessingRun(t, ctx, work, CreateRunRequest{})
					advanceEmbeddingAuthority(t, ctx, pool, work, cause)
					result, err := work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
					if err != nil || result.CreatedItems != 0 {
						t.Fatalf("ABA expansion=%+v %v", result, err)
					}
					var count int
					if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, run.ID).Scan(&count); err != nil || count != 0 {
						t.Fatalf("ABA expansion vectors=%d %v", count, err)
					}
					return
				}
				var input EmbeddingInput
				if phase != "begin" {
					input, err = work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
					if err != nil {
						t.Fatal(err)
					}
				}
				advanceEmbeddingAuthority(t, ctx, pool, work, cause)
				switch phase {
				case "begin":
					_, err = work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
				case "egress":
					err = work.repository.AuthorizeAssetEgress(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, work.run.Space.ProviderConfigDigest)
				case "completion":
					vector := make([]float32, input.Space.Dimension)
					vector[0] = 1
					err = work.repository.CompleteAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, input, vector)
				}
				if !errors.Is(err, ErrSourceAuthorityLost) {
					t.Fatalf("%s %s ABA error=%v", cause, phase, err)
				}
				if err := work.repository.SkipAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, "source_authority_lost"); err != nil {
					t.Fatal(err)
				}
				assertSourceAuthorityEmbeddingSkipped(t, ctx, pool, work, work.sourceJob)
			})
		}
	}
	t.Run("independent include cannot widen general", func(t *testing.T) {
		work := makeWork(t, "intersection")
		setEmbeddingPurpose(t, ctx, pool, work, source.SelectionInclude)
		// Remove current general inclusion by installing an immutable exclude
		// policy, with a matching activation witness. No matcher is reimplemented.
		activateEmbeddingGeneralExclude(t, ctx, pool, work)
		run, root, payload := createProcessingRun(t, ctx, work, CreateRunRequest{})
		result, err := work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 0 {
			t.Fatalf("purpose widened general: %+v %v", result, err)
		}
		var total int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid`, run.ID).Scan(&total); err != nil || total != 0 {
			t.Fatalf("generally excluded snapshot items=%d %v", total, err)
		}
	})
	t.Run("attachment remains exact and never falls back to managed", func(t *testing.T) {
		work := makeWork(t, "attachment")
		_, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
		if err != nil {
			t.Fatal(err)
		}
		mustSearchAuthorityExec(t, ctx, pool, `DELETE FROM carlina.source_assets WHERE asset_id=$1::uuid AND library_id=$2::uuid`, work.sourcePayload.AssetID, work.fixture.LibraryID)
		if err := work.repository.AuthorizeAssetEgress(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, work.run.Space.ProviderConfigDigest); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("detached egress=%v", err)
		}
		run, root, payload := createProcessingRun(t, ctx, work, CreateRunRequest{AllowManaged: true})
		result, err := work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
		if err != nil || result.CreatedItems != 1 {
			t.Fatalf("detached source entered managed targets: %+v %v", result, err)
		}

		cancelProcessingRun(t, ctx, work, run)
		mustSearchAuthorityExec(t, ctx, pool, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id)
  VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)`, work.authority.SourceObjectID, work.authority.SourceGrantID, work.authority.ConnectorAccountID, work.fixture.LibraryID, work.sourcePayload.AssetID)
		if err := work.repository.AuthorizeAssetEgress(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, work.run.Space.ProviderConfigDigest); !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("reattached same source revived old tuple: %v", err)
		}
	})
	t.Run("purpose activation serializes completion", func(t *testing.T) {
		work := makeWork(t, "contention")
		input, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
		if err != nil {
			t.Fatal(err)
		}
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
		vector := make([]float32, input.Space.Dimension)
		vector[0] = 1
		go func() {
			done <- work.repository.CompleteAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, input, vector)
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
			t.Fatal("completion did not wait for the source binding activation lock")
		}
		if err := writer.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, ErrSourceAuthorityLost) {
				t.Fatalf("completion after activation=%v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("completion deadlocked with purpose activation")
		}
		var vectors int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_embeddings WHERE run_id=$1::uuid`, work.run.ID).Scan(&vectors); err != nil || vectors != 0 {
			t.Fatalf("stale completion vectors=%d %v", vectors, err)
		}
	})
	t.Run("ready index survives purpose change", func(t *testing.T) {
		work := makeWork(t, "retained")
		input, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
		if err != nil {
			t.Fatal(err)
		}
		vector := make([]float32, input.Space.Dimension)
		vector[0] = 1
		if err := work.repository.CompleteAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, input, vector); err != nil {
			t.Fatal(err)
		}
		finishAuthorityManagedEmbedding(t, ctx, work)
		if _, err := work.repository.ActivateRun(ctx, work.fixture.UserID, work.run.ID, "processing-ready"); err != nil {
			t.Fatal(err)
		}
		setEmbeddingPurpose(t, ctx, pool, work, source.SelectionExclude)
		scope, err := activeScope(ctx, work.repository, work.fixture.UserID, work.fixture.LibraryID)
		if err != nil || scope.RunID != work.run.ID {
			t.Fatalf("ready index lost: %+v %v", scope, err)
		}
		results, err := searchPhotos(ctx, work.repository, work.fixture.UserID, scope, vector, 10)
		if err != nil || len(results) != 2 {
			t.Fatalf("ready results after processing choice=%d %v", len(results), err)
		}
	})
	t.Run("approval and destination envelope", func(t *testing.T) {
		work := makeWork(t, "approval")
		// The synthetic OpenCLIP definition now represents a remote transport.
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles SET requires_disclosure=true,config_digest=repeat('d',64) WHERE provider_id=$1::uuid`, work.run.Space.ProviderID)
		base := CreateRunRequest{LibraryID: work.fixture.LibraryID, SpaceID: work.run.Space.ID, CreatedBy: work.fixture.UserID, AllowManaged: true}
		if _, err := work.repository.CreateRun(ctx, base); !errors.Is(err, ErrForbidden) {
			t.Fatalf("registration became disclosure consent: %v", err)
		}
		base.ApproveExternalProcessing = true
		base.AllowManaged = false
		if _, err := work.repository.CreateRun(ctx, base); !errors.Is(err, ErrForbidden) {
			t.Fatalf("remote empty approval=%v", err)
		}
		base.SourceBindingIDs = []string{work.authority.SourceGrantID}
		if _, err := work.repository.CreateRun(ctx, base); !errors.Is(err, ErrForbidden) {
			t.Fatalf("foreign connector approval=%v", err)
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET role='manager' WHERE library_id=$1::uuid AND user_id=$2::uuid`, work.fixture.LibraryID, work.authority.SourceOwnerID)
		base.CreatedBy = work.authority.SourceOwnerID
		approved, err := work.repository.CreateRun(ctx, base)
		if err != nil {
			t.Fatalf("connector owner manager approval=%v", err)
		}
		if !approved.DisclosureApproved || approved.AllowManaged || approved.ProcessingScopeVersion != 1 {
			t.Fatalf("approval projection=%+v", approved)
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles SET config_digest=repeat('e',64) WHERE provider_id=$1::uuid`, work.run.Space.ProviderID)
		root, found, err := work.repository.jobs.Claim(ctx, Queue, "processing-approved-builder")
		if err != nil || !found || root.Kind != JobKindBuildRun {
			t.Fatalf("approved root=%+v %v", root, err)
		}
		var payload RunPayload
		if err := json.Unmarshal(root.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, err := work.repository.ExpandRun(ctx, root.CurrentLease(), payload, 250); !errors.Is(err, jobs.ErrCancellationRequested) {
			t.Fatalf("remote config drift reapproved itself: %v", err)
		}
	})

	t.Run("local OpenCLIP config handoff remains usable", func(t *testing.T) {
		work := makeWork(t, "local-config")
		old, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
		if err != nil {
			t.Fatal(err)
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles SET config_digest=repeat('f',64) WHERE provider_id=$1::uuid`, work.run.Space.ProviderID)
		vector := make([]float32, old.Space.Dimension)
		vector[0] = 1
		if err := work.repository.CompleteAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, old, vector); !errors.Is(err, ErrProviderConfigChanged) {
			t.Fatalf("old job config was accepted: %v", err)
		}
		current, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
		if err != nil {
			t.Fatalf("local run was unnecessarily rebuilt: %v", err)
		}
		if err := work.repository.AuthorizeAssetEgress(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, current.Space.ProviderConfigDigest); err != nil {
			t.Fatal(err)
		}
		if err := work.repository.CompleteAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, current, vector); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("local destination becoming external fences unapproved work", func(t *testing.T) {
		work := makeWork(t, "local-to-remote")
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles SET requires_disclosure=true WHERE provider_id=$1::uuid`, work.run.Space.ProviderID)
		if _, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload); !errors.Is(err, jobs.ErrCancellationRequested) {
			t.Fatalf("local approval leaked into remote destination: %v", err)
		}
	})
	t.Run("a run that nobody works on ends with its approval", func(t *testing.T) {
		work := makeWork(t, "outdated")
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles SET requires_disclosure=true WHERE provider_id=$1::uuid`, work.run.Space.ProviderID)
		if ended, err := work.repository.WakeReadyInputs(ctx, 100); err != nil || ended != 1 {
			t.Fatalf("ended runs=%d %v", ended, err)
		}
		run, err := work.repository.GetRun(ctx, work.fixture.UserID, work.run.ID)
		if err != nil || run.State != RunFailed || run.FailedItems != 2 {
			t.Fatalf("outdated run=%+v %v", run, err)
		}
	})
	t.Run("local external processing needs library owner", func(t *testing.T) {
		work := makeWork(t, "local-owner")
		bindingID := insertEmbeddingLocalBinding(t, ctx, pool, work)
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.embedding_provider_profiles SET requires_disclosure=true WHERE provider_id=$1::uuid`, work.run.Space.ProviderID)
		request := CreateRunRequest{LibraryID: work.fixture.LibraryID, SpaceID: work.run.Space.ID, CreatedBy: work.fixture.UserID, SourceBindingIDs: []string{bindingID}, ApproveExternalProcessing: true}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET role='manager' WHERE library_id=$1::uuid AND user_id=$2::uuid`, work.fixture.LibraryID, work.fixture.UserID)
		if _, err := work.repository.CreateRun(ctx, request); !errors.Is(err, ErrForbidden) {
			t.Fatalf("manager disclosed a local binding: %v", err)
		}
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships SET role='owner' WHERE library_id=$1::uuid AND user_id=$2::uuid`, work.fixture.LibraryID, work.fixture.UserID)
		run, err := work.repository.CreateRun(ctx, request)
		if err != nil {
			t.Fatalf("owner local approval: %v", err)
		}
		cancelProcessingRun(t, ctx, work, run)
		mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_bindings SET runtime_available=false,authority_revision=authority_revision+1 WHERE source_binding_id=$1::uuid`, bindingID)
		if _, err := work.repository.CreateRun(ctx, request); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unavailable local binding approved: %v", err)
		}
	})
	t.Run("cross-library sources and source enrollment are exact", func(t *testing.T) {
		// Each complete fixture replaces the provider definition set. Create the
		// foreign binding first; the target library and provider must both be
		// from the final, currently executable fixture.
		other := makeWork(t, "cross-other")
		work := makeWork(t, "cross-current")
		request := CreateRunRequest{LibraryID: work.fixture.LibraryID, SpaceID: work.run.Space.ID, CreatedBy: work.fixture.UserID, SourceBindingIDs: []string{work.authority.SourceGrantID}}
		control, err := work.repository.CreateRun(ctx, request)
		if err != nil {
			t.Fatalf("same-library positive control failed before crossed binding test: %v", err)
		}
		var captured int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.embedding_run_source_scopes
			WHERE run_id=$1::uuid AND library_id=$2::uuid AND source_binding_id=$3::uuid`, control.ID, work.fixture.LibraryID, work.authority.SourceGrantID).Scan(&captured); err != nil || captured != 1 {
			t.Fatalf("positive control did not capture the valid source: count=%d error=%v", captured, err)
		}
		cancelProcessingRun(t, ctx, work, control)

		countRows := func() (runs, scopes int64) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM carlina.embedding_runs WHERE library_id=$1::uuid),
				(SELECT count(*) FROM carlina.embedding_run_source_scopes WHERE library_id=$1::uuid)`, work.fixture.LibraryID).Scan(&runs, &scopes); err != nil {
				t.Fatal(err)
			}
			return runs, scopes
		}
		runsBefore, scopesBefore := countRows()
		request.SourceBindingIDs = []string{other.authority.SourceGrantID}
		if _, err := work.repository.CreateRun(ctx, request); !errors.Is(err, ErrForbidden) {
			t.Fatalf("cross-library binding error=%v, want ErrForbidden", err)
		}
		runsAfter, scopesAfter := countRows()
		if runsAfter != runsBefore || scopesAfter != scopesBefore {
			t.Fatalf("cross-library refusal left partial rows: runs %d->%d, source scopes %d->%d", runsBefore, runsAfter, scopesBefore, scopesAfter)
		}
	})
}

func createProcessingRun(t *testing.T, ctx context.Context, work sourceAuthorityEmbeddingWork, request CreateRunRequest) (Run, jobs.Job, RunPayload) {
	t.Helper()
	request.LibraryID = work.fixture.LibraryID
	request.SpaceID = work.run.Space.ID
	request.CreatedBy = work.fixture.UserID
	run, err := work.repository.CreateRun(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	root, found, err := work.repository.jobs.Claim(ctx, Queue, "processing-builder")
	if err != nil || !found || root.Kind != JobKindBuildRun {
		t.Fatalf("claim processing root=%+v %v", root, err)
	}
	var payload RunPayload
	if err := json.Unmarshal(root.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.RunID != run.ID {
		t.Fatalf("claimed other run %s instead of %s", payload.RunID, run.ID)
	}
	return run, root, payload
}
func cancelProcessingRun(t *testing.T, ctx context.Context, work sourceAuthorityEmbeddingWork, run Run) {
	t.Helper()
	if _, err := work.repository.CancelRun(ctx, work.fixture.UserID, run.ID, "processing-done"); err != nil && !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func advanceEmbeddingPurposeTx(t *testing.T, ctx context.Context, tx pgx.Tx, work sourceAuthorityEmbeddingWork, policyID string) {
	t.Helper()
	var policy any
	if policyID != "" {
		policy = policyID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_processing_bindings(source_binding_id,purpose,active_policy_id,generation,activated_by)
 VALUES($1::uuid,'embedding',$2::uuid,1,$3::uuid) ON CONFLICT(source_binding_id,purpose) DO UPDATE
 SET active_policy_id=EXCLUDED.active_policy_id,generation=source_processing_bindings.generation+1,activated_by=EXCLUDED.activated_by,activated_at=clock_timestamp()`, work.authority.SourceGrantID, policy, work.authority.SourceOwnerID); err != nil {
		t.Fatal(err)
	}
}
func setEmbeddingPurpose(t *testing.T, ctx context.Context, pool *pgxpool.Pool, work sourceAuthorityEmbeddingWork, action source.SelectionAction) {
	t.Helper()
	compiled, err := source.CompileSelection(source.SelectionDefinition{Name: "Synthetic processing", DefaultAction: action, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(compiled.Definition())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, work.authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	var policyID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.source_processing_policies(source_binding_id,purpose,version,definition,definition_digest,created_by)
 SELECT $1::uuid,'embedding',COALESCE(max(version),0)+1,$2::jsonb,$3,$4::uuid FROM carlina.source_processing_policies WHERE source_binding_id=$1::uuid AND purpose='embedding'
 RETURNING policy_id::text`, work.authority.SourceGrantID, encoded, compiled.Digest(), work.authority.SourceOwnerID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	advanceEmbeddingPurposeTx(t, ctx, tx, work, policyID)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
func advanceEmbeddingAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, work sourceAuthorityEmbeddingWork, cause string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, work.authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	switch cause {
	case "source":
		if _, err := tx.Exec(ctx, `UPDATE carlina.source_bindings SET authority_revision=authority_revision+2 WHERE source_binding_id=$1::uuid`, work.authority.SourceGrantID); err != nil {
			t.Fatal(err)
		}
	case "purpose":
		advanceEmbeddingPurposeTx(t, ctx, tx, work, "")
		advanceEmbeddingPurposeTx(t, ctx, tx, work, "")
	case "general":
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_selection_activations(source_binding_id,previous_policy_id,new_policy_id,generation,activated_by,request_id)
   SELECT source_binding_id,active_policy_id,active_policy_id,selection_generation+offsets.n,$2::uuid,'synthetic-ABA-'||offsets.n FROM carlina.source_bindings CROSS JOIN (VALUES(1),(2)) offsets(n) WHERE source_binding_id=$1::uuid`, work.authority.SourceGrantID, work.authority.SourceOwnerID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.source_bindings SET selection_generation=selection_generation+2 WHERE source_binding_id=$1::uuid`, work.authority.SourceGrantID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
func activateEmbeddingGeneralExclude(t *testing.T, ctx context.Context, pool *pgxpool.Pool, work sourceAuthorityEmbeddingWork) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, work.authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	compiled, err := source.CompileSelection(source.SelectionDefinition{Name: "Synthetic exclusion", DefaultAction: source.SelectionExclude, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}})
	if err != nil {
		t.Fatal(err)
	}
	var policyID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.source_selection_policies(source_binding_id,version,name,default_action,case_mode,definition_digest,created_by)
 SELECT $1::uuid,max(version)+1,'Synthetic exclusion','exclude','sensitive',$2,$3::uuid FROM carlina.source_selection_policies WHERE source_binding_id=$1::uuid RETURNING policy_id::text`, work.authority.SourceGrantID, compiled.Digest(), work.authority.SourceOwnerID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_selection_activations(source_binding_id,previous_policy_id,new_policy_id,generation,activated_by,request_id)
 SELECT source_binding_id,active_policy_id,$2::uuid,selection_generation+1,$3::uuid,'synthetic-exclude' FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, work.authority.SourceGrantID, policyID, work.authority.SourceOwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.source_bindings SET active_policy_id=$2::uuid,selection_generation=selection_generation+1 WHERE source_binding_id=$1::uuid`, work.authority.SourceGrantID, policyID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func insertEmbeddingLocalBinding(t *testing.T, ctx context.Context, pool *pgxpool.Pool, work sourceAuthorityEmbeddingWork) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var bindingID, policyID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text,gen_random_uuid()::text`).Scan(&bindingID, &policyID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_bindings(source_binding_id,library_id,kind,root_reference,local_root_path,root_fingerprint,local_root_directory_fingerprint,state,active_policy_id,selection_generation,created_by,provenance,runtime_available)
 VALUES($1::uuid,$2::uuid,'local_readonly','synthetic-local','/chosen',repeat('1',64),repeat('2',64),'active',$3::uuid,1,$4::uuid,'synthetic-test',true)`, bindingID, work.fixture.LibraryID, policyID, work.fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_selection_policies(policy_id,source_binding_id,version,name,default_action,case_mode,definition_digest,created_by)
 VALUES($1::uuid,$2::uuid,1,'Synthetic all','include','sensitive','e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff',$3::uuid)`, policyID, bindingID, work.fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.source_selection_activations(source_binding_id,previous_policy_id,new_policy_id,generation,activated_by,request_id)
 VALUES($1::uuid,NULL,$2::uuid,1,$3::uuid,'synthetic-local')`, bindingID, policyID, work.fixture.UserID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return bindingID
}
