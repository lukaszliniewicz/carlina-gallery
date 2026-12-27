//go:build integration

package nextcloudorigin_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// These tests intentionally use a fresh disposable schema per test. Schema 68
// is an audited command boundary, so the acceptance cases exercise both the
// repository path and the deferred PostgreSQL proofs against real transactions.

func TestSchema68AdministratorRejectsUnauthorizedCommandsWithoutWritesAgainstPostgreSQL(t *testing.T) {
	ctx, pool := openSchema68AdministratorTest(t, 6)
	adminID, adminSession := insertAdministrator(ctx, t, pool, "auth-admin", time.Hour, false)
	_, nonAdminSession := insertUserSession(ctx, t, pool, "auth-user", "user", time.Hour, false)
	_, expiredSession := insertUserSession(ctx, t, pool, "auth-expired", "admin", 20*time.Millisecond, false)
	_, revokedSession := insertUserSession(ctx, t, pool, "auth-revoked", "admin", time.Hour, true)
	otherAdminID, _ := insertAdministrator(ctx, t, pool, "auth-other-admin", time.Hour, false)
	time.Sleep(40 * time.Millisecond)

	repository := nextcloudorigin.NewRepository(pool)
	admin := nextcloudorigin.Actor{UserID: adminID, SessionID: adminSession, RequestID: "auth-baseline"}
	before, err := repository.AdministratorStatus(ctx, admin)
	if err != nil {
		t.Fatalf("AdministratorStatus() = %v", err)
	}
	countsBefore := readOriginCounts(ctx, t, pool)

	cases := []struct {
		name      string
		actor     nextcloudorigin.Actor
		canonical string
	}{
		{name: "non-admin", actor: nextcloudorigin.Actor{UserID: userIDForSession(ctx, t, pool, nonAdminSession), SessionID: nonAdminSession, RequestID: "auth-non-admin"}, canonical: "https://auth-non-admin.example.test"},
		{name: "expired", actor: nextcloudorigin.Actor{UserID: userIDForSession(ctx, t, pool, expiredSession), SessionID: expiredSession, RequestID: "auth-expired"}, canonical: "https://auth-expired.example.test"},
		{name: "revoked", actor: nextcloudorigin.Actor{UserID: userIDForSession(ctx, t, pool, revokedSession), SessionID: revokedSession, RequestID: "auth-revoked"}, canonical: "https://auth-revoked.example.test"},
		{name: "session-user-mismatch", actor: nextcloudorigin.Actor{UserID: otherAdminID, SessionID: adminSession, RequestID: "auth-mismatch"}, canonical: "https://auth-mismatch.example.test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, commandErr := repository.Stage(ctx, tc.actor, before.Authority, nextcloudorigin.StageInput{CanonicalOrigin: tc.canonical, NetworkPolicy: nextcloudorigin.NetworkPublic})
			if !errors.Is(commandErr, nextcloudorigin.ErrForbidden) {
				t.Fatalf("Stage() error = %v, want ErrForbidden", commandErr)
			}
			if got := readOriginCounts(ctx, t, pool); got != countsBefore {
				t.Fatalf("origin counts changed after unauthorized %s command: before=%+v after=%+v", tc.name, countsBefore, got)
			}
			status, statusErr := repository.AdministratorStatus(ctx, admin)
			if statusErr != nil || status.Authority != before.Authority || len(status.Origins) != len(before.Origins) {
				t.Fatalf("authority changed after unauthorized %s command: status=%+v err=%v", tc.name, status, statusErr)
			}
		})
	}
}

