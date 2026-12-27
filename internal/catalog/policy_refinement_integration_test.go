//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"sort"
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

// Subtests share one database and use distinct libraries without parallel
// execution.
func TestPolicyRefinementPostgreSQL(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal("open policy refinement database failed")
	}
	t.Cleanup(pool.Close)
	t.Run("default and generation CAS", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("refinement-default"))
		actor := refinementActor(fixture)
		profile, err := repository.BackgroundPregenerationProfile(ctx, actor, fixture.LibraryID)
		if err != nil {
			t.Fatal(err)
		}
		if profile.Generation != 1 || profile.Mode != "policy_refinement" || profile.RecentDays != 30 || profile.RecentLimit != 1000 || profile.LightboxRecentLimit != 100 || profile.MaxOutstanding != 64 || profile.MaxSchedulePerPass != 2 || len(profile.Recipes) != 0 || len(profile.Formats) != 0 {
			t.Fatalf("automatic refinement default=%+v", profile)
		}
		profile.Mode = "off"
		profile, err = repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 1, Profile: profile})
		if err != nil || profile.Generation != 2 {
			t.Fatalf("off update=%+v, %v", profile, err)
		}
		if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 1, Profile: profile}); !errors.Is(err, ErrBackgroundPregenerationConflict) {
			t.Fatalf("replayed generation update=%v", err)
		}
		manager := insertSchema59MemberSession(t, ctx, pool, fixture.LibraryID, actor.UserID, "manager", testsupport.Schema54Suffix("refinement-manager"), true)
		profile.Mode = "policy_refinement"
		profile, err = repository.ReplaceBackgroundPregenerationProfile(ctx, manager, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 2, Profile: profile})
		if err != nil || profile.Generation != 3 || profile.Mode != "policy_refinement" {
			t.Fatalf("manager selects refinement=%+v, %v", profile, err)
		}
	})

	t.Run("per photo initial barrier and autonomous rich refinement", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("refinement-phases"))
		first := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("refinement-first"))
		second := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("refinement-second"))
		if first.AssetID == second.AssetID || first.SHA256 == second.SHA256 {
			t.Fatal("fixture did not create distinct synthetic source assets")
		}
		// Only the newest photo qualifies for speculative lightbox output.
		refinementReplaceProfile(t, ctx, repository, fixture, func(profile *BackgroundPregenerationProfile) {
			profile.LightboxRecentLimit = 1
		})
		refinementProcessNext(t, ctx, pool, repository, fixture.LibraryID)
		for _, asset := range []schema54Asset{first, second} {
			refinementAssertTargets(t, ctx, pool, asset.RevisionID, []string{"catalogue:jpeg:immediate_catalogue", "dense:jpeg:immediate_catalogue", "micro:jpeg:immediate_catalogue"})
		}
		if countBackgroundOperations(t, ctx, pool, fixture.LibraryID) != 2 {
			t.Fatal("initial pass must create one JPEG operation per photo")
		}
		var initialPriorityViolations int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND job.priority<>700`, fixture.LibraryID).Scan(&initialPriorityViolations); err != nil || initialPriorityViolations != 0 {
			t.Fatalf("initial operation priority violations=%d, %v", initialPriorityViolations, err)
		}
		firstJob, firstTarget := refinementClaimOperation(t, ctx, pool, repository, first.RevisionID)
		secondJob, secondTarget := refinementClaimOperation(t, ctx, pool, repository, second.RevisionID)
		// Publishing just one initial member must not unlock AVIF/lightbox.
		refinementPublish(t, ctx, repository, firstJob, firstTarget, firstTarget.Items[0])
		refinementReconcileNext(t, ctx, pool, repository, fixture.LibraryID)
		if countBackgroundOperations(t, ctx, pool, fixture.LibraryID) != 2 {
			t.Fatal("partial initial publication scheduled final work")
		}
		// Complete one photo; the other remains partial/not-ready. There is no
		// cross-photo barrier, and reconciliation after repository recreation
		// is the ordinary restart path rather than a publication wake.
		for _, item := range secondTarget.Items {
			refinementPublish(t, ctx, repository, secondJob, secondTarget, item)
		}
		refinementComplete(t, ctx, repository, secondJob, secondTarget)
		restarted, err := New(pool)
		if err != nil {
			t.Fatal(err)
		}
		refinementReconcileNext(t, ctx, pool, restarted, fixture.LibraryID)
		refinementAssertTargets(t, ctx, pool, second.RevisionID, []string{"catalogue:jpeg:immediate_catalogue", "dense:jpeg:immediate_catalogue", "micro:jpeg:immediate_catalogue", "catalogue:avif:rich_background", "dense:avif:rich_background", "micro:avif:rich_background", "lightbox:avif:rich_background"})
		refinementAssertTargets(t, ctx, pool, first.RevisionID, []string{"catalogue:jpeg:immediate_catalogue", "dense:jpeg:immediate_catalogue", "micro:jpeg:immediate_catalogue"})
		for _, item := range firstTarget.Items[1:] {
			refinementPublish(t, ctx, repository, firstJob, firstTarget, item)
		}
		refinementComplete(t, ctx, repository, firstJob, firstTarget)
		refinementReconcileNext(t, ctx, pool, repository, fixture.LibraryID)
		refinementAssertTargets(t, ctx, pool, first.RevisionID, []string{"catalogue:jpeg:immediate_catalogue", "dense:jpeg:immediate_catalogue", "micro:jpeg:immediate_catalogue", "catalogue:avif:rich_background", "dense:avif:rich_background", "micro:avif:rich_background"})
		var wrongPriority int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND EXISTS(SELECT 1 FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id AND member.service_level='rich_background') AND job.priority<>100`, fixture.LibraryID).Scan(&wrongPriority); err != nil || wrongPriority != 0 {
			t.Fatalf("rich operation priority violations=%d, %v", wrongPriority, err)
		}
		// Prepared delivery remains preferred while scheduling is paused.
		finalJob, finalTarget := refinementClaimOperation(t, ctx, pool, repository, first.RevisionID)
		for _, item := range finalTarget.Items {
			refinementPublish(t, ctx, repository, finalJob, finalTarget, item)
		}
		refinementComplete(t, ctx, repository, finalJob, finalTarget)
		refinementReplaceProfile(t, ctx, repository, fixture, func(profile *BackgroundPregenerationProfile) { profile.Mode = "off" })
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rollback(tx)
		policies, err := loadBrowserDerivativePolicies(ctx, tx, []string{fixture.LibraryID})
		if err != nil || !reflect.DeepEqual(policies[fixture.LibraryID].Projection.CatalogueFormats, []string{"avif", "jpeg"}) {
			t.Fatalf("paused prepared read preference is incorrect: %v", err)
		}
		// Both encodings remain attached; changing the preference never
		// mutates policy digests or deletes the retained JPEG fallback.
		var readyFormats []string
		rows, err := tx.Query(ctx, `SELECT format.format_key FROM carlina.derivatives derivative JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id JOIN carlina.derivative_formats format ON format.format_id=variant.format_id JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id AND blob.state='available' WHERE derivative.revision_id=$1::uuid AND recipe.recipe_key='catalogue' ORDER BY format.format_key`, first.RevisionID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var format string
			if err = rows.Scan(&format); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			readyFormats = append(readyFormats, format)
		}
		err = rows.Err()
		rows.Close()
		if err != nil || !reflect.DeepEqual(readyFormats, []string{"avif", "jpeg"}) {
			t.Fatalf("retained prepared formats=%v, %v", readyFormats, err)
		}
	})

	t.Run("unavailable blob and focal witnesses do not unlock refinement", func(t *testing.T) {
		fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("refinement-readiness"))
		asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("refinement-unavailable"))
		refinementProcessNext(t, ctx, pool, repository, fixture.LibraryID)
		job, target := refinementClaimOperation(t, ctx, pool, repository, asset.RevisionID)
		for _, item := range target.Items {
			refinementPublish(t, ctx, repository, job, target, item)
		}
		refinementComplete(t, ctx, repository, job, target)
		refinementAssertReady(t, ctx, pool, target, true)
		if _, err := pool.Exec(ctx, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=(SELECT blob_id FROM carlina.derivatives WHERE derivative_id=$1::uuid)`, target.Items[0].DerivativeID); err != nil {
			t.Fatal(err)
		}
		refinementAssertReady(t, ctx, pool, target, false)
		refinementReconcileNext(t, ctx, pool, repository, fixture.LibraryID)
		refinementAssertTargets(t, ctx, pool, asset.RevisionID, []string{"catalogue:jpeg:immediate_catalogue", "catalogue:jpeg:immediate_catalogue", "dense:jpeg:immediate_catalogue", "micro:jpeg:immediate_catalogue"})
		// Current regeneration creates a fresh attempt for the unavailable
		// initial output, preserving terminal publication history. It must not
		// admit final work while that replacement remains unpublished.
		var replacementID, replacementService, replacementState string
		var replacementGeneration int
		if err := pool.QueryRow(ctx, `SELECT member.derivative_id::text,member.generation,
			member.service_level,job.state
			FROM carlina.derivatives member
			JOIN carlina.derivative_operations operation ON operation.operation_id=member.operation_id
			JOIN carlina.jobs job ON job.job_id=operation.job_id
			WHERE member.revision_id=$1::uuid AND member.variant_id=$2::uuid
			  AND member.generation>$3 ORDER BY member.generation DESC LIMIT 1`,
			target.RevisionID, target.Items[0].VariantID, target.Items[0].Generation,
		).Scan(&replacementID, &replacementGeneration, &replacementService, &replacementState); err != nil {
			t.Fatal(err)
		}
		if replacementID == target.Items[0].DerivativeID || replacementGeneration != target.Items[0].Generation+1 ||
			replacementService != "immediate_catalogue" || replacementState != "queued" {
			t.Fatalf("unavailable initial output replacement=%s/%d/%s/%s", replacementID, replacementGeneration, replacementService, replacementState)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.blobs SET state='available' WHERE blob_id=(SELECT blob_id FROM carlina.derivatives WHERE derivative_id=$1::uuid)`, target.Items[0].DerivativeID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, asset.AssetID); err != nil {
			t.Fatal(err)
		}
		staleFocal := target
		staleFocal.SourceFocalRevision++
		refinementAssertReady(t, ctx, pool, staleFocal, false)
		readTx, readErr := pool.Begin(ctx)
		if readErr != nil {
			t.Fatal(readErr)
		}
		_, readErr = loadRequestedDerivativeStates(ctx, readTx, asset.RevisionID, []string{target.Items[0].VariantID}, derivativePolicyScope{BindingID: target.PolicyBindingID, Generation: target.PolicyBindingGeneration})
		_ = readTx.Rollback(ctx)
		if readErr == nil {
			t.Fatal("requested-state query accepted an old crop without a current focal witness")
		}
		refinementReconcileNext(t, ctx, pool, repository, fixture.LibraryID)
		// The new focal revision schedules fresh initial JPEG only. The old
		// ready crop must never override its pending requested-state row.
		_, current := refinementClaimOperation(t, ctx, pool, repository, asset.RevisionID)
		if current.SourceFocalRevision != target.SourceFocalRevision+1 {
			t.Fatal("new operation did not capture current focal revision")
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rollback(tx)
		states, err := loadRequestedDerivativeStates(ctx, tx, asset.RevisionID, []string{current.Items[0].VariantID}, derivativePolicyScope{BindingID: current.PolicyBindingID, Generation: current.PolicyBindingGeneration})
		if err != nil || len(states) != 1 || states[0].State == "ready" || states[0].Derivative != nil {
			t.Fatalf("old focal crop reported ready for current pending work: %v", err)
		}
	})

	for _, format := range []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG, derivativepolicy.FormatJXL} {
		t.Run("advanced direct "+string(format), func(t *testing.T) {
			fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("refinement-direct"))
			refinementActivate(t, ctx, pool, fixture, derivativepolicy.Selection{Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: format, JPEGCompatibility: derivativepolicy.JPEGOnDemand, Quality: derivativepolicy.QualityBalanced})
			asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("refinement-direct-photo"))
			refinementReplaceProfile(t, ctx, repository, fixture, func(profile *BackgroundPregenerationProfile) { profile.LightboxRecentLimit = 0 })
			refinementProcessNext(t, ctx, pool, repository, fixture.LibraryID)
			refinementAssertTargets(t, ctx, pool, asset.RevisionID, []string{"catalogue:" + string(format) + ":immediate_catalogue", "dense:" + string(format) + ":immediate_catalogue", "micro:" + string(format) + ":immediate_catalogue"})
			job, target := refinementClaimOperation(t, ctx, pool, repository, asset.RevisionID)
			for _, item := range target.Items {
				refinementPublish(t, ctx, repository, job, target, item)
			}
			refinementComplete(t, ctx, repository, job, target)
			refinementReconcileNext(t, ctx, pool, repository, fixture.LibraryID)
			if countBackgroundOperations(t, ctx, pool, fixture.LibraryID) != 1 {
				t.Fatal("identical initial/final targets caused another encoding operation")
			}
		})
	}

	t.Run("profile policy and runtime drift fence captured coordinators", func(t *testing.T) {
		for _, drift := range []string{"profile", "policy", "runtime"} {
			t.Run(drift, func(t *testing.T) {
				fixture, repository := setupSchema59V3Fixture(t, ctx, pool, testsupport.Schema54Suffix("refinement-drift"))
				_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("refinement-drift-photo"))
				coordinatorID, jobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
				switch drift {
				case "profile":
					refinementReplaceProfile(t, ctx, repository, fixture, func(profile *BackgroundPregenerationProfile) { profile.Mode = "off" })
				case "policy":
					refinementActivate(t, ctx, pool, fixture, derivativepolicy.Selection{Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGOnDemand, Quality: derivativepolicy.QualityBalanced})
				case "runtime":
					_, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("refinement-new-runtime"))
					if err != nil {
						t.Fatal(err)
					}
				}
				refinementProcessJob(t, ctx, pool, repository, jobID)
				var state string
				if err := pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, coordinatorID).Scan(&state); err != nil || state != "stale" {
					t.Fatalf("captured coordinator state=%q, %v", state, err)
				}
				if countBackgroundOperations(t, ctx, pool, fixture.LibraryID) != 0 {
					t.Fatal("stale captured coordinator created operations")
				}
			})
		}
	})

	t.Run("withdrawn source does not block another photo", func(t *testing.T) {
		suffix := testsupport.Schema54Suffix("ref-src")
		fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, "refinement.source."+suffix)
		repository, err := New(pool)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID); err != nil {
			t.Fatal(err)
		}
		refinementProcessNext(t, ctx, pool, repository, fixture.LibraryID)
		refinementAssertTargets(t, ctx, pool, fixture.SourceRevisionID, nil)
		refinementAssertTargets(t, ctx, pool, fixture.ManagedRevisionID, []string{"catalogue:jpeg:immediate_catalogue", "dense:jpeg:immediate_catalogue", "micro:jpeg:immediate_catalogue"})
	})
}

