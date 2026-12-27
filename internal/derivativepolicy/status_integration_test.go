//go:build integration

package derivativepolicy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestLibraryDerivativePolicyStatusAuthorizationAndShapesPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := newStatusIntegrationFixture(t, ctx, pool, suffix)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	for _, actor := range []Actor{fixture.owner, fixture.manager} {
		status, err := repository.Status(ctx, actor, fixture.currentLibrary)
		if err != nil || status.State != StatePendingActivation || status.Selection == nil || status.Selection.Mode != SelectionRecommended || status.FutureAutomaticOutputsMax != 0 {
			t.Fatalf("v3 status for %+v = %+v, %v", actor, status, err)
		}
	}
	for _, actor := range []Actor{fixture.viewer, fixture.contributor, fixture.former, fixture.revokedSession, fixture.foreign, fixture.adminNoMembership} {
		if _, err := repository.Status(ctx, actor, fixture.currentLibrary); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("unauthorized status for %+v = %v, want opaque access denied", actor, err)
		}
	}
	legacy, err := repository.Status(ctx, fixture.owner, fixture.legacyLibrary)
	if err != nil || legacy.State != StateLegacy || legacy.Selection != nil {
		t.Fatalf("legacy status = %+v, %v", legacy, err)
	}
	if _, err := repository.Status(ctx, fixture.owner, fixture.missingSidecarLibrary); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing v3 sidecar status = %v, want unavailable", err)
	}

	t.Run("role change and revocation do not deadlock status", func(t *testing.T) {
		runStatusMembershipInterleaving(t, ctx, pool, repository, fixture.manager, fixture.currentLibrary,
			"role change", `UPDATE carlina.library_memberships
			SET role='viewer', membership_revision=membership_revision+1, updated_at=clock_timestamp()
			WHERE library_id=$1::uuid AND user_id=$2::uuid AND state='active'`)
		runStatusMembershipInterleaving(t, ctx, pool, repository, fixture.owner, fixture.currentLibrary,
			"revocation", `UPDATE carlina.library_memberships
			SET state='revoked', revoked_at=clock_timestamp(), membership_revision=membership_revision+1, updated_at=clock_timestamp()
			WHERE library_id=$1::uuid AND user_id=$2::uuid AND state='active'`)
	})
}