func TestSchema68AdministratorPauseResumeValidatedOriginPreservesAdmissionAgainstPostgreSQL(t *testing.T) {
	ctx, pool := openSchema68AdministratorTest(t, 4)
	origin := fmt.Sprintf("https://validated-%d.example.test", time.Now().UnixNano())
	revisionID := createValidatedOrigin(ctx, t, pool, origin)
	adminID, sessionID := insertAdministrator(ctx, t, pool, "lifecycle-admin", time.Hour, false)
	actor := nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID, RequestID: "lifecycle-pause"}
	repository := nextcloudorigin.NewRepository(pool)

	status, err := repository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	member := findAdministratorOrigin(t, status, revisionID)
	initialFence, err := nextcloudorigin.ResolvePinned(ctx, pool, revisionID)
	if err != nil || initialFence.ValidationState != nextcloudorigin.ValidationValidated {
		t.Fatalf("initial ResolvePinned() = %#v, %v", initialFence, err)
	}

	paused, err := repository.Pause(ctx, actor, status.Authority, nextcloudorigin.LifecycleInput{
		OriginRevisionID:            revisionID,
		ExpectedLifecycleGeneration: member.LifecycleGeneration,
		ExpectedLifecycleState:      nextcloudorigin.LifecycleActive,
	})
	if err != nil {
		t.Fatalf("Pause() = %v", err)
	}
	pausedMember := findAdministratorOrigin(t, paused, revisionID)
	if pausedMember.State != nextcloudorigin.LifecyclePaused || pausedMember.ValidationState != nextcloudorigin.ValidationValidated || pausedMember.LifecycleGeneration <= member.LifecycleGeneration {
		t.Fatalf("paused member = %+v, want paused validated successor", pausedMember)
	}
	if _, err := nextcloudorigin.ResolvePinned(ctx, pool, revisionID); !errors.Is(err, nextcloudorigin.ErrUnavailable) {
		t.Fatalf("ResolvePinned(paused) = %v, want ErrUnavailable", err)
	}

	actor.RequestID = "lifecycle-resume"
	resumed, err := repository.Resume(ctx, actor, paused.Authority, nextcloudorigin.LifecycleInput{
		OriginRevisionID:            revisionID,
		ExpectedLifecycleGeneration: pausedMember.LifecycleGeneration,
		ExpectedLifecycleState:      nextcloudorigin.LifecyclePaused,
	})
	if err != nil {
		t.Fatalf("Resume() = %v", err)
	}
	resumedMember := findAdministratorOrigin(t, resumed, revisionID)
	if resumedMember.State != nextcloudorigin.LifecycleActive || resumedMember.ValidationState != nextcloudorigin.ValidationValidated || resumedMember.LifecycleGeneration <= pausedMember.LifecycleGeneration {
		t.Fatalf("resumed member = %+v, want active validated successor", resumedMember)
	}
	finalFence, err := nextcloudorigin.ResolvePinned(ctx, pool, revisionID)
	if err != nil || finalFence.ValidationState != nextcloudorigin.ValidationValidated || finalFence.State != nextcloudorigin.LifecycleActive {
		t.Fatalf("final ResolvePinned() = %#v, %v", finalFence, err)
	}
	var validationFacts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.nextcloud_origin_validation_facts WHERE origin_revision_id=$1::uuid`, revisionID).Scan(&validationFacts); err != nil {
		t.Fatal(err)
	}
	if validationFacts != 1 {
		t.Fatalf("validation facts = %d, want one preserved fact", validationFacts)
	}
}

func TestSchema68AdministratorConcurrentStageHasOneWinnerAndOneConflictAgainstPostgreSQL(t *testing.T) {
	ctx, pool := openSchema68AdministratorTest(t, 6)
	adminID, sessionID := insertAdministrator(ctx, t, pool, "cas-admin", time.Hour, false)
	actor := nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID}
	repository := nextcloudorigin.NewRepository(pool)
	initial, err := repository.AdministratorStatus(ctx, nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID, RequestID: "cas-status"})
	if err != nil {
		t.Fatal(err)
	}

	results := make(chan error, 2)
	var wait sync.WaitGroup
	for i := 0; i < 2; i++ {
		i := i
		wait.Add(1)
		go func() {
			defer wait.Done()
			callActor := actor
			callActor.RequestID = fmt.Sprintf("cas-stage-%d", i)
			_, stageErr := repository.Stage(ctx, callActor, initial.Authority, nextcloudorigin.StageInput{
				CanonicalOrigin: fmt.Sprintf("https://cas-%d.example.test", i),
				NetworkPolicy:   nextcloudorigin.NetworkPublic,
			})
			results <- stageErr
		}()
	}
	wait.Wait()
	close(results)

	var winners, conflicts int
	for stageErr := range results {
		switch {
		case stageErr == nil:
			winners++
		case errors.Is(stageErr, nextcloudorigin.ErrConflict):
			conflicts++
		default:
			t.Fatalf("concurrent Stage() error = %v, want nil or ErrConflict", stageErr)
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("concurrent Stage() outcomes = winners=%d conflicts=%d, want 1/1", winners, conflicts)
	}
	finalStatus, err := repository.AdministratorStatus(ctx, nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID, RequestID: "cas-final-status"})
	if err != nil {
		t.Fatal(err)
	}
	if len(finalStatus.Origins) != 1 {
		t.Fatalf("final origins = %d, want one", len(finalStatus.Origins))
	}
	var commands, audits int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.nextcloud_origin_commands),(SELECT count(*) FROM carlina.audit_events WHERE subject_type='nextcloud_origin')`).Scan(&commands, &audits); err != nil {
		t.Fatal(err)
	}
	if commands != 1 || audits != 1 {
		t.Fatalf("command/audit counts = %d/%d, want one committed command and audit", commands, audits)
	}
}

