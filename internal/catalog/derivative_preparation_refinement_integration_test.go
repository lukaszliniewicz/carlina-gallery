//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// This suite uses the current runtime and activation producers.
func TestFiniteDerivativePreparationPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Plan2 uses the same database and current producers as plan1.
	for _, mode := range []string{"single_preview_quick", "single_preview_direct"} {
		t.Run(mode+"_two_photo_barrier_and_reuse", func(t *testing.T) {
			f := newFinitePreparationFixture(t, ctx, pool, 2, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
			f.startMode(t, mode)
			for _, replayMode := range []string{"policy", "single_preview_quick", "single_preview_direct"} {
				replay, e := f.repository.StartDerivativePreparation(ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "finite-start", PreparationMode: replayMode})
				if replayMode == mode {
					if e != nil || !replay.Replayed {
						t.Fatalf("same-mode replay=%+v %v", replay, e)
					}
				} else if !errors.Is(e, ErrDerivativePreparationReplay) {
					t.Fatalf("different mode replay=%v", e)
				}
			}
			f.schedule(t)
			format := "jpeg"
			if mode == "single_preview_direct" {
				format = "avif"
			}
			f.assertTargets(t, []string{"catalogue/" + format}, []string{"catalogue/avif", "dense/avif", "micro/avif", "catalogue/jpeg", "dense/jpeg", "micro/jpeg"})
			for _, query := range []string{
				`UPDATE carlina.library_derivative_preparation_refinement_plans SET preparation_mode='policy' WHERE run_id=$1::uuid`,
				`UPDATE carlina.library_derivative_preparation_refinement_plans SET plan_version=1 WHERE run_id=$1::uuid`,
				`UPDATE carlina.library_derivative_preparation_refinement_plans SET initial_pass_completed_at=clock_timestamp() WHERE run_id=$1::uuid`,
				`UPDATE carlina.library_derivative_preparation_refinement_variants SET priority=100 WHERE run_id=$1::uuid`,
			} {
				if _, e := pool.Exec(ctx, query, f.run); e == nil {
					t.Fatalf("captured mode/targets/witness accepted mutation: %s", query)
				}
			}
			first := f.claimOperation(t, 0, false)
			if len(first.target.Items) != 1 {
				t.Fatal("single preview initial operation is not one target")
			}
			f.step(t)
			f.assertNoFinalOperations(t)
			f.publish(t, first, 0, 1)
			f.complete(t, first)
			f.step(t)
			if r := f.readiness(t); r.InitialReady != 1 {
				t.Fatalf("one initial=%+v", r)
			}
			f.assertNoFinalOperations(t)
			if f.status(t).Run.Preparation.InitialPassComplete {
				t.Fatal("one photo released the barrier")
			}
			second := f.claimOperation(t, 1, false)
			f.publish(t, second, 0, 1)
			f.complete(t, second)
			f.step(t)
			if !f.status(t).Run.Preparation.InitialPassComplete {
				t.Fatal("closed ready cohort did not release barrier")
			}
			f.assertNoFinalOperations(t)
			f.step(t)
			for ordinal := range int64(2) {
				final := f.claimOperation(t, ordinal, true)
				if len(final.target.Items) != 5 {
					t.Fatalf("final set did not reuse initial target: %d", len(final.target.Items))
				}
				for _, item := range final.target.Items {
					if item.Recipe.Key == "catalogue" && item.Format.Key == format {
						t.Fatal("matching initial target was re-encoded")
					}
				}
				f.publish(t, final, 0, len(final.target.Items))
				f.complete(t, final)
			}
			f.step(t)
			if r := f.readiness(t); r.FinalReady != 2 || r.Phase != "completed" {
				t.Fatalf("final readiness=%+v", r)
			}
			if _, e := pool.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET initial_pass_completed_at=NULL WHERE run_id=$1::uuid`, f.run); e == nil {
				t.Fatal("completion witness cleared")
			}
		})
	}
	t.Run("single_preview_failed_initial_releases_other_photo", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 2, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.startMode(t, "single_preview_quick")
		f.schedule(t)
		first := f.claimOperation(t, 0, false)
		if _, e := f.repository.FailDerivativeOperation(ctx, first.job.CurrentLease(), jobs.Failure{Code: "fixture.initial_failed", Message: "synthetic initial failure", Retryable: false}); e != nil {
			t.Fatal(e)
		}
		f.step(t)
		f.assertNoFinalOperations(t)
		second := f.claimOperation(t, 1, false)
		f.publish(t, second, 0, 1)
		f.complete(t, second)
		f.step(t)
		if r := f.readiness(t); r.InitialReady != 1 || r.Failed != 1 {
			t.Fatalf("accounted initial failure=%+v", r)
		}
		if !f.status(t).Run.Preparation.InitialPassComplete {
			t.Fatal("accounted failure held barrier")
		}
		f.step(t)
		final := f.claimOperation(t, 1, true)
		f.publish(t, final, 0, len(final.target.Items))
		f.complete(t, final)
		f.step(t)
		if r := f.readiness(t); r.Phase != "completed_with_issues" || r.FinalReady != 1 {
			t.Fatalf("accounted failure final=%+v", r)
		}
	})
	t.Run("single_preview_empty_cutoff_and_later_arrival", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 0, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.startMode(t, "single_preview_direct")
		insertSchema54ReadyAsset(t, ctx, pool, f.library, f.originalStore, testsupport.Schema54Suffix("late"))
		f.schedule(t)
		f.step(t)
		if r := f.readiness(t); r.Total != 0 || r.Phase != "completed" {
			t.Fatalf("empty cutoff=%+v", r)
		}
		if !f.status(t).Run.Preparation.InitialPassComplete {
			t.Fatal("empty cohort did not complete initial pass")
		}
	})

	for _, release := range []string{"barrier", "cancel"} {
		t.Run("single_preview_recent_yields_and_resumes_"+release, func(t *testing.T) {
			f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
			// A committed Start owns admission before a recent coordinator resolves
			// its current scope, even when that coordinator was issued earlier.
			wakeBackgroundRecoveryCoordinator(t, ctx, pool, f.repository, f.library)
			f.startMode(t, "single_preview_quick")
			f.stepRecentWithStateSerialization(t)
			if f.operationCount(t) != 0 {
				t.Fatal("recent initial work escaped committed Start")
			}
			// The existing explicit individual producer remains independent while
			// recent automatic work yields; its published catalogue is reused below.
			f.publishInitialDirect(t)
			f.stepRecent(t)
			if f.operationCount(t) != 0 {
				t.Fatal("recent rich work escaped initial owner")
			}
			f.schedule(t)
			if release == "cancel" {
				if _, e := f.repository.CancelDerivativePreparation(ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "release-recent"}); e != nil {
					t.Fatal(e)
				}
			} else {
				f.step(t)
				if !f.status(t).Run.Preparation.InitialPassComplete {
					t.Fatal("published explicit preview did not release barrier")
				}
			}
			f.stepRecent(t)
			if f.operationCount(t) == 0 {
				t.Fatal("recent producer did not resume after initial release")
			}
		})
	}

	for _, finish := range []string{"publish", "terminal_failure"} {
		t.Run("single_preview_issued_triple_drains_"+finish, func(t *testing.T) {
			f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
			operation, id := f.queueLegacyInitial(t)
			f.startMode(t, "single_preview_quick")
			f.stepBase(t)
			f.stepBase(t)
			status := f.status(t)
			if status.Run.Progress.Processed != 0 || status.Run.Progress.Stale != 0 || status.Run.Preparation.InitialPassComplete {
				t.Fatalf("live triple classified finite work: %+v", status.Run)
			}
			var unclassified, delayed bool
			var cursor int64
			if e := pool.QueryRow(ctx, `SELECT w.classification IS NULL,COALESCE(r.schedule_cursor_ordinal,-1),j.available_at>clock_timestamp() FROM carlina.library_derivative_preparation_work_items w JOIN carlina.library_derivative_preparation_runs r ON r.run_id=w.run_id JOIN carlina.jobs j ON j.job_id=r.current_job_id WHERE w.run_id=$1::uuid`, f.run).Scan(&unclassified, &cursor, &delayed); e != nil {
				t.Fatal(e)
			}
			if !unclassified || cursor != -1 || !delayed {
				t.Fatalf("deferred work unclassified=%v cursor=%d delayed=%v", unclassified, cursor, delayed)
			}
			issued, e := f.jobs.Get(ctx, id)
			if e != nil || issued.State != jobs.StateQueued || issued.CancelRequestedAt != nil {
				t.Fatalf("issued operation changed: %+v %v", issued, e)
			}
			claimed, e := claimCatalogJobByID(ctx, pool, f.jobs, id, "media", "media.derivative_operation", "issued-triple", time.Minute)
			if e != nil {
				t.Fatal(e)
			}
			if finish == "publish" {
				target, e := f.repository.LoadDerivativeOperationTarget(ctx, claimed.CurrentLease(), operation)
				if e != nil {
					t.Fatal(e)
				}
				c := finitePreparationClaim{claimed, target}
				f.publish(t, c, 0, 1)
				f.step(t)
				f.assertNoFinalOperations(t)
				if f.status(t).Run.Preparation.InitialPassComplete {
					t.Fatal("open base cohort released initial barrier")
				}
				f.publish(t, c, 1, len(c.target.Items))
				f.complete(t, c)
			} else {
				if _, e := f.repository.FailDerivativeOperation(ctx, claimed.CurrentLease(), jobs.Failure{Code: "fixture.triple_failed", Message: "synthetic prior group failure", Retryable: false}); e != nil {
					t.Fatal(e)
				}
			}
			f.schedule(t)
			if finish == "publish" {
				if f.status(t).Run.Progress.AlreadyReady != 1 {
					t.Fatal("issued catalogue was not reused")
				}
			} else {
				initial := f.claimOperation(t, 0, false)
				if len(initial.target.Items) != 1 {
					t.Fatal("terminal triple did not permit exact single target")
				}
				f.publish(t, initial, 0, 1)
				f.complete(t, initial)
			}
			f.step(t)
			if !f.status(t).Run.Preparation.InitialPassComplete {
				t.Fatal("drained issued work did not release barrier")
			}
			f.step(t)
			final := f.claimOperation(t, 0, true)
			f.publish(t, final, 0, len(final.target.Items))
			f.complete(t, final)
			f.step(t)
			if r := f.readiness(t); r.FinalReady != 1 || r.Stale != 0 {
				t.Fatalf("issued work finite result=%+v", r)
			}
		})
	}

	t.Run("single_preview_missing_initial_is_accounted_and_not_admitted", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 2, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.startMode(t, "single_preview_quick")
		f.schedule(t)
		first := f.claimOperation(t, 0, false)
		f.publish(t, first, 0, 1)
		f.complete(t, first)
		if _, e := pool.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=(SELECT blob_id FROM carlina.derivatives WHERE derivative_id=$1::uuid)`, first.target.Items[0].DerivativeID); e != nil {
			t.Fatal(e)
		}
		f.step(t)
		f.assertNoFinalOperations(t)
		if r := f.readiness(t); r.InitialReady != 0 || r.Failed != 1 {
			t.Fatalf("lost initial was ready=%+v", r)
		}
		if f.status(t).Run.Preparation.InitialPassComplete {
			t.Fatal("other pending photo did not hold initial barrier")
		}
		second := f.claimOperation(t, 1, false)
		f.publish(t, second, 0, 1)
		f.complete(t, second)
		f.step(t)
		f.step(t)
		var admitted bool
		if e := pool.QueryRow(ctx, `SELECT final_operation_id IS NOT NULL FROM carlina.library_derivative_preparation_refinement_items WHERE run_id=$1::uuid AND ordinal=0`, f.run).Scan(&admitted); e != nil {
			t.Fatal(e)
		}
		if admitted {
			t.Fatal("missing initial admitted final work")
		}
		f.claimOperation(t, 1, true)
	})

	t.Run("empty_cutoff_is_finite", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 0, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.start(t)
		insertSchema54ReadyAsset(t, ctx, pool, f.library, f.originalStore, testsupport.Schema54Suffix("arr"))
		f.schedule(t)
		f.step(t)
		r := f.readiness(t)
		if r.Total != 0 || r.Phase != "completed" || !r.CohortClosed {
			t.Fatalf("empty finite readiness=%+v", r)
		}
	})

	t.Run("failed_initial_group_does_not_hold_other_photo", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 2, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.start(t)
		f.schedule(t)
		first := f.claimOperation(t, 0, false)
		failed, e := f.repository.FailDerivativeOperation(ctx, first.job.CurrentLease(), jobs.Failure{Code: "fixture.initial_failed", Message: "synthetic initial group failure", Retryable: false})
		if e != nil {
			t.Fatal(e)
		}
		if failed.State != jobs.StateDead {
			t.Fatalf("initial group failure state=%s, want dead", failed.State)
		}
		second := f.claimOperation(t, 1, false)
		f.publish(t, second, 0, len(second.target.Items))
		f.complete(t, second)
		f.step(t)
		if r := f.readiness(t); r.InitialReady != 1 || r.FinalReady != 0 || r.Failed != 1 || r.Pending != 1 {
			t.Fatalf("initial group failure accounting=%+v", r)
		}
		final := f.claimOperation(t, 1, true)
		f.publish(t, final, 0, len(final.target.Items))
		f.complete(t, final)
		f.step(t)
		if r := f.readiness(t); r.State != "clean" || r.Phase != "completed_with_issues" || !r.CohortClosed || r.Total != 2 || r.InitialReady != 1 || r.FinalReady != 1 || r.Failed != 1 || r.Pending != 0 || r.Stale != 0 {
			t.Fatalf("failed initial group held finite completion=%+v", r)
		}
	})
	t.Run("two_photos_partial_publication_failure_and_loss", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 2, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.start(t)
		f.schedule(t)
		f.assertTargets(t, []string{"catalogue/jpeg", "dense/jpeg", "micro/jpeg"}, []string{"catalogue/avif", "dense/avif", "micro/avif", "catalogue/jpeg", "dense/jpeg", "micro/jpeg"})
		if _, e := f.repository.StartDerivativePreparation(ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "refuse-active"}); !errors.Is(e, ErrDerivativePreparationNoRun) {
			t.Fatalf("active refinement Start=%v", e)
		}
		first := f.claimOperation(t, 0, false)
		f.publish(t, first, 0, 1)
		f.step(t)
		if r := f.readiness(t); r.InitialReady != 0 || r.Pending != 2 {
			t.Fatalf("partial initial=%+v", r)
		}
		f.publish(t, first, 1, len(first.target.Items))
		f.complete(t, first)
		f.step(t)
		if r := f.readiness(t); r.InitialReady != 1 || r.FinalReady != 0 || r.Pending != 2 {
			t.Fatalf("independent first photo=%+v", r)
		}
		final := f.claimOperation(t, 0, true)
		// The canonical digest attests all six final targets, but the operation
		// contains only the three missing AVIF targets. Matching JPEG is reused.
		if len(final.target.Items) != 3 {
			t.Fatalf("final missing subset=%d, want 3", len(final.target.Items))
		}
		for _, item := range final.target.Items {
			if item.Format.Key != "avif" {
				t.Fatal("matching JPEG was scheduled again")
			}
		}
		second := f.claimOperation(t, 1, false)
		if _, e := f.repository.FailDerivativeOperation(ctx, second.job.CurrentLease(), jobs.Failure{Code: "fixture.bad_file", Message: "synthetic media failure", Retryable: false}); e != nil {
			t.Fatal(e)
		}
		f.step(t)
		if r := f.readiness(t); r.Failed != 1 || r.Pending != 1 || r.InitialReady != 1 {
			t.Fatalf("one failure held other photo=%+v", r)
		}
		f.publish(t, final, 0, len(final.target.Items))
		f.complete(t, final)
		f.step(t)
		r := f.readiness(t)
		if r.Phase != "completed_with_issues" || r.FinalReady != 1 || r.Failed != 1 || r.Pending != 0 {
			t.Fatalf("accounted completion=%+v", r)
		}
		var epoch int64
		var unchanged bool
		if e := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, f.library).Scan(&epoch); e != nil {
			t.Fatal(e)
		}
		insertSchema54ReadyAsset(t, ctx, pool, f.library, f.originalStore, testsupport.Schema54Suffix("arr"))
		if e := pool.QueryRow(ctx, `SELECT generation=$2 FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, f.library, epoch).Scan(&unchanged); e != nil || !unchanged {
			t.Fatalf("unrelated arrival dirtied captured cohort: %v", e)
		}
		if f.readiness(t).Total != 2 {
			t.Fatal("cutoff expanded")
		}
		var output string
		if e := pool.QueryRow(ctx, `SELECT blob_id::text FROM carlina.derivatives WHERE derivative_id=$1::uuid`, final.target.Items[0].DerivativeID).Scan(&output); e != nil {
			t.Fatal(e)
		}
		if _, e := pool.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, output); e != nil {
			t.Fatal(e)
		}
		dirty := f.readiness(t)
		if dirty.State != "refreshing" || dirty.Total != 2 || dirty.InitialReady != 0 || dirty.FinalReady != 0 || dirty.Pending != 0 || dirty.Failed != 0 || dirty.Stale != 0 {
			t.Fatalf("dirty loss exposed stale counts=%+v", dirty)
		}
		if e := f.repository.ReconcileDerivativePreparationRefinement(ctx, 256); e != nil {
			t.Fatal(e)
		}
		f.step(t)
		if r = f.readiness(t); r.FinalReady != 0 || r.Failed != 2 || r.Phase != "completed_with_issues" {
			t.Fatalf("available output loss=%+v", r)
		}
		// Rebuilding the exact current output is a separate explicit intent. The
		// completed old plan must only observe it, never issue its own new attempt.
		if _, e := f.repository.StartDerivativePreparation(ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "explicit-recovery"}); e != nil {
			t.Fatal(e)
		}
	})
	t.Run("chosen_jxl_and_jpeg_compatibility_follow_initial_readiness", func(t *testing.T) {
		selection := derivativepolicy.Selection{Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGCatalogue, FallbackFormats: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityBalanced}
		f := newFinitePreparationFixture(t, ctx, pool, 1, selection)
		f.start(t)
		f.schedule(t)
		f.assertTargets(t, []string{"catalogue/jxl", "dense/jxl", "micro/jxl"}, []string{"catalogue/jxl", "dense/jxl", "micro/jxl", "catalogue/jpeg", "dense/jpeg", "micro/jpeg"})
		f.step(t)
		if e := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_refinement_items WHERE run_id=$1::uuid AND final_operation_id IS NOT NULL`, f.run).Scan(&f.scratch); e != nil || f.scratch != 0 {
			t.Fatalf("compatibility admitted before initial readiness: %v", e)
		}
		initial := f.claimOperation(t, 0, false)
		f.publish(t, initial, 0, len(initial.target.Items))
		f.complete(t, initial)
		f.step(t)
		final := f.claimOperation(t, 0, true)
		if len(final.target.Items) != 3 {
			t.Fatal("chosen-format output was reencoded")
		}
		for _, item := range final.target.Items {
			if item.Format.Key != "jpeg" {
				t.Fatal("compatibility phase selected wrong format")
			}
		}
		f.publish(t, final, 0, len(final.target.Items))
		f.complete(t, final)
		f.step(t)
		if r := f.readiness(t); r.Phase != "completed" || r.FinalReady != 1 {
			t.Fatalf("JXL completion=%+v", r)
		}
	})
	t.Run("cancel_after_scheduling_preserves_base_facts", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.startMode(t, "single_preview_quick")
		f.schedule(t)
		before := f.baseSnapshot(t)
		if _, e := f.repository.CancelDerivativePreparation(ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "finite-cancel"}); e != nil {
			t.Fatal(e)
		}
		if before != f.baseSnapshot(t) {
			t.Fatal("refinement cancellation rewrote sealed scheduling facts")
		}
		initial := f.claimOperation(t, 0, false)
		f.publish(t, initial, 0, len(initial.target.Items))
		f.complete(t, initial)
		f.step(t)
		r := f.readiness(t)
		if r.Phase != "cancelled" || r.FinalReady != 0 {
			t.Fatalf("cancelled observation=%+v", r)
		}
		if e := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_refinement_items WHERE run_id=$1::uuid AND final_operation_id IS NOT NULL`, f.run).Scan(&f.scratch); e != nil || f.scratch != 0 {
			t.Fatal("cancelled intent admitted final work")
		}
		if options := f.status(t).Run.Preparation; options == nil || options.PlanVersion != 2 || options.Mode != "single_preview_quick" {
			t.Fatalf("captured recovery mode=%+v", options)
		}
	})
	t.Run("durable_intent_survives_session_idle_expiry", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.start(t)
		if _, e := pool.Exec(ctx, `UPDATE carlina.sessions SET created_at=clock_timestamp()-interval '1 hour',idle_expires_at=clock_timestamp()-interval '1 second' WHERE session_id=$1::uuid`, f.actor.SessionID); e != nil {
			t.Fatal(e)
		}
		f.schedule(t)
		f.step(t)
		if e := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification='scheduled'`, f.run).Scan(&f.scratch); e != nil || f.scratch != 1 {
			t.Fatalf("idle expiry cancelled durable admission: %v", e)
		}
	})
	t.Run("dead_coordinator_requires_explicit_retry", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.startMode(t, "single_preview_quick")
		f.schedule(t)
		job := f.claimCoordinator(t)
		if _, e := f.repository.FailDerivativePreparationRefinement(ctx, job, jobs.Failure{Code: "fixture.dead", Message: "synthetic coordinator failure", Retryable: false}); e != nil {
			t.Fatal(e)
		}
		if r := f.readiness(t); r.Phase != "dead" {
			t.Fatalf("dead=%+v", r)
		}
		before := f.baseSnapshot(t)
		if e := f.repository.ReconcileDerivativePreparationRefinement(ctx, 256); e != nil {
			t.Fatal(e)
		}
		if r := f.readiness(t); r.Phase != "dead" {
			t.Fatal("reconciliation automatically retried exhausted coordinator")
		}
		if _, e := f.repository.RetryDerivativePreparation(ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 1, IdempotencyKey: "finite-retry"}); e != nil {
			t.Fatal(e)
		}
		if before != f.baseSnapshot(t) {
			t.Fatal("refinement retry reopened base run")
		}
		f.step(t)
		if r := f.readiness(t); r.Phase != "preparing" {
			t.Fatalf("retried=%+v", r)
		}
		if options := f.status(t).Run.Preparation; options == nil || options.PlanVersion != 2 || options.Mode != "single_preview_quick" {
			t.Fatalf("captured recovery mode=%+v", options)
		}
	})
	for _, mode := range []string{"policy", "single_preview_quick"} {
		for _, change := range []string{"focal", "revision", "blob", "membership", "auth_revision", "policy", "runtime"} {
			t.Run(mode+"_currentness_"+change, func(t *testing.T) {
				f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
				f.startMode(t, mode)
				f.schedule(t)
				switch change {
				case "focal":
					_, err = pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, f.assets[0].AssetID)
				case "revision":
					_, err = pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=NULL WHERE asset_id=$1::uuid`, f.assets[0].AssetID)
				case "blob":
					_, err = pool.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=$1::uuid`, f.assets[0].BlobID)
				case "membership":
					_, err = pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='viewer' WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.library, f.actor.UserID)
				case "auth_revision":
					_, err = pool.Exec(ctx, `UPDATE carlina.users SET auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, f.actor.UserID)
				case "policy":
					p, e := derivativepolicy.NewRepository(pool)
					if e != nil {
						t.Fatal(e)
					}
					_, err = p.Activate(ctx, derivativepolicy.Actor{UserID: f.actor.UserID, SessionID: f.actor.SessionID, CSRFHash: f.actor.CSRFHash, RequestID: "finite-policy-drift"}, derivativepolicy.ActivationInput{LibraryID: f.library, ExpectedGeneration: 2, Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJPEG, JPEGCompatibility: derivativepolicy.JPEGOnDemand, Quality: derivativepolicy.QualityBalanced}, IdempotencyKey: "policy-drift"})
				case "runtime":
					_, err = testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("rt"))
				}
				if err != nil {
					t.Fatal(err)
				}
				f.step(t)
				var phase string
				if e := pool.QueryRow(ctx, `SELECT phase FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid`, f.run).Scan(&phase); e != nil {
					t.Fatal(e)
				}
				if change == "policy" || change == "runtime" {
					if phase != "superseded" {
						t.Fatalf("phase=%s", phase)
					}
				} else if change == "membership" || change == "auth_revision" {
					if phase != "cancelled" {
						t.Fatalf("phase=%s", phase)
					}
				} else {
					r := f.readiness(t)
					if r.Stale != 1 || r.FinalReady != 0 {
						t.Fatalf("stale readiness=%+v", r)
					}
				}
			})
		}

	}
	t.Run("individual_initial_reuse_and_final_only_runtime_invalidation", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.publishInitialDirect(t)
		f.start(t)
		f.schedule(t)
		status := f.status(t)
		if status.Run.Progress.AlreadyReady != 1 || status.Run.Execution != nil {
			t.Fatalf("initial reuse=%+v", status.Run)
		}
		f.step(t)
		final := f.claimOperation(t, 0, true)
		f.publish(t, final, 0, len(final.target.Items))
		f.complete(t, final)
		f.step(t)
		if r := f.readiness(t); r.FinalReady != 1 || r.Phase != "completed" {
			t.Fatalf("final-only readiness=%+v", r)
		}
		if _, e := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("rt")); e != nil {
			t.Fatal(e)
		}
		if r := f.readiness(t); r.State != "refreshing" || r.FinalReady != 0 || r.InitialReady != 0 {
			t.Fatalf("runtime change retained final-only counts=%+v", r)
		}
		if e := f.repository.ReconcileDerivativePreparationRefinement(ctx, 256); e != nil {
			t.Fatal(e)
		}
		f.step(t)
		if r := f.readiness(t); r.Phase != "superseded" || r.FinalReady != 0 {
			t.Fatalf("runtime drift=%+v", r)
		}
	})
	t.Run("source_selection_withdrawal_is_stale", func(t *testing.T) {
		suffix := testsupport.Schema54Suffix("fs")
		source := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "finite.source."+suffix)
		repository, e := New(pool)
		if e != nil {
			t.Fatal(e)
		}
		queue, e := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
		if e != nil {
			t.Fatal(e)
		}
		actor := insertSchema56SessionForUser(t, ctx, pool, source.LibraryID, source.SourceOwnerID, suffix)
		f := &finitePreparationFixture{ctx: ctx, pool: pool, repository: repository, jobs: queue, library: source.LibraryID, actor: actor}
		f.startMode(t, "single_preview_quick")
		f.schedule(t)
		var epoch int64
		if e := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, f.library).Scan(&epoch); e != nil {
			t.Fatal(e)
		}
		// Unlike uncaptured source-stage fixtures, this object belongs to the
		// latest frozen cohort. Real changes must invalidate it once per
		// transaction, and rollback must preserve the preceding projection.
		tx, e := pool.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer rollback(tx)
		for range 2 {
			if _, e := tx.Exec(ctx, `UPDATE carlina.source_objects SET etag=etag||'.captured' WHERE source_object_id=$1::uuid`, source.SourceObjectID); e != nil {
				t.Fatal(e)
			}
		}
		var changedEpoch int64
		if e := tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, f.library).Scan(&changedEpoch); e != nil || changedEpoch != epoch+1 {
			t.Fatalf("captured source changes epoch=%d, want %d: %v", changedEpoch, epoch+1, e)
		}
		if e := tx.Rollback(ctx); e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, `DELETE FROM carlina.source_selection_decisions WHERE source_object_id=$1::uuid`, source.SourceObjectID); e != nil {
			t.Fatal(e)
		}
		if e := pool.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, f.library).Scan(&changedEpoch); e != nil || changedEpoch != epoch+1 {
			t.Fatalf("captured selection withdrawal epoch=%d, want %d: %v", changedEpoch, epoch+1, e)
		}
		f.step(t)
		if r := f.readiness(t); r.Total != 2 || r.Stale != 1 || r.FinalReady != 0 {
			t.Fatalf("withdrawn source=%+v", r)
		}
	})
	t.Run("ordinary_reconciliation_and_expired_lease", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.startMode(t, "single_preview_quick")
		if e := f.repository.ReconcileDerivativePreparationRefinement(ctx, 256); e != nil {
			t.Fatal(e)
		}
		f.schedule(t)
		job := f.claimCoordinator(t)
		if _, e := pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE job_id=$1::uuid`, job.ID); e != nil {
			t.Fatal(e)
		}
		if _, e := f.jobs.ReapExpiredJobs(ctx); e != nil {
			t.Fatal(e)
		}
		if _, e := f.repository.ProcessDerivativePreparationRefinement(ctx, job); !errors.Is(e, jobs.ErrLeaseLost) {
			t.Fatalf("expired worker=%v", e)
		}
		restarted, e := New(pool)
		if e != nil {
			t.Fatal(e)
		}
		f.repository = restarted
		if e = f.repository.ReconcileDerivativePreparationRefinement(ctx, 256); e != nil {
			t.Fatal(e)
		}
		f.step(t)
		if r := f.readiness(t); r.Phase != "preparing" || r.Pending != 1 {
			t.Fatalf("restart readiness=%+v", r)
		}
		if options := f.status(t).Run.Preparation; options == nil || options.PlanVersion != 2 || options.Mode != "single_preview_quick" {
			t.Fatalf("captured recovery mode=%+v", options)
		}
	})
	t.Run("late_targets_and_link_rewrites_rejected", func(t *testing.T) {
		f := newFinitePreparationFixture(t, ctx, pool, 1, derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
		f.start(t)
		f.schedule(t)
		queries := []string{
			`UPDATE carlina.library_derivative_preparation_refinement_items SET final_plan_digest=repeat('a',64) WHERE run_id=$1::uuid`,
			`UPDATE carlina.library_derivative_preparation_refinement_items SET final_operation_id=(SELECT operation_id FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid LIMIT 1) WHERE run_id=$1::uuid`,
			`INSERT INTO carlina.library_derivative_preparation_refinement_variants SELECT run_id,work_ordinal,20,variant_id,priority,service_level FROM carlina.library_derivative_preparation_refinement_variants WHERE run_id=$1::uuid LIMIT 1`,
			`UPDATE carlina.library_derivative_preparation_refinement_variants SET priority=100 WHERE run_id=$1::uuid`,
			`UPDATE carlina.library_derivative_preparation_refinement_plans SET actor_auth_revision=actor_auth_revision+1 WHERE run_id=$1::uuid`,
		}
		for _, query := range queries {
			if _, e := pool.Exec(ctx, query, f.run); e == nil {
				t.Fatalf("invalid mutation committed: %s", query)
			}
		}
		if strings.Contains(derivativePreparationReadinessSQL, "work_items") || strings.Contains(derivativePreparationReadinessSQL, "derivatives ") {
			t.Fatal("Status scans per-photo evidence")
		}
		if e := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_refinement_shards WHERE run_id=$1::uuid`, f.run).Scan(&f.scratch); e != nil || f.scratch != 64 {
			t.Fatal("readiness shards are not fixed64")
		}
	})
}

type finitePreparationFixture struct {
	ctx                                  context.Context
	pool                                 *pgxpool.Pool
	repository                           *Repository
	jobs                                 *jobs.Repository
	library, originalStore, run, backend string
	actor                                DerivativePreparationActor
	assets                               []schema54Asset
	scratch                              int64
}
type finitePreparationClaim struct {
	job    jobs.Job
	target DerivativeOperationTarget
}

func newFinitePreparationFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, count int, selection derivativepolicy.Selection) *finitePreparationFixture {
	t.Helper()
	suffix := testsupport.Schema54Suffix("finite")
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, suffix)
	if err != nil {
		t.Fatal(err)
	}
	policy := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err = testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policy); err != nil {
		t.Fatal(err)
	}
	policies, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := DerivativePreparationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "finite-prepare"}
	if _, err = policies.Activate(ctx, derivativepolicy.Actor{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: actor.CSRFHash, RequestID: actor.RequestID}, derivativepolicy.ActivationInput{LibraryID: fixture.LibraryID, ExpectedGeneration: 1, Selection: selection, IdempotencyKey: "finite-policy"}); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := runtime.ResolveActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repository.SetMediaRuntimeFence(func(ctx context.Context, tx pgx.Tx) error { return runtime.CheckActiveInTransaction(ctx, tx, snapshot) })
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	f := &finitePreparationFixture{ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, library: fixture.LibraryID, originalStore: fixture.OriginalStoreID, actor: actor}
	if err = pool.QueryRow(ctx, `SELECT backend_key FROM carlina.stores WHERE store_id=$1::uuid`, fixture.DerivativeStoreID).Scan(&f.backend); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < count; i++ {
		a := insertSchema54ReadyAsset(t, ctx, pool, f.library, f.originalStore, fmt.Sprintf("%s-%d", suffix, i))
		f.assets = append(f.assets, a)
	}
	return f
}
func (f *finitePreparationFixture) start(t *testing.T) {
	t.Helper()
	f.startMode(t, "policy")
}
func (f *finitePreparationFixture) startMode(t *testing.T, mode string) {
	t.Helper()
	if _, err := f.repository.StartDerivativePreparation(f.ctx, f.actor, f.library, DerivativePreparationInput{ExpectedGeneration: 0, IdempotencyKey: "finite-start", PreparationMode: mode}); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT latest_run_id::text FROM carlina.library_derivative_preparation_states WHERE library_id=$1::uuid`, f.library).Scan(&f.run); err != nil {
		t.Fatal(err)
	}
}
func (f *finitePreparationFixture) schedule(t *testing.T) {
	t.Helper()
	for i := 0; i < 10; i++ {
		var state, id string
		if err := f.pool.QueryRow(f.ctx, `SELECT state,current_job_id::text FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid`, f.run).Scan(&state, &id); err != nil {
			t.Fatal(err)
		}
		if state == "completed" {
			return
		}
		if _, err := f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, id); err != nil {
			t.Fatal(err)
		}
		job, err := claimCatalogJobByID(f.ctx, f.pool, f.jobs, id, "media", DerivativePreparationJobKind, "finite-base", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.repository.ProcessDerivativePreparation(f.ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("base preparation did not finish within bounded fixture pages")
}
func (f *finitePreparationFixture) status(t *testing.T) DerivativePreparationStatus {
	t.Helper()
	s, e := f.repository.DerivativePreparationStatus(f.ctx, f.actor, f.library)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func (f *finitePreparationFixture) readiness(t *testing.T) DerivativePreparationReadiness {
	t.Helper()
	s := f.status(t)
	if s.Run == nil || s.Run.Readiness == nil {
		t.Fatalf("missing readiness: %+v", s)
	}
	return *s.Run.Readiness
}
func (f *finitePreparationFixture) claimCoordinator(t *testing.T) jobs.Job {
	t.Helper()
	var id string
	if e := f.pool.QueryRow(f.ctx, `SELECT current_job_id::text FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid`, f.run).Scan(&id); e != nil {
		t.Fatal(e)
	}
	if _, e := f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, id); e != nil {
		t.Fatal(e)
	}
	job, e := claimCatalogJobByID(f.ctx, f.pool, f.jobs, id, "media", DerivativePreparationRefinementJobKind, "finite-refinement", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	return job
}
func (f *finitePreparationFixture) step(t *testing.T) {
	t.Helper()
	job := f.claimCoordinator(t)
	if _, e := f.repository.ProcessDerivativePreparationRefinement(f.ctx, job); e != nil {
		t.Fatal(e)
	}
}
func (f *finitePreparationFixture) claimOperation(t *testing.T, ordinal int64, final bool) finitePreparationClaim {
	t.Helper()
	var operation, id string
	query := `SELECT operation_id::text FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND ordinal=$2`
	if final {
		query = `SELECT final_operation_id::text FROM carlina.library_derivative_preparation_refinement_items WHERE run_id=$1::uuid AND ordinal=$2`
	}
	if e := f.pool.QueryRow(f.ctx, query, f.run, ordinal).Scan(&operation); e != nil {
		t.Fatal(e)
	}
	if e := f.pool.QueryRow(f.ctx, `SELECT job_id::text FROM carlina.derivative_operations WHERE operation_id=$1::uuid`, operation).Scan(&id); e != nil {
		t.Fatal(e)
	}
	job, e := claimCatalogJobByID(f.ctx, f.pool, f.jobs, id, "media", "media.derivative_operation", "finite-render", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	target, e := f.repository.LoadDerivativeOperationTarget(f.ctx, job.CurrentLease(), operation)
	if e != nil {
		t.Fatal(e)
	}
	return finitePreparationClaim{job, target}
}
func (f *finitePreparationFixture) publish(t *testing.T, c finitePreparationClaim, start, end int) {
	t.Helper()
	for _, item := range c.target.Items[start:end] {
		target := derivativeOperationItemTarget(c.target, item)
		body := "finite-synthetic-" + target.VariantID + "-" + target.RevisionID
		digest := sha256.Sum256([]byte(body))
		sha := hex.EncodeToString(digest[:])
		key, e := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key, target.Format.Extension, sha)
		if e != nil {
			t.Fatal(e)
		}
		artifact := DerivativeArtifact{BackendKey: f.backend, ObjectKey: key, SHA256: sha, Bytes: int64(len(body)), MediaType: target.Format.MediaType, Width: min(target.SourceWidth, target.Recipe.Width), Height: min(target.SourceHeight, target.Recipe.Height), Encoder: "fixture", EncoderVersion: "finite-v1", ProfileSHA256: strings.Repeat("b", 64)}
		if e = f.repository.PublishDerivativeOperationTarget(f.ctx, c.job.CurrentLease(), c.target, item, artifact); e != nil {
			t.Fatal(e)
		}
	}
}
func (f *finitePreparationFixture) complete(t *testing.T, c finitePreparationClaim) {
	t.Helper()
	if _, e := f.repository.CompleteDerivativeOperation(f.ctx, c.job.CurrentLease(), c.target); e != nil {
		t.Fatal(e)
	}
}
func (f *finitePreparationFixture) baseSnapshot(t *testing.T) string {
	t.Helper()
	var result string
	if e := f.pool.QueryRow(f.ctx, `SELECT jsonb_build_array(to_jsonb(r),(SELECT current_run_id FROM carlina.library_derivative_preparation_states WHERE library_id=r.library_id))::text FROM carlina.library_derivative_preparation_runs r WHERE run_id=$1::uuid`, f.run).Scan(&result); e != nil {
		t.Fatal(e)
	}
	return result
}
func (f *finitePreparationFixture) assertTargets(t *testing.T, initial, final []string) {
	t.Helper()
	for phase, want := range map[string][]string{"initial": initial, "final": final} {
		table := "library_derivative_preparation_work_item_variants"
		if phase == "final" {
			table = "library_derivative_preparation_refinement_variants"
		}
		rows, e := f.pool.Query(f.ctx, `SELECT w.work_ordinal,array_agg(r.recipe_key||'/'||fm.format_key ORDER BY w.variant_ordinal) FROM carlina.`+table+` w JOIN carlina.derivative_variants v ON v.variant_id=w.variant_id JOIN carlina.derivative_recipes r ON r.recipe_id=v.recipe_id JOIN carlina.derivative_formats fm ON fm.format_id=v.format_id WHERE w.run_id=$1::uuid GROUP BY w.work_ordinal ORDER BY w.work_ordinal`, f.run)
		if e != nil {
			t.Fatal(e)
		}
		for rows.Next() {
			var ordinal int64
			var got []string
			if e = rows.Scan(&ordinal, &got); e != nil {
				rows.Close()
				t.Fatal(e)
			}
			if !reflect.DeepEqual(got, want) {
				rows.Close()
				t.Fatalf("%s ordinal%d targets=%v want=%v", phase, ordinal, got, want)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			t.Fatal(e)
		}
	}
}

func (f *finitePreparationFixture) publishInitialDirect(t *testing.T) {
	t.Helper()
	target := inspectionTargetForRuntimeAcceptance(t, f.ctx, f.pool, f.assets[0].RevisionID)
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer rollback(tx)
	scope, policy, _, e := loadAutomaticDerivativePolicy(f.ctx, tx, f.library)
	if e != nil {
		t.Fatal(e)
	}
	source, e := automaticDerivativeSourceFacts(target)
	if e != nil {
		t.Fatal(e)
	}
	plan, e := derivativepolicy.Prepare(source, policy, derivativepolicy.PreparationFollowPolicy)
	if e != nil {
		t.Fatal(e)
	}
	stored, e := loadAutomaticV2Variants(f.ctx, tx, scope.PolicyID)
	if e != nil {
		t.Fatal(e)
	}
	variants, e := preparationDecisionVariants(plan.Initial, stored, false)
	if e != nil {
		t.Fatal(e)
	}
	var revision derivativeRevision
	if e = tx.QueryRow(f.ctx, `SELECT r.revision_id::text,r.asset_id::text,r.library_id::text,a.focal_revision FROM carlina.asset_revisions r JOIN carlina.assets a USING(asset_id,library_id) WHERE r.revision_id=$1::uuid`, target.RevisionID).Scan(&revision.RevisionID, &revision.AssetID, &revision.LibraryID, &revision.FocalRevision); e != nil {
		t.Fatal(e)
	}
	attempts := []derivativeAttemptResult{}
	for _, variant := range variants {
		attempt, e := scheduleDerivativeAttemptResultWithPurpose(f.ctx, tx, f.jobs, revision, variant, scope, 0, "ordinary")
		if e != nil {
			t.Fatal(e)
		}
		attempts = append(attempts, attempt)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	for _, attempt := range attempts {
		job, e := claimCatalogJobByID(f.ctx, f.pool, f.jobs, attempt.JobID, "media", "media.derivative", "finite-direct", time.Minute)
		if e != nil {
			t.Fatal(e)
		}
		current, e := f.repository.LoadDerivativeTarget(f.ctx, job.CurrentLease(), attempt.DerivativeID)
		if e != nil {
			t.Fatal(e)
		}
		body := "finite-direct-" + current.VariantID + "-" + current.RevisionID
		digest := sha256.Sum256([]byte(body))
		sha := hex.EncodeToString(digest[:])
		key, e := storage.DerivativeObjectKey(current.LibraryID, current.Format.Key, current.Format.Extension, sha)
		if e != nil {
			t.Fatal(e)
		}
		artifact := DerivativeArtifact{BackendKey: current.DestinationBackendKey, ObjectKey: key, SHA256: sha, Bytes: int64(len(body)), MediaType: current.Format.MediaType, Width: min(current.SourceWidth, current.Recipe.Width), Height: min(current.SourceHeight, current.Recipe.Height), Encoder: "fixture", EncoderVersion: "finite-direct-v1", ProfileSHA256: strings.Repeat("b", 64)}
		if _, e = f.repository.CompleteDerivative(f.ctx, job.CurrentLease(), current, artifact); e != nil {
			t.Fatal(e)
		}
	}
}

func (f *finitePreparationFixture) assertNoFinalOperations(t *testing.T) {
	t.Helper()
	var count int
	if e := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.library_derivative_preparation_refinement_items WHERE run_id=$1::uuid AND final_operation_id IS NOT NULL`, f.run).Scan(&count); e != nil {
		t.Fatal(e)
	}
	if count != 0 {
		t.Fatalf("initial barrier admitted %d final operations", count)
	}
}

func (f *finitePreparationFixture) stepRecent(t *testing.T) {
	t.Helper()
	var id string
	if e := f.pool.QueryRow(f.ctx, `SELECT job_id::text FROM carlina.library_background_pregeneration_jobs WHERE library_id=$1::uuid AND state='queued' ORDER BY created_at DESC LIMIT 1`, f.library).Scan(&id); e != nil {
		t.Fatal(e)
	}
	if _, e := f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, id); e != nil {
		t.Fatal(e)
	}
	job, e := claimCatalogJobByID(f.ctx, f.pool, f.jobs, id, "media", BackgroundPregenerationJobKind, "single-preview-recent", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.repository.ProcessBackgroundPregeneration(f.ctx, job); e != nil {
		t.Fatal(e)
	}
}

func (f *finitePreparationFixture) operationCount(t *testing.T) int64 {
	t.Helper()
	var count int64
	if e := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE library_id=$1::uuid`, f.library).Scan(&count); e != nil {
		t.Fatal(e)
	}
	return count
}

func (f *finitePreparationFixture) stepBase(t *testing.T) {
	t.Helper()
	var id string
	if e := f.pool.QueryRow(f.ctx, `SELECT current_job_id::text FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid`, f.run).Scan(&id); e != nil {
		t.Fatal(e)
	}
	if _, e := f.pool.Exec(f.ctx, `UPDATE carlina.jobs SET available_at=clock_timestamp() WHERE job_id=$1::uuid AND state='queued'`, id); e != nil {
		t.Fatal(e)
	}
	job, e := claimCatalogJobByID(f.ctx, f.pool, f.jobs, id, "media", DerivativePreparationJobKind, "single-preview-base", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.repository.ProcessDerivativePreparation(f.ctx, job); e != nil {
		t.Fatal(e)
	}
}

func (f *finitePreparationFixture) queueLegacyInitial(t *testing.T) (string, string) {
	t.Helper()
	target := inspectionTargetForRuntimeAcceptance(t, f.ctx, f.pool, f.assets[0].RevisionID)
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer rollback(tx)
	scope, policy, _, e := loadAutomaticDerivativePolicy(f.ctx, tx, f.library)
	if e != nil {
		t.Fatal(e)
	}
	source, e := automaticDerivativeSourceFacts(target)
	if e != nil {
		t.Fatal(e)
	}
	plan, e := derivativepolicy.Prepare(source, policy, derivativepolicy.PreparationFollowPolicy)
	if e != nil {
		t.Fatal(e)
	}
	stored, e := loadAutomaticV2Variants(f.ctx, tx, scope.PolicyID)
	if e != nil {
		t.Fatal(e)
	}
	variants, e := preparationDecisionVariants(plan.Initial, stored, false)
	if e != nil {
		t.Fatal(e)
	}
	scheduled, e := f.repository.scheduleAutomaticDerivativeOperation(f.ctx, tx, target, scope, variants)
	if e != nil {
		t.Fatal(e)
	}
	var id string
	if e = tx.QueryRow(f.ctx, `SELECT job_id::text FROM carlina.derivative_operations WHERE operation_id=$1::uuid`, scheduled.OperationID).Scan(&id); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	return scheduled.OperationID, id
}

func (f *finitePreparationFixture) stepRecentWithStateSerialization(t *testing.T) {
	t.Helper()
	// A recent worker must wait on the same durable state serialization point
	// as the already committed Start, before obtaining profile/library locks.
	tx, e := f.pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer rollback(tx)
	if _, e = lockDerivativePreparationState(f.ctx, tx, f.library); e != nil {
		t.Fatal(e)
	}
	var blocker int32
	if e = tx.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&blocker); e != nil {
		t.Fatal(e)
	}
	var id string
	if e = f.pool.QueryRow(f.ctx, `SELECT job_id::text FROM carlina.library_background_pregeneration_jobs WHERE library_id=$1::uuid AND state='queued' ORDER BY created_at DESC LIMIT 1`, f.library).Scan(&id); e != nil {
		t.Fatal(e)
	}
	job, e := claimCatalogJobByID(f.ctx, f.pool, f.jobs, id, "media", BackgroundPregenerationJobKind, "single-preview-serialized-recent", time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	result := make(chan error, 1)
	runCtx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	go func() { _, e := f.repository.ProcessBackgroundPregeneration(runCtx, job); result <- e }()
	deadline := time.Now().Add(5 * time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		if e = f.pool.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)) AND wait_event_type='Lock' AND query LIKE '%library_derivative_preparation_states%')`, blocker).Scan(&waiting); e != nil {
			t.Fatal(e)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		t.Fatal("recent worker did not serialize on preparation state")
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-result; e != nil {
		t.Fatal(e)
	}
}