func refinementActor(fixture testsupport.Schema54Fixture) BackgroundPregenerationActor {
	return BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "refinement." + fixture.LibraryID}
}

func refinementReplaceProfile(t *testing.T, ctx context.Context, repository *Repository, fixture testsupport.Schema54Fixture, change func(*BackgroundPregenerationProfile)) {
	t.Helper()
	actor := refinementActor(fixture)
	profile, err := repository.BackgroundPregenerationProfile(ctx, actor, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	expected := profile.Generation
	change(&profile)
	if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: expected, Profile: profile}); err != nil {
		t.Fatal(err)
	}
}

func refinementActivate(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture testsupport.Schema54Fixture, selection derivativepolicy.Selection) {
	t.Helper()
	repository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	key := testsupport.Schema54Suffix("refinement-activate")
	if selection.PreferredFormat != derivativepolicy.FormatJPEG {
		selection.FallbackFormats = []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}
	}
	if _, err = repository.Activate(ctx, derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: key}, derivativepolicy.ActivationInput{LibraryID: fixture.LibraryID, ExpectedGeneration: 2, Selection: selection, IdempotencyKey: key}); err != nil {
		t.Fatal(err)
	}
}

func refinementProcessNext(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, libraryID string) {
	t.Helper()
	_, jobID := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, libraryID)
	refinementProcessJob(t, ctx, pool, repository, jobID)
}