func TestSchema68AdministratorStageSurvivesAuthoritySequenceGapAgainstPostgreSQL(t *testing.T) {
	ctx, pool := openSchema68AdministratorTest(t, 3)
	adminID, sessionID := insertAdministrator(ctx, t, pool, "gap-admin", time.Hour, false)
	actor := nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID, RequestID: "gap-stage"}
	repository := nextcloudorigin.NewRepository(pool)
	before, err := repository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	var consumed int64
	if err := pool.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('carlina.nextcloud_origin_authority_generations','authority_generation'))`).Scan(&consumed); err != nil {
		t.Fatalf("consume authority sequence value: %v", err)
	}
	staged, err := repository.Stage(ctx, actor, before.Authority, nextcloudorigin.StageInput{CanonicalOrigin: "https://sequence-gap.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic})
	if err != nil {
		t.Fatalf("Stage() after sequence gap = %v", err)
	}
	if staged.Authority.Generation <= consumed || staged.Authority.Generation <= before.Authority.Generation {
		t.Fatalf("authority generation = %d, consumed=%d before=%d; want successful generation after gap", staged.Authority.Generation, consumed, before.Authority.Generation)
	}
}

func TestSchema68AdministratorStageEnforcesSixtyFourOriginCapAgainstPostgreSQL(t *testing.T) {
	ctx, pool := openSchema68AdministratorTest(t, 4)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		origin := fmt.Sprintf("https://cap-%02d.example.test", i)
		if _, err := testsupport.EnsureNextcloudOriginActive(ctx, tx, origin); err != nil {
			_ = tx.Rollback(context.Background())
			t.Fatalf("EnsureNextcloudOriginActive(%d) = %v", i, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	adminID, sessionID := insertAdministrator(ctx, t, pool, "cap-admin", time.Hour, false)
	actor := nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID, RequestID: "cap-stage"}
	repository := nextcloudorigin.NewRepository(pool)
	before, err := repository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Origins) != 64 {
		t.Fatalf("seeded origins = %d, want 64", len(before.Origins))
	}
	if _, err := repository.Stage(ctx, actor, before.Authority, nextcloudorigin.StageInput{CanonicalOrigin: "https://cap-overflow.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic}); !errors.Is(err, nextcloudorigin.ErrConflict) {
		t.Fatalf("Stage() over cap = %v, want ErrConflict", err)
	}
	after, err := repository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	if after.Authority != before.Authority || len(after.Origins) != 64 {
		t.Fatalf("authority after cap rejection = %+v, want unchanged 64-origin status", after)
	}
}

func TestSchema68RevalidateShareLockBlocksPauseUntilPublicationReleaseAgainstPostgreSQL(t *testing.T) {
	ctx, pool := openSchema68AdministratorTest(t, 6)
	origin := fmt.Sprintf("https://lock-%d.example.test", time.Now().UnixNano())
	revisionID := createValidatedOrigin(ctx, t, pool, origin)
	adminID, sessionID := insertAdministrator(ctx, t, pool, "lock-admin", time.Hour, false)
	actor := nextcloudorigin.Actor{UserID: adminID, SessionID: sessionID, RequestID: "lock-status"}
	repository := nextcloudorigin.NewRepository(pool)
	status, err := repository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	member := findAdministratorOrigin(t, status, revisionID)
	fence, err := nextcloudorigin.ResolvePinned(ctx, pool, revisionID)
	if err != nil {
		t.Fatalf("ResolvePinned() = %v", err)
	}

	publication, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if err := nextcloudorigin.Revalidate(ctx, publication, fence); err != nil {
		_ = publication.Rollback(context.Background())
		t.Fatalf("Revalidate() = %v", err)
	}
	pauseDone := make(chan error, 1)
	go func() {
		pauseActor := actor
		pauseActor.RequestID = "lock-pause"
		_, pauseErr := repository.Pause(ctx, pauseActor, status.Authority, nextcloudorigin.LifecycleInput{
			OriginRevisionID:            revisionID,
			ExpectedLifecycleGeneration: member.LifecycleGeneration,
			ExpectedLifecycleState:      nextcloudorigin.LifecycleActive,
		})
		pauseDone <- pauseErr
	}()
	select {
	case pauseErr := <-pauseDone:
		_ = publication.Rollback(context.Background())
		t.Fatalf("Pause() completed while Revalidate transaction held FOR SHARE: %v", pauseErr)
	case <-time.After(150 * time.Millisecond):
	}
	if err := publication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case pauseErr := <-pauseDone:
		if pauseErr != nil {
			t.Fatalf("Pause() after Revalidate release = %v", pauseErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Pause() did not complete after Revalidate transaction release")
	}
	stalePublication, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if err := nextcloudorigin.Revalidate(ctx, stalePublication, fence); !errors.Is(err, nextcloudorigin.ErrUnavailable) {
		_ = stalePublication.Rollback(context.Background())
		t.Fatalf("Revalidate(old fence after Pause) = %v, want ErrUnavailable", err)
	}
	if err := stalePublication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
}

type originCounts struct {
	commands, audits, definitions, revisions, lifecycleRevisions, lifecycleHeads, authorityGenerations, memberships int
}

func openSchema68AdministratorTest(t *testing.T, maxConnections int32) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: maxConnections, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := database.ApplyMigrationsWithPhase(ctx, pool, 16, func(phaseCtx context.Context, tx pgx.Tx) error {
		return sourceconfig.SynchronizeInitialTx(phaseCtx, tx, []string{})
	}); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return ctx, pool
}

func insertAdministrator(ctx context.Context, t *testing.T, pool *pgxpool.Pool, key string, lifetime time.Duration, revoked bool) (string, string) {
	return insertUserSession(ctx, t, pool, key, "admin", lifetime, revoked)
}

func insertUserSession(ctx context.Context, t *testing.T, pool *pgxpool.Pool, key, role string, lifetime time.Duration, revoked bool) (string, string) {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,$3) RETURNING user_id::text`, key, key, role).Scan(&userID); err != nil {
		t.Fatalf("insert %s user: %v", key, err)
	}
	var sessionID string
	var revokedAt any
	var revocationReason any
	if revoked {
		revokedAt = time.Now().UTC()
		revocationReason = "acceptance_test"
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at,revoked_at,revocation_reason) VALUES($1::uuid,lpad(md5($2),64,'0'),lpad(md5($3),64,'1'),1,clock_timestamp()+$4::interval,clock_timestamp()+interval '2 hours',$5,$6) RETURNING session_id::text`, userID, key+"-token", key+"-csrf", fmt.Sprintf("%.6f seconds", lifetime.Seconds()), revokedAt, revocationReason).Scan(&sessionID); err != nil {
		t.Fatalf("insert %s session: %v", key, err)
	}
	return userID, sessionID
}

func userIDForSession(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sessionID string) string {
	t.Helper()
	var userID string
	if err := pool.QueryRow(ctx, `SELECT user_id::text FROM carlina.sessions WHERE session_id=$1::uuid`, sessionID).Scan(&userID); err != nil {
		t.Fatalf("read session user: %v", err)
	}
	return userID
}

func createValidatedOrigin(ctx context.Context, t *testing.T, pool *pgxpool.Pool, origin string) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	revisionID, err := testsupport.EnsureNextcloudOriginActive(ctx, tx, origin)
	if err != nil {
		t.Fatalf("EnsureNextcloudOriginActive(%q) = %v", origin, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return revisionID
}

func findAdministratorOrigin(t *testing.T, status nextcloudorigin.AdministratorStatus, revisionID string) nextcloudorigin.AdministratorOrigin {
	t.Helper()
	for _, origin := range status.Origins {
		if origin.OriginRevisionID == revisionID {
			return origin
		}
	}
	t.Fatalf("revision %s not present in status %+v", revisionID, status)
	return nextcloudorigin.AdministratorOrigin{}
}

func readOriginCounts(ctx context.Context, t *testing.T, pool *pgxpool.Pool) originCounts {
	t.Helper()
	var counts originCounts
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.nextcloud_origin_commands),
			(SELECT count(*) FROM carlina.audit_events WHERE subject_type='nextcloud_origin'),
			(SELECT count(*) FROM carlina.nextcloud_origin_definitions),
			(SELECT count(*) FROM carlina.nextcloud_origin_revisions),
			(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions),
			(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads),
			(SELECT count(*) FROM carlina.nextcloud_origin_authority_generations),
			(SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships)`).Scan(
		&counts.commands, &counts.audits, &counts.definitions, &counts.revisions,
		&counts.lifecycleRevisions, &counts.lifecycleHeads, &counts.authorityGenerations,
		&counts.memberships); err != nil {
		t.Fatalf("read origin counts: %v", err)
	}
	return counts
}
