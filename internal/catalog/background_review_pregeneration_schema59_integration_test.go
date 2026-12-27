//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func openSchema59Catalog(t *testing.T) (context.Context, context.CancelFunc, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 2, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		cancel()
	})
	return ctx, cancel, pool
}

func setupSchema59V3Fixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, prefix string) (testsupport.Schema54Fixture, *Repository) {
	t.Helper()
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix(prefix))
	if err != nil {
		t.Fatal(err)
	}
	policyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err = testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema59.policy." + prefix,
	}
	if _, err = policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "schema59-policy." + prefix,
	}); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, repository
}

func insertSchema59MemberSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, createdBy, role, suffix string, member bool,
) BackgroundPregenerationActor {
	t.Helper()
	digest := sha256.Sum256([]byte("schema59.session." + role + "." + suffix))
	tokenHash := hex.EncodeToString(digest[:])
	csrfDigest := sha256.Sum256([]byte("schema59.csrf." + role + "." + suffix))
	csrfHash := hex.EncodeToString(csrfDigest[:])
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var userID string
	if err = tx.QueryRow(ctx, `
		INSERT INTO carlina.users(username,display_name)
		VALUES($1,$2) RETURNING user_id::text
	`, "schema59."+role+"."+suffix, "Schema 59 "+role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if member {
		if _, err = tx.Exec(ctx, `
			INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by)
			VALUES($1::uuid,$2::uuid,$3,$4::uuid)
		`, libraryID, userID, role, createdBy); err != nil {
			t.Fatal(err)
		}
	}
	var sessionID string
	if err = tx.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid
		RETURNING session_id::text
	`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return BackgroundPregenerationActor{UserID: userID, SessionID: sessionID, RequestID: "schema59." + role + "." + suffix}
}

func insertSchema59SessionForUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, suffix string) BackgroundPregenerationActor {
	t.Helper()
	digest := sha256.Sum256([]byte("schema59.session." + suffix))
	tokenHash := hex.EncodeToString(digest[:])
	csrfDigest := sha256.Sum256([]byte("schema59.csrf." + suffix))
	csrfHash := hex.EncodeToString(csrfDigest[:])
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid
		RETURNING session_id::text
	`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return BackgroundPregenerationActor{UserID: userID, SessionID: sessionID, RequestID: "schema59.session." + suffix}
}

func insertSchema59ExpiredSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, suffix string) BackgroundPregenerationActor {
	t.Helper()
	digest := sha256.Sum256([]byte("schema59.expired.session." + suffix))
	tokenHash := hex.EncodeToString(digest[:])
	csrfDigest := sha256.Sum256([]byte("schema59.expired.csrf." + suffix))
	csrfHash := hex.EncodeToString(csrfDigest[:])
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(
			user_id,token_hash,csrf_hash,auth_revision,created_at,last_seen_at,rotated_at,
			idle_expires_at,absolute_expires_at
		)
		SELECT user_id,$2,$3,auth_revision,
			clock_timestamp()-interval '2 hours',clock_timestamp()-interval '2 hours',clock_timestamp()-interval '2 hours',
			clock_timestamp()-interval '1 minute',clock_timestamp()-interval '30 seconds'
		FROM carlina.users WHERE user_id=$1::uuid
		RETURNING session_id::text
	`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return BackgroundPregenerationActor{UserID: userID, SessionID: sessionID, RequestID: "schema59.expired." + suffix}
}

func TestBackgroundPregenerationSchema59ProfileAuthorityAndWakePostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "profile")
	owner := BackgroundPregenerationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		RequestID: "schema59.profile.owner",
	}
	profile, err := repository.BackgroundPregenerationProfile(ctx, owner, fixture.LibraryID)
	if err != nil {
		t.Fatalf("owner GET: %v", err)
	}
	if profile.Generation != 1 || profile.Mode != "policy_refinement" || len(profile.Recipes) != 0 || len(profile.Formats) != 0 || profile.MaxSchedulePerPass != 2 {
		t.Fatalf("default profile = %+v", profile)
	}

	actorSuffix := testsupport.Schema54Suffix("profile-actors")
	contributor := insertSchema59MemberSession(t, ctx, pool, fixture.LibraryID, fixture.Actor.UserID, "contributor", actorSuffix, true)
	if _, err = repository.BackgroundPregenerationProfile(ctx, contributor, fixture.LibraryID); !errors.Is(err, ErrBackgroundPregenerationAccessDenied) {
		t.Fatalf("contributor GET = %v, want access denied", err)
	}
	foreign := insertSchema59MemberSession(t, ctx, pool, fixture.LibraryID, fixture.Actor.UserID, "viewer", actorSuffix+"-foreign", false)
	if _, err = repository.BackgroundPregenerationProfile(ctx, foreign, fixture.LibraryID); !errors.Is(err, ErrBackgroundPregenerationAccessDenied) {
		t.Fatalf("foreign GET = %v, want access denied", err)
	}
	manager := insertSchema59MemberSession(t, ctx, pool, fixture.LibraryID, fixture.Actor.UserID, "manager", actorSuffix, true)
	if _, err = repository.BackgroundPregenerationProfile(ctx, manager, fixture.LibraryID); err != nil {
		t.Fatalf("manager GET: %v", err)
	}

	off, err := repository.ReplaceBackgroundPregenerationProfile(ctx, owner, fixture.LibraryID, BackgroundPregenerationInput{
		ExpectedGeneration: 1,
		Profile: BackgroundPregenerationProfile{
			Mode: "off", RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100,
			MaxOutstanding: 64, MaxSchedulePerPass: 2,
		},
	})
	if err != nil {
		t.Fatalf("owner PUT off: %v", err)
	}
	if off.Generation != 2 || off.Mode != "off" || len(off.Recipes) != 0 || len(off.Formats) != 0 {
		t.Fatalf("off profile = %+v", off)
	}
	var requestID string
	if err = pool.QueryRow(ctx, `
		SELECT request_id FROM carlina.library_background_pregeneration_profiles
		WHERE library_id=$1::uuid AND generation=2
	`, fixture.LibraryID).Scan(&requestID); err != nil {
		t.Fatal(err)
	}
	if requestID != owner.RequestID {
		t.Fatalf("profile request_id=%q, want %q", requestID, owner.RequestID)
	}
	var auditedRequestID string
	if err = pool.QueryRow(ctx, `
		SELECT request_id FROM carlina.audit_events
		WHERE event_type='derivative_background_pregeneration.changed'
		  AND library_id=$1::uuid AND details->>'generation'='2'
		ORDER BY event_id DESC LIMIT 1
	`, fixture.LibraryID).Scan(&auditedRequestID); err != nil {
		t.Fatal(err)
	}
	if auditedRequestID != owner.RequestID {
		t.Fatalf("audit request_id=%q, want %q", auditedRequestID, owner.RequestID)
	}

	all, err := repository.ReplaceBackgroundPregenerationProfile(ctx, manager, fixture.LibraryID, BackgroundPregenerationInput{
		ExpectedGeneration: 2,
		Profile: BackgroundPregenerationProfile{
			Mode: "all", RecentDays: 30, RecentLimit: 120, LightboxRecentLimit: 60,
			MaxOutstanding: 64, MaxSchedulePerPass: 2,
		},
	})
	if err != nil {
		t.Fatalf("manager PUT all: %v", err)
	}
	if all.Generation != 3 || all.Mode != "all" || len(all.Recipes) != 0 || len(all.Formats) != 0 {
		t.Fatalf("all profile = %+v", all)
	}
	var coordinatorProfile, coordinatorBinding int64
	var coordinatorState string
	if err = pool.QueryRow(ctx, `
		SELECT profile_generation,derivative_policy_binding_generation,state
		FROM carlina.library_background_pregeneration_jobs
		WHERE library_id=$1::uuid AND profile_generation=3
		ORDER BY created_at DESC LIMIT 1
	`, fixture.LibraryID).Scan(&coordinatorProfile, &coordinatorBinding, &coordinatorState); err != nil {
		t.Fatal(err)
	}
	if coordinatorProfile != 3 || coordinatorBinding < 1 || coordinatorState != "queued" {
		t.Fatalf("woken coordinator = profile=%d binding=%d state=%q", coordinatorProfile, coordinatorBinding, coordinatorState)
	}

	invalid := BackgroundPregenerationInput{
		ExpectedGeneration: 3,
		Profile: BackgroundPregenerationProfile{
			Mode: "selected", Recipes: []string{"screen"}, Formats: []string{"jpeg"},
			RecentDays: 30, RecentLimit: 120, LightboxRecentLimit: 60,
			MaxOutstanding: 64, MaxSchedulePerPass: 2,
		},
	}
	if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, manager, fixture.LibraryID, invalid); !errors.Is(err, ErrBackgroundPregenerationInvalidInput) {
		t.Fatalf("inactive/screen selected PUT = %v, want invalid input", err)
	}
	invalid.Profile.Recipes = []string{"lightbox"}
	invalid.Profile.Formats = []string{"jxl"}
	if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, manager, fixture.LibraryID, invalid); !errors.Is(err, ErrBackgroundPregenerationInvalidInput) {
		t.Fatalf("unselected Recommended JXL PUT = %v, want invalid input", err)
	}
	selected, err := repository.ReplaceBackgroundPregenerationProfile(ctx, manager, fixture.LibraryID, BackgroundPregenerationInput{
		ExpectedGeneration: 3,
		Profile: BackgroundPregenerationProfile{
			Mode: "selected", Recipes: []string{"lightbox"}, Formats: []string{"avif"},
			RecentDays: 30, RecentLimit: 120, LightboxRecentLimit: 60,
			MaxOutstanding: 64, MaxSchedulePerPass: 2,
		},
	})
	if err != nil {
		t.Fatalf("manager PUT selected: %v", err)
	}
	if selected.Generation != 4 || len(selected.Recipes) != 1 || selected.Recipes[0] != "lightbox" {
		t.Fatalf("selected profile = %+v", selected)
	}
	expired := insertSchema59ExpiredSession(t, ctx, pool, owner.UserID, actorSuffix+"-expired")
	if _, err = repository.BackgroundPregenerationProfile(ctx, expired, fixture.LibraryID); !errors.Is(err, ErrBackgroundPregenerationAccessDenied) {
		t.Fatalf("expired owner GET = %v, want access denied", err)
	}
}

func TestReviewPregenerationSchema59V3OriginClaimsAndImmediateCancellationPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, _ := setupSchema59V3Fixture(t, ctx, pool, "review")
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("review-asset"))
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	browser := &BrowserCatalog{pool: pool, jobs: jobRepository}
	newTarget := func(format string) reviewPregenerationTargetFixture {
		return reviewPregenerationTargetFixture{
			public: ReviewPregenerationTarget{
				AssetID: asset.AssetID, RevisionID: asset.RevisionID,
				Recipe: "lightbox", Format: format,
			},
		}
	}
	scheduleOrdinaryTarget := func(target reviewPregenerationTargetFixture) reviewPregenerationTargetFixture {
		t.Helper()
		tx, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		resolved, resolveErr := browser.resolveReviewTarget(ctx, tx, fixture.Actor.UserID, target.public)
		if resolveErr != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(resolveErr)
		}
		result, scheduleErr := scheduleDerivativeAttemptResultWithPurpose(ctx, tx, jobRepository, resolved.revision, resolved.variant, resolved.scope, 0, "ordinary")
		if scheduleErr != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(scheduleErr)
		}
		target.derivativeID, target.jobID = result.DerivativeID, result.JobID
		if !result.Created || !result.Direct {
			_ = tx.Rollback(ctx)
			t.Fatalf("ordinary fixture schedule = %+v, want new direct attempt", result)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var originCount int
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.review_pregeneration_origins WHERE derivative_id=$1::uuid`, target.derivativeID).Scan(&originCount); err != nil {
			t.Fatal(err)
		}
		if originCount != 0 {
			t.Fatalf("ordinary fixture created Review origin for %s", target.public.Format)
		}
		return target
	}
	loadClaimTarget := func(sessionID string, target reviewPregenerationTargetFixture) reviewPregenerationTargetFixture {
		t.Helper()
		if err = pool.QueryRow(ctx, `
			SELECT derivative.derivative_id::text, derivative.job_id::text
			FROM carlina.review_pregeneration_claims claim
			JOIN carlina.derivatives derivative ON derivative.derivative_id=claim.derivative_id
			WHERE claim.session_id=$1::uuid
		`, sessionID).Scan(&target.derivativeID, &target.jobID); err != nil {
			t.Fatal(err)
		}
		return target
	}
	ordinary := scheduleOrdinaryTarget(newTarget("jpeg"))
	owner := fixture.Actor
	if err = browser.ReplaceReviewPregeneration(ctx, owner.UserID, owner.SessionID, ReviewPregenerationInput{
		Generation: 1, Targets: []ReviewPregenerationTarget{ordinary.public},
	}); err != nil {
		t.Fatalf("Review reuse PUT: %v", err)
	}
	var claimCount, originCount int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.review_pregeneration_claims WHERE session_id=$1::uuid`, owner.SessionID).Scan(&claimCount); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.review_pregeneration_origins WHERE derivative_id=$1::uuid`, ordinary.derivativeID).Scan(&originCount); err != nil {
		t.Fatal(err)
	}
	if claimCount != 1 || originCount != 0 {
		t.Fatalf("ordinary reuse claims=%d origins=%d, want 1/0", claimCount, originCount)
	}
	if err = browser.ClearReviewPregeneration(ctx, owner.UserID, owner.SessionID, 2); err != nil {
		t.Fatalf("Review reuse DELETE: %v", err)
	}
	var ordinaryState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, ordinary.jobID).Scan(&ordinaryState); err != nil {
		t.Fatal(err)
	}
	if ordinaryState != "queued" {
		t.Fatalf("ordinary reused job state=%q, want queued", ordinaryState)
	}

	direct := newTarget("avif")
	if err = browser.ReplaceReviewPregeneration(ctx, owner.UserID, owner.SessionID, ReviewPregenerationInput{
		Generation: 3, Targets: []ReviewPregenerationTarget{direct.public},
	}); err != nil {
		t.Fatalf("Review direct PUT: %v", err)
	}
	direct = loadClaimTarget(owner.SessionID, direct)
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.review_pregeneration_origins WHERE derivative_id=$1::uuid`, direct.derivativeID).Scan(&originCount); err != nil {
		t.Fatal(err)
	}
	if originCount != 1 {
		t.Fatalf("direct Review origin count=%d, want 1", originCount)
	}
	second := insertSchema59SessionForUser(t, ctx, pool, owner.UserID, "review-second")
	if err = browser.ReplaceReviewPregeneration(ctx, second.UserID, second.SessionID, ReviewPregenerationInput{
		Generation: 1, Targets: []ReviewPregenerationTarget{direct.public},
	}); err != nil {
		t.Fatalf("second Review PUT: %v", err)
	}
	if err = browser.ClearReviewPregeneration(ctx, owner.UserID, owner.SessionID, 4); err != nil {
		t.Fatalf("first overlapping Review DELETE: %v", err)
	}
	var directState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, direct.jobID).Scan(&directState); err != nil {
		t.Fatal(err)
	}
	if directState != "queued" {
		t.Fatalf("overlapping direct job state=%q, want queued", directState)
	}
	if err = browser.ClearReviewPregeneration(ctx, second.UserID, second.SessionID, 2); err != nil {
		t.Fatalf("last overlapping Review DELETE: %v", err)
	}
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, direct.jobID).Scan(&directState); err != nil {
		t.Fatal(err)
	}
	if directState != "cancelled" {
		t.Fatalf("last-claim direct job state=%q, want cancelled", directState)
	}

	running := newTarget("jxl")
	if err = browser.ReplaceReviewPregeneration(ctx, second.UserID, second.SessionID, ReviewPregenerationInput{
		Generation: 3, Targets: []ReviewPregenerationTarget{running.public},
	}); err != nil {
		t.Fatalf("running Review PUT: %v", err)
	}
	running = loadClaimTarget(second.SessionID, running)
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, running.jobID,
		"media", "media.derivative", "schema59-review-worker", time.Minute)
	if err != nil || claimed.ID != running.jobID {
		t.Fatalf("claim running Review job = %+v err=%v", claimed, err)
	}
	if err = browser.ClearReviewPregeneration(ctx, second.UserID, second.SessionID, 4); err != nil {
		t.Fatalf("running Review DELETE: %v", err)
	}
	var runningState string
	var cancellationRequested bool
	if err = pool.QueryRow(ctx, `SELECT state,cancel_requested_at IS NOT NULL FROM carlina.jobs WHERE job_id=$1::uuid`, running.jobID).Scan(&runningState, &cancellationRequested); err != nil {
		t.Fatal(err)
	}
	if runningState != "running" || cancellationRequested {
		t.Fatalf("running Review job state=%q cancellation_requested=%t, want running/false", runningState, cancellationRequested)
	}
}

func TestBackgroundPregenerationSchema59ProcessesOneNonemptyPagePostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "process")
	// This regression covers the retained primary-only mode's two service
	// classes. New-library defaults use the separately tested refinement barrier.
	_, err := repository.ReplaceBackgroundPregenerationProfile(ctx, BackgroundPregenerationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		RequestID: "schema59.process.primary-only",
	}, fixture.LibraryID, BackgroundPregenerationInput{
		ExpectedGeneration: 1,
		Profile: BackgroundPregenerationProfile{
			Mode: "policy", RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100,
			MaxOutstanding: 64, MaxSchedulePerPass: 2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := range 3 {
		_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
			testsupport.Schema54Suffix(fmt.Sprintf("background-process-%d", index)))
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.WakeBackgroundPregeneration(ctx, tx, fixture.LibraryID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var coordinatorID, jobID string
	if err = pool.QueryRow(ctx, `
		SELECT coordinator_id::text,job_id::text
		FROM carlina.library_background_pregeneration_jobs
		WHERE library_id=$1::uuid AND state='queued'
		ORDER BY created_at DESC LIMIT 1
	`, fixture.LibraryID).Scan(&coordinatorID, &jobID); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
		"media", BackgroundPregenerationJobKind, "schema59-background-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := repository.ProcessBackgroundPregeneration(ctx, claimed); err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process background coordinator = %q, %v", state, err)
	}
	var coordinatorState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.library_background_pregeneration_jobs WHERE coordinator_id=$1::uuid`, coordinatorID).Scan(&coordinatorState); err != nil {
		t.Fatal(err)
	}
	if coordinatorState != "complete" {
		t.Fatalf("background coordinator state=%q, want complete", coordinatorState)
	}
	var operationCount, memberCount int
	if err = pool.QueryRow(ctx, `
		SELECT count(DISTINCT operation.operation_id),count(member.derivative_id)
		FROM carlina.derivative_operations operation
		JOIN carlina.derivatives member ON member.operation_id=operation.operation_id
		WHERE operation.library_id=$1::uuid
	`, fixture.LibraryID).Scan(&operationCount, &memberCount); err != nil {
		t.Fatal(err)
	}
	if operationCount != 4 || memberCount != 8 {
		t.Fatalf("first background pass operation/member count=%d/%d, want four service-class operations and eight primary-output members", operationCount, memberCount)
	}
	var mixedServiceOperations int
	if err = pool.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT operation_id
			FROM carlina.derivatives
			WHERE operation_id IS NOT NULL AND library_id=$1::uuid
			GROUP BY operation_id
			HAVING count(DISTINCT service_level)<>1
		) mixed
	`, fixture.LibraryID).Scan(&mixedServiceOperations); err != nil {
		t.Fatal(err)
	}
	if mixedServiceOperations != 0 {
		t.Fatalf("background created %d mixed-service operations", mixedServiceOperations)
	}
	var firstPaintOperations, richOperations, classifiedOperations int
	if err = pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE service_level='immediate_catalogue' AND priority=700),
			count(*) FILTER (WHERE service_level='rich_background' AND priority=300),
			count(*)
		FROM (
			SELECT operation.operation_id,job.priority,min(member.service_level) AS service_level
			FROM carlina.derivative_operations operation
			JOIN carlina.jobs job ON job.job_id=operation.job_id
			JOIN carlina.derivatives member ON member.operation_id=operation.operation_id
			WHERE operation.library_id=$1::uuid
			GROUP BY operation.operation_id,job.priority
		) classified
	`, fixture.LibraryID).Scan(&firstPaintOperations, &richOperations, &classifiedOperations); err != nil {
		t.Fatal(err)
	}
	if firstPaintOperations != 2 || richOperations != 2 || classifiedOperations != 4 {
		t.Fatalf("background service-class priorities first/rich/total=%d/%d/%d", firstPaintOperations, richOperations, classifiedOperations)
	}
	var continuationID, continuationJobID string
	var continuationScanned int
	if err = pool.QueryRow(ctx, `
		SELECT coordinator_id::text,job_id::text,scanned_count
		FROM carlina.library_background_pregeneration_jobs
		WHERE library_id=$1::uuid AND state='queued' AND coordinator_id<>$2::uuid
		ORDER BY created_at DESC LIMIT 1
	`, fixture.LibraryID, coordinatorID).Scan(&continuationID, &continuationJobID, &continuationScanned); err != nil {
		t.Fatal(err)
	}
	if continuationScanned != 2 {
		t.Fatalf("continuation scanned_count=%d, want 2 processed candidates", continuationScanned)
	}
	continued, err := claimCatalogJobByID(ctx, pool, repository.jobs, continuationJobID,
		"media", BackgroundPregenerationJobKind, "schema59-background-worker-continuation", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := repository.ProcessBackgroundPregeneration(ctx, continued); err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process background continuation = %q, %v", state, err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(DISTINCT operation_id) FROM carlina.derivative_operations WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&operationCount); err != nil {
		t.Fatal(err)
	}
	if operationCount != 6 {
		t.Fatalf("completed background operation count=%d, want two service-class operations for all three candidates", operationCount)
	}
	var invalidVariantFacts int
	if err = pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.derivatives derivative
		JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id
		JOIN carlina.derivative_formats format ON format.format_id=variant.format_id
		WHERE derivative.operation_id IS NOT NULL AND derivative.library_id=$2::uuid
		  AND (variant.generator_contract<>$1 OR format.format_key NOT IN ('avif','jpeg'))
	`, derivativepolicy.RenderContract, fixture.LibraryID).Scan(&invalidVariantFacts); err != nil {
		t.Fatal(err)
	}
	if invalidVariantFacts != 0 {
		t.Fatalf("background operation used %d non-v3-selected variants", invalidVariantFacts)
	}
}

func TestBackgroundPregenerationSchema59CapacityWaitPreservesPartialPhotoPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "capacity-wait")
	_ = insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
		testsupport.Schema54Suffix("background-capacity-wait"))

	actor := BackgroundPregenerationActor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		RequestID: "schema59.background.capacity-wait",
	}
	if _, err := repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{
		ExpectedGeneration: 1,
		Profile: BackgroundPregenerationProfile{
			Mode: "selected", Recipes: []string{"dense", "lightbox"}, Formats: []string{"avif", "jpeg"},
			RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100,
			MaxOutstanding: 1, MaxSchedulePerPass: 2,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var coordinatorID, jobID string
	if err := pool.QueryRow(ctx, `
		SELECT coordinator.coordinator_id::text,coordinator.job_id::text
		FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.profile_generation=2
		  AND coordinator.state='queued' AND job.state='queued'
		ORDER BY coordinator.created_at DESC LIMIT 1
	`, fixture.LibraryID).Scan(&coordinatorID, &jobID); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID,
		"media", BackgroundPregenerationJobKind, "schema59-capacity-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := repository.ProcessBackgroundPregeneration(ctx, claimed); err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process capacity-bound coordinator = %q, %v", state, err)
	}

	var operationCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations WHERE library_id=$1::uuid`, fixture.LibraryID).Scan(&operationCount); err != nil {
		t.Fatal(err)
	}
	if operationCount != 1 {
		t.Fatalf("capacity-bound operation count=%d, want one first-paint operation", operationCount)
	}
	var successorID, successorJobID string
	var cursorAt, cursorID sql.NullString
	var scanned int
	var availableAt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT coordinator.coordinator_id::text,coordinator.job_id::text,
			coordinator.cursor_created_at::text,coordinator.cursor_revision_id::text,
			coordinator.scanned_count,job.available_at
		FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.profile_generation=2
		  AND coordinator.coordinator_id<>$2::uuid AND coordinator.state='queued'
		  AND job.state='queued'
		ORDER BY coordinator.created_at DESC LIMIT 1
	`, fixture.LibraryID, coordinatorID).Scan(&successorID, &successorJobID, &cursorAt, &cursorID, &scanned, &availableAt); err != nil {
		t.Fatal(err)
	}
	if successorID == "" || successorJobID == "" || cursorAt.Valid || cursorID.Valid || scanned != 0 {
		t.Fatalf("capacity successor cursor=%q/%q scanned=%d", cursorAt.String, cursorID.String, scanned)
	}
	if time.Until(availableAt) < backgroundPregenerationCapacityRetryDelay/2 {
		t.Fatalf("capacity successor available_at=%s was not delayed", availableAt)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.releaseBackgroundPregenerationCapacityWaiter(ctx, tx, fixture.LibraryID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var claimable bool
	if err = pool.QueryRow(ctx, `SELECT available_at<=clock_timestamp() FROM carlina.jobs WHERE job_id=$1::uuid`, successorJobID).Scan(&claimable); err != nil {
		t.Fatal(err)
	}
	if !claimable {
		t.Fatal("capacity release did not make the exact delayed successor claimable")
	}
}

func TestBackgroundPregenerationSchema59ConcurrentWakeCoalescesPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wake-race")
	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			tx, err := pool.Begin(ctx)
			if err == nil {
				err = repository.WakeBackgroundPregeneration(ctx, tx, fixture.LibraryID)
			}
			if err == nil {
				err = tx.Commit(ctx)
			} else if tx != nil {
				_ = tx.Rollback(ctx)
			}
			errs <- err
		}()
	}
	close(start)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent background wake: %v", err)
		}
	}
	var coordinators int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.library_background_pregeneration_jobs
		WHERE library_id=$1::uuid AND state IN ('queued','running')
	`, fixture.LibraryID).Scan(&coordinators); err != nil {
		t.Fatal(err)
	}
	if coordinators != 1 {
		t.Fatalf("live background coordinators=%d, want one", coordinators)
	}
}