func runStatusMembershipInterleaving(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	repository *Repository, actor Actor, libraryID, operation, mutationSQL string,
) {
	t.Helper()
	mutation, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mutation.Rollback(ctx) //nolint:errcheck
	var lockedLibraryID string
	if err := mutation.QueryRow(ctx, `
		SELECT library_id::text FROM carlina.libraries
		WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&lockedLibraryID); err != nil {
		t.Fatalf("lock library for %s: %v", operation, err)
	}

	statusContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	statusDone := make(chan error, 1)
	go func() {
		_, statusErr := repository.Status(statusContext, actor, libraryID)
		statusDone <- statusErr
	}()

	// The status query must be waiting on the mutation's library lock before
	// the mutation commits. Polling pg_stat_activity makes the interleaving
	// deterministic without sleeps or test-only hooks in the repository.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND state='active'
				  AND wait_event_type='Lock'
				  AND query LIKE '%FROM carlina.libraries AS library%'
			)`).Scan(&blocked); err != nil {
			t.Fatalf("observe blocked status for %s: %v", operation, err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status did not block on library lock for %s", operation)
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := mutation.Exec(ctx, mutationSQL, libraryID, actor.UserID); err != nil {
		t.Fatalf("apply concurrent %s: %v", operation, err)
	}
	if err := mutation.Commit(ctx); err != nil {
		t.Fatalf("commit concurrent %s: %v", operation, err)
	}
	if err := <-statusDone; !errors.Is(err, ErrAccessDenied) {
		if strings.Contains(errorString(err), "40P01") {
			t.Fatalf("status deadlocked during %s: %v", operation, err)
		}
		t.Fatalf("status after concurrent %s = %v, want opaque access denied", operation, err)
	}
	if _, err := repository.Status(ctx, actor, libraryID); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("next status after %s = %v, want opaque access denied", operation, err)
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type statusIntegrationFixture struct {
	currentLibrary, legacyLibrary, missingSidecarLibrary                                    string
	owner, manager, viewer, contributor, former, revokedSession, foreign, adminNoMembership Actor
}

func newStatusIntegrationFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix string) statusIntegrationFixture {
	t.Helper()
	bootstrap := func(key string) string {
		tx, bootstrapErr := pool.Begin(ctx)
		if bootstrapErr != nil {
			t.Fatal(bootstrapErr)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		var originalStore, derivativeStore, libraryID string
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+".original").Scan(&originalStore); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+".derivative").Scan(&derivativeStore); err != nil {
			t.Fatal(err)
		}
		var insertErr error
		if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, tx, key, key, originalStore, derivativeStore, ""); insertErr != nil {
			t.Fatal(insertErr)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return libraryID
	}
	currentLibrary := bootstrap("derivative-status-v3-" + suffix)
	legacyLibrary := bootstrap("derivative-status-legacy-" + suffix)
	missingLibrary := bootstrap("derivative-status-missing-" + suffix)
	owner := insertStatusActor(t, ctx, pool, currentLibrary, "owner", "owner", false)
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, legacyLibrary, owner.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, missingLibrary, owner.UserID); err != nil {
		t.Fatal(err)
	}
	manager := insertStatusActor(t, ctx, pool, currentLibrary, "manager", "manager", false)
	viewer := insertStatusActor(t, ctx, pool, currentLibrary, "viewer", "viewer", false)
	contributor := insertStatusActor(t, ctx, pool, currentLibrary, "contributor", "contributor", false)
	former := insertStatusActor(t, ctx, pool, currentLibrary, "manager", "former", false)
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked', revoked_at=clock_timestamp(), membership_revision=membership_revision+1 WHERE user_id=$1::uuid AND library_id=$2::uuid`, former.UserID, currentLibrary); err != nil {
		t.Fatal(err)
	}
	revokedSession := insertStatusActor(t, ctx, pool, currentLibrary, "manager", "revoked-session", false)
	if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(), revocation_reason='integration_test' WHERE session_id=$1::uuid AND user_id=$2::uuid`, revokedSession.SessionID, revokedSession.UserID); err != nil {
		t.Fatal(err)
	}
	foreign := insertStatusActor(t, ctx, pool, legacyLibrary, "owner", "foreign", false)
	adminNoMembership := insertStatusActor(t, ctx, pool, "", "admin", "admin", true)

	recommended, err := Build(Selection{Mode: SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	installStatusV3Policy(t, ctx, pool, currentLibrary, recommended, suffix+"-recommended")
	installStatusV3RootWithoutSidecar(t, ctx, pool, missingLibrary, suffix+"-missing")
	return statusIntegrationFixture{
		currentLibrary: currentLibrary, legacyLibrary: legacyLibrary, missingSidecarLibrary: missingLibrary,
		owner: owner, manager: manager, viewer: viewer, contributor: contributor, former: former, revokedSession: revokedSession,
		foreign: foreign, adminNoMembership: adminNoMembership,
	}
}

func installStatusV3Policy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string, definition Definition, key string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var policyID string
	err = tx.QueryRow(ctx, `SELECT policy_id::text FROM carlina.derivative_policies WHERE definition_digest=$1`, definition.Digest).Scan(&policyID)
	if err == nil {
		if err := testsupport.SetLibraryPolicyWithMigrationBindingTx(ctx, tx, libraryID, policyID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	policyID = insertStatusPolicyRoot(t, ctx, tx, definition, key)
	if err := persistStoredDefinition(ctx, tx, policyID, definition); err != nil {
		t.Fatal(err)
	}
	if err := testsupport.SetLibraryPolicyWithMigrationBindingTx(ctx, tx, libraryID, policyID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func installStatusV3RootWithoutSidecar(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, key string) {
	t.Helper()
	missingDigest := sha256.Sum256([]byte("derivative-policy-missing-sidecar:" + key))
	digest := hex.EncodeToString(missingDigest[:])
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var policyID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_policies(policy_key,version,name,definition_digest) VALUES($1,3,'Missing sidecar',$2) RETURNING policy_id::text`, key, digest).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if err := testsupport.SetLibraryPolicyWithMigrationBindingTx(ctx, tx, libraryID, policyID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func insertStatusPolicyRoot(t *testing.T, ctx context.Context, tx pgx.Tx, definition Definition, key string) string {
	t.Helper()
	var policyID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_policies(policy_key,version,name,definition_digest) VALUES($1,$2,$3,$4) RETURNING policy_id::text`, key, Version, definition.Name, definition.Digest).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	return policyID
}

func insertStatusActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, role, label string, admin bool) Actor {
	t.Helper()
	suffix := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	systemRole := "user"
	if admin {
		systemRole = "admin"
	}
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,$3) RETURNING user_id::text`, "derivative-status-"+suffix, "Derivative Status "+label, systemRole).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if libraryID != "" {
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,$3,'active','exact',1,$2::uuid)`, libraryID, userID, role); err != nil {
			t.Fatal(err)
		}
	}
	csrfSum := sha256.Sum256([]byte("derivative-status-csrf-" + suffix))
	csrf := hex.EncodeToString(csrfSum[:])
	tokenSum := sha256.Sum256([]byte("derivative-status-token-" + suffix))
	var sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) SELECT user_id,$2,$3,auth_revision,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours' FROM carlina.users WHERE user_id=$1::uuid RETURNING session_id::text`, userID, hex.EncodeToString(tokenSum[:]), csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf}
}