func refinementReconcileNext(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, libraryID string) {
	t.Helper()
	if err := repository.ReconcileBackgroundPregeneration(ctx, 512); err != nil {
		t.Fatal(err)
	}
	var jobID string
	if err := pool.QueryRow(ctx, `SELECT coordinator.job_id::text FROM carlina.library_background_pregeneration_jobs coordinator JOIN carlina.library_background_pregeneration_current head ON head.library_id=coordinator.library_id AND head.profile_id=coordinator.profile_id AND head.generation=coordinator.profile_generation WHERE coordinator.library_id=$1::uuid AND coordinator.state='queued' ORDER BY coordinator.created_at DESC LIMIT 1`, libraryID).Scan(&jobID); err != nil {
		t.Fatal("ordinary reconciliation did not provide a current coordinator")
	}
	refinementProcessJob(t, ctx, pool, repository, jobID)
}

func refinementProcessJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, jobID string) {
	t.Helper()
	job, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID, "media", BackgroundPregenerationJobKind, "refinement-coordinator", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := repository.ProcessBackgroundPregeneration(ctx, job); err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process refinement coordinator=%q, %v", state, err)
	}
}

func refinementAssertTargets(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string, want []string) {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT recipe.recipe_key,format.format_key,member.service_level FROM carlina.derivatives member JOIN carlina.derivative_variants variant ON variant.variant_id=member.variant_id JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id JOIN carlina.derivative_formats format ON format.format_id=variant.format_id WHERE member.revision_id=$1::uuid AND member.operation_id IS NOT NULL ORDER BY recipe.recipe_key,format.format_key,member.service_level`, revisionID)
	if err != nil {
		t.Fatal(err)
	}
	var actual []string
	for rows.Next() {
		var recipe, format, service string
		if err = rows.Scan(&recipe, &format, &service); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		actual = append(actual, recipe+":"+format+":"+service)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	expected := append([]string(nil), want...)
	sort.Strings(expected)
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("refinement targets=%v, want %v", actual, expected)
	}
}

func refinementClaimOperation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *Repository, revisionID string) (jobs.Job, DerivativeOperationTarget) {
	t.Helper()
	var operationID, jobID string
	if err := pool.QueryRow(ctx, `SELECT operation.operation_id::text,operation.job_id::text FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.revision_id=$1::uuid AND job.state='queued' ORDER BY operation.created_at DESC LIMIT 1`, revisionID).Scan(&operationID, &jobID); err != nil {
		t.Fatal(err)
	}
	job, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID, "media", "media.derivative_operation", "refinement-publisher", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repository.LoadDerivativeOperationTarget(ctx, job.CurrentLease(), operationID)
	if err != nil {
		t.Fatal(err)
	}
	return job, target
}

func refinementPublish(t *testing.T, ctx context.Context, repository *Repository, job jobs.Job, target DerivativeOperationTarget, item DerivativeOperationItem) {
	t.Helper()
	artifact := derivativeOperationFixtureArtifact(t, target, item)
	digest := sha256.Sum256([]byte(target.RevisionID + ":" + item.VariantID))
	artifact.SHA256 = hex.EncodeToString(digest[:])
	objectKey, err := storage.DerivativeObjectKey(target.LibraryID, item.Format.Key, item.Format.Extension, artifact.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	artifact.ObjectKey = objectKey
	if err = repository.PublishDerivativeOperationTarget(ctx, job.CurrentLease(), target, item, artifact); err != nil {
		t.Fatal(err)
	}
}

func refinementComplete(t *testing.T, ctx context.Context, repository *Repository, job jobs.Job, target DerivativeOperationTarget) {
	t.Helper()
	if completed, err := repository.CompleteDerivativeOperation(ctx, job.CurrentLease(), target); err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("complete initial operation=%q, %v", completed.State, err)
	}
}

func refinementAssertReady(t *testing.T, ctx context.Context, pool *pgxpool.Pool, target DerivativeOperationTarget, want bool) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(tx)
	variants := make([]derivativeVariant, 0, len(target.Items))
	for _, item := range target.Items {
		variants = append(variants, derivativeVariant{ID: item.VariantID})
	}
	got, err := derivativePreparationOutputsReady(ctx, tx, target.RevisionID, target.SourceFocalRevision, derivativePolicyScope{BindingID: target.PolicyBindingID, Generation: target.PolicyBindingGeneration}, variants)
	if err != nil || got != want {
		t.Fatalf("exact initial readiness=%t, want %t: %v", got, want, err)
	}
}