func TestInspectionPublicationLocksLibraryBeforeVisibilityEpochPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "inspection-library-lock")
	pending := insertSchema54PendingAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID,
		testsupport.Schema54Suffix("inspection-library-lock"))

	// Drain the empty initial coordinator so completing the pending inspection
	// must publish a fresh coordinator after it makes the photo ready.
	wakeTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.WakeBackgroundPregeneration(ctx, wakeTx, fixture.LibraryID); err != nil {
		_ = wakeTx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = wakeTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var coordinatorJobID string
	if err = pool.QueryRow(ctx, `
		SELECT coordinator.job_id::text
		FROM carlina.library_background_pregeneration_jobs AS coordinator
		JOIN carlina.jobs AS job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.state='queued' AND job.state='queued'
		ORDER BY coordinator.created_at DESC LIMIT 1
	`, fixture.LibraryID).Scan(&coordinatorJobID); err != nil {
		t.Fatal(err)
	}
	coordinatorJob, err := claimCatalogJobByID(ctx, pool, repository.jobs, coordinatorJobID,
		"media", BackgroundPregenerationJobKind, "inspection-library-lock-coordinator", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, processErr := repository.ProcessBackgroundPregeneration(ctx, coordinatorJob); processErr != nil || state != jobs.StateSucceeded {
		t.Fatalf("drain initial background coordinator = %q, %v", state, processErr)
	}

	inspectionJob, err := claimCatalogJobByID(ctx, pool, repository.jobs, pending.InspectionJobID,
		"media", "media.inspect", "inspection-library-lock-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repository.LoadInspectionTarget(ctx, inspectionJob.CurrentLease(), pending.RevisionID)
	if err != nil {
		t.Fatal(err)
	}

	libraryTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = libraryTx.Rollback(ctx) }()
	if _, err = libraryTx.Exec(ctx, `SELECT 1 FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	completion := make(chan error, 1)
	go func() {
		_, completeErr := repository.CompleteInspection(ctx, inspectionJob.CurrentLease(), target, media.Inspection{
			Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24,
			Width: 32, Height: 24, Orientation: 1,
		})
		completion <- completeErr
	}()

	blocked := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err = pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE pid<>pg_backend_pid() AND wait_event_type='Lock'
			  AND (query LIKE '%inspection_publication_library_lock%'
			    OR query LIKE '%INSERT INTO carlina.library_background_pregeneration_jobs%')
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			blocked = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !blocked {
		t.Fatal("inspection completion did not reach the held library lock")
	}

	// This exact update follows the source-materialization order observed in
	// the live deadlock: library first, then a trigger-backed visibility epoch.
	if _, err = libraryTx.Exec(ctx, `
		UPDATE carlina.assets
		SET focal_revision=focal_revision+1
		WHERE asset_id=$1::uuid AND library_id=$2::uuid
	`, pending.AssetID, fixture.LibraryID); err != nil {
		t.Fatalf("library-first visibility publication deadlocked: %v", err)
	}
	if err = libraryTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-completion:
		if err != nil {
			t.Fatalf("inspection completion after library release: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("inspection completion remained blocked after library release")
	}
}

func TestBackgroundPregenerationSchema59CompletedWakePublishesSuccessorPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "wake-successor")
	wake := func() {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = repository.WakeBackgroundPregeneration(ctx, tx, fixture.LibraryID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err = tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	wake()
	var firstCoordinatorID, firstJobID, firstKey string
	if err := pool.QueryRow(ctx, `
		SELECT coordinator.coordinator_id::text,coordinator.job_id::text,job.idempotency_key
		FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.state='queued'
		ORDER BY coordinator.created_at DESC LIMIT 1
	`, fixture.LibraryID).Scan(&firstCoordinatorID, &firstJobID, &firstKey); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, firstJobID,
		"media", BackgroundPregenerationJobKind, "schema59-wake-successor-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := repository.ProcessBackgroundPregeneration(ctx, claimed); err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process first background wake = %q, %v", state, err)
	}
	wake()
	var secondCoordinatorID, secondJobID, secondKey, secondCoordinatorState, secondJobState string
	if err = pool.QueryRow(ctx, `
		SELECT coordinator.coordinator_id::text,coordinator.job_id::text,job.idempotency_key,
			coordinator.state,job.state
		FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.library_id=$1::uuid AND coordinator.coordinator_id<>$2::uuid
		ORDER BY coordinator.created_at DESC LIMIT 1
	`, fixture.LibraryID, firstCoordinatorID).Scan(&secondCoordinatorID, &secondJobID, &secondKey,
		&secondCoordinatorState, &secondJobState); err != nil {
		t.Fatal(err)
	}
	if secondCoordinatorID == firstCoordinatorID || secondJobID == firstJobID || secondKey == firstKey ||
		secondCoordinatorState != "queued" || secondJobState != string(jobs.StateQueued) {
		t.Fatalf("successor coordinator/job/key/state = %q/%q/%t/%q/%q", secondCoordinatorID,
			secondJobID, secondKey == firstKey, secondCoordinatorState, secondJobState)
	}
}

func TestBackgroundPregenerationSchema59SupersededCoordinatorBecomesStalePostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, repository := setupSchema59V3Fixture(t, ctx, pool, "stale")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.WakeBackgroundPregeneration(ctx, tx, fixture.LibraryID); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var coordinatorID, jobID string
	if err = pool.QueryRow(ctx, `
		SELECT coordinator_id::text,job_id::text FROM carlina.library_background_pregeneration_jobs
		WHERE library_id=$1::uuid AND state='queued' ORDER BY created_at DESC LIMIT 1
	`, fixture.LibraryID).Scan(&coordinatorID, &jobID); err != nil {
		t.Fatal(err)
	}
	actor := BackgroundPregenerationActor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, RequestID: "schema59.stale.off"}
	if _, err = repository.ReplaceBackgroundPregenerationProfile(ctx, actor, fixture.LibraryID, BackgroundPregenerationInput{
		ExpectedGeneration: 1,
		Profile:            BackgroundPregenerationProfile{Mode: "off", RecentDays: 30, RecentLimit: 1000, LightboxRecentLimit: 100, MaxOutstanding: 64, MaxSchedulePerPass: 2},
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, repository.jobs, jobID, "media", BackgroundPregenerationJobKind, "schema59-stale-worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := repository.ProcessBackgroundPregeneration(ctx, claimed); err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process superseded coordinator=%q,%v", state, err)
	}
	var coordinatorState, jobState string
	if err = pool.QueryRow(ctx, `
		SELECT coordinator.state,job.state FROM carlina.library_background_pregeneration_jobs coordinator
		JOIN carlina.jobs job ON job.job_id=coordinator.job_id
		WHERE coordinator.coordinator_id=$1::uuid
	`, coordinatorID).Scan(&coordinatorState, &jobState); err != nil {
		t.Fatal(err)
	}
	if coordinatorState != "stale" || jobState != "succeeded" {
		t.Fatalf("superseded coordinator/job=%q/%q, want stale/succeeded", coordinatorState, jobState)
	}
}

func TestReviewPregenerationSchema59CleanupDropsAuthRevisionLostClaimPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, _ := setupSchema59V3Fixture(t, ctx, pool, "review-auth-loss")
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("review-auth-loss"))
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	browser := &BrowserCatalog{pool: pool, jobs: jobRepository}
	if err = browser.ReplaceReviewPregeneration(ctx, fixture.Actor.UserID, fixture.Actor.SessionID, ReviewPregenerationInput{
		Generation: 1, Targets: []ReviewPregenerationTarget{{AssetID: asset.AssetID, RevisionID: asset.RevisionID, Recipe: "lightbox", Format: "avif"}},
	}); err != nil {
		t.Fatal(err)
	}
	var derivativeID, jobID string
	if err = pool.QueryRow(ctx, `
		SELECT claim.derivative_id::text,derivative.job_id::text
		FROM carlina.review_pregeneration_claims claim
		JOIN carlina.derivatives derivative ON derivative.derivative_id=claim.derivative_id
		WHERE claim.session_id=$1::uuid
	`, fixture.Actor.SessionID).Scan(&derivativeID, &jobID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.users SET auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, fixture.Actor.UserID); err != nil {
		t.Fatal(err)
	}
	if err = browser.CleanupReviewPregeneration(ctx, 16); err != nil {
		t.Fatal(err)
	}
	var claims int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.review_pregeneration_claims WHERE derivative_id=$1::uuid`, derivativeID).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if claims != 0 || state != "cancelled" {
		t.Fatalf("auth-revision-lost Review claim/job=%d/%q, want 0/cancelled", claims, state)
	}
}

func TestReviewPregenerationSchema59CleanupDropsMembershipLostClaimPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, _ := setupSchema59V3Fixture(t, ctx, pool, "review-membership-loss")
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, testsupport.Schema54Suffix("review-membership-loss"))
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	browser := &BrowserCatalog{pool: pool, jobs: jobRepository}
	if err = browser.ReplaceReviewPregeneration(ctx, fixture.Actor.UserID, fixture.Actor.SessionID, ReviewPregenerationInput{
		Generation: 1, Targets: []ReviewPregenerationTarget{{AssetID: asset.AssetID, RevisionID: asset.RevisionID, Recipe: "lightbox", Format: "avif"}},
	}); err != nil {
		t.Fatal(err)
	}
	var derivativeID, jobID string
	if err = pool.QueryRow(ctx, `
		SELECT claim.derivative_id::text,derivative.job_id::text
		FROM carlina.review_pregeneration_claims claim
		JOIN carlina.derivatives derivative ON derivative.derivative_id=claim.derivative_id
		WHERE claim.session_id=$1::uuid
	`, fixture.Actor.SessionID).Scan(&derivativeID, &jobID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1
		WHERE library_id=$1::uuid AND user_id=$2::uuid
	`, fixture.LibraryID, fixture.Actor.UserID); err != nil {
		t.Fatal(err)
	}
	if err = browser.CleanupReviewPregeneration(ctx, 16); err != nil {
		t.Fatal(err)
	}
	var claims int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.review_pregeneration_claims WHERE derivative_id=$1::uuid`, derivativeID).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if claims != 0 || state != "cancelled" {
		t.Fatalf("membership-lost Review claim/job=%d/%q, want 0/cancelled", claims, state)
	}
}

type reviewPregenerationTargetFixture struct {
	public       ReviewPregenerationTarget
	derivativeID string
	jobID        string
}
