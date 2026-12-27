//go:build integration

package catalog

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBackgroundPolicyDefaultsAndAuthorityPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	suffix := testsupport.Schema54Suffix("policy-default")
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, suffix)
	owner := BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "policy-default." + suffix}
	profile, err := repository.BackgroundPregenerationProfile(ctx, owner, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Generation != 1 || profile.Mode != "policy_refinement" || len(profile.Recipes) != 0 || len(profile.Formats) != 0 || profile.RecentDays != 30 || profile.RecentLimit != 1000 || profile.LightboxRecentLimit != 100 || profile.MaxOutstanding != 64 || profile.MaxSchedulePerPass != 2 {
		t.Fatalf("fresh library default = %+v", profile)
	}
	for _, statement := range []string{
		`INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,recipes) VALUES($1::uuid,1,'policy',ARRAY['micro']::text[])`,
		`INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,formats) VALUES($1::uuid,1,'policy',ARRAY['jpeg']::text[])`,
	} {
		_, err = pool.Exec(ctx, statement, fixture.LibraryID)
		var pgError *pgconn.PgError
		if !errors.As(err, &pgError) || pgError.ConstraintName != "library_background_pregeneration_profiles_check2" {
			t.Fatalf("nonempty policy selection constraint = %v", err)
		}
	}
	profile, err = repository.ReplaceBackgroundPregenerationProfile(ctx, owner, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 1, Profile: profile})
	if err != nil || profile.Generation != 2 || profile.Mode != "policy_refinement" {
		t.Fatalf("owner replacement = %+v, %v", profile, err)
	}
	manager := insertSchema59MemberSession(t, ctx, pool, fixture.LibraryID, owner.UserID, "manager", suffix, true)
	profile, err = repository.ReplaceBackgroundPregenerationProfile(ctx, manager, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 2, Profile: profile})
	if err != nil || profile.Generation != 3 {
		t.Fatalf("manager replacement = %+v, %v", profile, err)
	}
	if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, owner, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 1, Profile: profile}); !errors.Is(err, ErrBackgroundPregenerationConflict) {
		t.Fatalf("stale replacement = %v", err)
	}
	contributor := insertSchema59MemberSession(t, ctx, pool, fixture.LibraryID, owner.UserID, "contributor", suffix, true)
	if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, contributor, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 3, Profile: profile}); !errors.Is(err, ErrBackgroundPregenerationAccessDenied) {
		t.Fatalf("unauthorized replacement = %v", err)
	}
	for _, statement := range []string{
		`UPDATE carlina.library_background_pregeneration_profiles SET recent_days=31 WHERE library_id=$1::uuid AND generation=1`,
		`DELETE FROM carlina.library_background_pregeneration_profiles WHERE library_id=$1::uuid AND generation=1`,
	} {
		if _, err = pool.Exec(ctx, statement, fixture.LibraryID); err == nil {
			t.Fatal("immutable historical profile mutation succeeded")
		}
	}
	var count int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.library_background_pregeneration_profiles WHERE library_id=$1::uuid AND mode='policy_refinement'`, fixture.LibraryID).Scan(&count); err != nil || count != 3 {
		t.Fatalf("immutable policy history count=%d, %v", count, err)
	}
}

func TestBackgroundPolicyCoordinatorTargetsAndFencesPostgreSQL(t *testing.T) {
	for _, advanced := range []bool{false, true} {
		t.Run(fmt.Sprintf("advanced-jxl-%t", advanced), func(t *testing.T) {
			ctx, _, pool := openSchema59Catalog(t)
			suffix := testsupport.Schema54Suffix(fmt.Sprintf("policy-targets-%t", advanced))
			fixture, repository := setupSchema59V3Fixture(t, ctx, pool, suffix)
			// Preserve the original primary-output-only mode independently of
			// the generation-one refinement default.
			legacyActor := BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "policy-mode." + suffix}
			legacyProfile, err := repository.BackgroundPregenerationProfile(ctx, legacyActor, fixture.LibraryID)
			if err != nil {
				t.Fatal(err)
			}
			legacyProfile.Mode = "policy"
			if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, legacyActor, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 1, Profile: legacyProfile}); err != nil {
				t.Fatal(err)
			}

			_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("policy-photo"))
			staleCoordinator, staleJob := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
			process := func(coordinatorID, jobID, wantState string) {
				t.Helper()
				claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID, "media", BackgroundPregenerationJobKind, "policy-coordinator."+suffix, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if state, err := repository.ProcessBackgroundPregeneration(ctx, claimed); err != nil || state != jobs.StateSucceeded {
					t.Fatalf("process policy coordinator=%q,%v", state, err)
				}
				var state string
				if err = pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, coordinatorID).Scan(&state); err != nil || state != wantState {
					t.Fatalf("coordinator state=%q, want %q: %v", state, wantState, err)
				}
			}
			if advanced {
				policyRepository, err := derivativepolicy.NewRepository(pool)
				if err != nil {
					t.Fatal(err)
				}
				_, err = policyRepository.Activate(ctx, derivativepolicy.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "policy-jxl." + suffix}, derivativepolicy.ActivationInput{
					LibraryID: fixture.LibraryID, ExpectedGeneration: 2, IdempotencyKey: "policy-jxl." + suffix,
					Selection: derivativepolicy.Selection{Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJXL, JPEGCompatibility: derivativepolicy.JPEGOnDemand, FallbackFormats: []derivativepolicy.OutputFormat{derivativepolicy.FormatJPEG}, Quality: derivativepolicy.QualityBalanced},
				})
				if err != nil {
					t.Fatal(err)
				}
				process(staleCoordinator, staleJob, "stale")
				var count int
				if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&count); err != nil || count != 0 {
					t.Fatalf("stale binding created %d operations: %v", count, err)
				}
				staleCoordinator, staleJob = wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
			}
			process(staleCoordinator, staleJob, "complete")
			rows, err := pool.Query(ctx, `SELECT recipe.recipe_key,format.format_key,member.service_level FROM carlina.derivatives member JOIN carlina.derivative_operations operation ON operation.operation_id=member.operation_id JOIN carlina.derivative_variants variant ON variant.variant_id=member.variant_id JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id JOIN carlina.derivative_formats format ON format.format_id=variant.format_id WHERE operation.library_id=$1::uuid`, fixture.LibraryID)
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
				actual = append(actual, recipe+":"+format)
				expectedService := "immediate_catalogue"
				if recipe == "lightbox" {
					expectedService = "rich_background"
				}
				if service != expectedService {
					t.Errorf("%s service=%q", recipe, service)
				}
			}
			if err = rows.Err(); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			rows.Close()
			want := []string{"catalogue:jpeg", "dense:jpeg", "micro:jpeg", "lightbox:avif"}
			if advanced {
				want = []string{"catalogue:jxl", "dense:jxl", "micro:jxl", "lightbox:jxl"}
			}
			sort.Strings(actual)
			sort.Strings(want)
			if !reflect.DeepEqual(actual, want) {
				t.Fatalf("actual coordinator targets=%v,want %v", actual, want)
			}
			// A captured policy-mode coordinator remains fenced by profile generation.
			oldCoordinator, oldJob := wakeBackgroundRecoveryCoordinator(t, ctx, pool, repository, fixture.LibraryID)
			actor := BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "policy-profile-fence." + suffix}
			profile, err := repository.BackgroundPregenerationProfile(ctx, actor, fixture.LibraryID)
			if err != nil {
				t.Fatal(err)
			}
			profile.RecentLimit = 500
			if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{ExpectedGeneration: 2, Profile: profile}); err != nil {
				t.Fatal(err)
			}
			process(oldCoordinator, oldJob, "stale")
			var count int
			if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivatives WHERE library_id=$1::uuid AND operation_id IS NOT NULL`, fixture.LibraryID).Scan(&count); err != nil || count != 4 {
				t.Fatalf("stale profile changed member count=%d,%v", count, err)
			}
		})
	}
}
