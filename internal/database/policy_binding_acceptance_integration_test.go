//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// TestLibraryDerivativePolicyBindingFoundationPostgreSQL applies schemas 1-51,
// creates legacy v1/v2 pointer facts, applies schema 52, then proves that the
// backfilled history/head and the closed generation-one publication contract
// agree at the database boundary.
func TestLibraryDerivativePolicyBindingFoundationPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := applyMigrationsThrough(ctx, p, 51); err != nil {
		t.Fatalf("apply migrations through schema 51: %v", err)
	}
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	v1Policy, v1Digest := policyRoot(t, ctx, p, "storage_saver", 1)
	v2Policy, v2Digest := insertPolicyRoot(t, ctx, p, "binding-v2-"+suffix, strings.Repeat("c", 64))
	legacyV1 := insertLegacyLibrary(t, ctx, p, "binding-legacy-v1-"+suffix, v1Policy)
	legacyV2 := insertLegacyLibrary(t, ctx, p, "binding-legacy-v2-"+suffix, v2Policy)
	if err := applyMigrationsThrough(ctx, p, 52); err != nil {
		t.Fatalf("apply schema 52: %v", err)
	}

	legacyV1Binding := assertBackfilledBinding(t, ctx, p, legacyV1, v1Policy, v1Digest)
	assertBackfilledBinding(t, ctx, p, legacyV2, v2Policy, v2Digest)

	valid := insertInitialFixture(t, ctx, p, "binding-initial-"+suffix, v2Policy, v2Digest, "admin", true)
	assertCurrentHead(t, ctx, p, valid.libraryID, valid.bindingID, v2Policy, v2Digest)

	t.Run("pointer and state guards", func(t *testing.T) {
		assertCommitSQLState(t, ctx, p, `UPDATE carlina.libraries SET derivative_policy_id=$2::uuid WHERE library_id=$1::uuid`, "23514", valid.libraryID, v1Policy)
		assertCommitSQLState(t, ctx, p, `INSERT INTO carlina.library_derivative_policy_states(library_id,current_binding_id,generation,policy_id,policy_definition_digest) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4)`, "23505", valid.libraryID, valid.bindingID, v2Policy, v2Digest)
		// A cross-library head cannot be installed even when the foreign binding
		// is otherwise valid; the guarded state rewrite closes before FK shape
		// can be used as a publication mechanism.
		assertSQLState(t, ctx, p, `UPDATE carlina.library_derivative_policy_states SET current_binding_id=$2::uuid WHERE library_id=$1::uuid`, "55000", valid.libraryID, legacyV1Binding)
		assertSQLState(t, ctx, p, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,predecessor_binding_id,origin) VALUES($1::uuid,2,$2::uuid,$3,$4::uuid,'migration')`, "23514", valid.libraryID, v2Policy, v2Digest, valid.bindingID)
		assertSQLState(t, ctx, p, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,origin) VALUES($1::uuid,1,$2::uuid,$3,'initial')`, "23514", valid.libraryID, v2Policy, v2Digest)
		assertSQLState(t, ctx, p, `UPDATE carlina.library_derivative_policy_states SET policy_id=$2::uuid WHERE library_id=$1::uuid`, "55000", valid.libraryID, v1Policy)
		assertSQLState(t, ctx, p, `DELETE FROM carlina.library_derivative_policy_states WHERE library_id=$1::uuid`, "55000", valid.libraryID)
		assertSQLStates(t, ctx, p, `TRUNCATE carlina.library_derivative_policy_states`, "55000", "0A000")
		assertSQLState(t, ctx, p, `UPDATE carlina.library_derivative_policy_bindings SET policy_id=$2::uuid WHERE library_id=$1::uuid`, "55000", valid.libraryID, v1Policy)
		assertSQLState(t, ctx, p, `DELETE FROM carlina.library_derivative_policy_bindings WHERE library_id=$1::uuid`, "55000", valid.libraryID)
		assertSQLStates(t, ctx, p, `TRUNCATE carlina.library_derivative_policy_bindings`, "55000", "0A000")
	})

	t.Run("missing, malformed, or unauthorized initial publication fails", func(t *testing.T) {
		assertMissingBindingFails(t, ctx, p, "binding-missing-binding-"+suffix, v2Policy)
		assertMissingStateFails(t, ctx, p, "binding-missing-state-"+suffix, v2Policy, v2Digest)
		assertInitialFailure(t, ctx, p, "binding-wrong-digest-"+suffix, v2Policy, v2Digest, initialFailureWrongDigest)
		assertInitialFailure(t, ctx, p, "binding-no-audit-"+suffix, v2Policy, v2Digest, initialFailureNoAudit)
		assertInitialFailure(t, ctx, p, "binding-non-admin-"+suffix, v2Policy, v2Digest, initialFailureNonAdmin)
		assertInitialFailure(t, ctx, p, "binding-revoked-session-"+suffix, v2Policy, v2Digest, initialFailureRevokedSession)
		assertInitialFailure(t, ctx, p, "binding-wrong-session-"+suffix, v2Policy, v2Digest, initialFailureWrongSession)
	})

	t.Run("generation one remains closed under concurrent successors", func(t *testing.T) {
		concurrentClosedSuccessors(t, ctx, p, valid.libraryID, v2Policy, v2Digest)
	})

	deleteFixture := insertInitialFixture(t, ctx, p, "binding-delete-"+suffix, v2Policy, v2Digest, "admin", true)
	if _, err := p.Exec(ctx, `DELETE FROM carlina.libraries WHERE library_id=$1::uuid`, deleteFixture.libraryID); err != nil {
		t.Fatalf("library delete cascade: %v", err)
	}
	var remaining int
	if err := p.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.library_derivative_policy_bindings WHERE library_id=$1::uuid)+(SELECT count(*) FROM carlina.library_derivative_policy_states WHERE library_id=$1::uuid)`, deleteFixture.libraryID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("library delete left binding authority rows: %d", remaining)
	}

	assertAuthorityInterleavings(t, ctx, p, v2Policy, v2Digest, suffix)
}

type initialFixture struct {
	libraryID, bindingID, userID, sessionID string
}

type initialFailure int

const (
	initialFailureWrongDigest initialFailure = iota
	initialFailureNoAudit
	initialFailureNonAdmin
	initialFailureRevokedSession
	initialFailureWrongSession
)

func insertLegacyLibrary(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, policyID string) string {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var storeID, libraryID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return libraryID
}

func insertInitialFixture(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, policyID, digest, systemRole string, owner bool) initialFixture {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var f initialFixture
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,$3) RETURNING user_id::text`, key+"-user", key, systemRole).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('a',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, f.userID, key).Scan(&f.sessionID); err != nil {
		t.Fatal(err)
	}
	var storeID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&f.libraryID); err != nil {
		t.Fatal(err)
	}
	role := "viewer"
	if owner {
		role = "owner"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,$3,'active','exact',1,$2::uuid)`, f.libraryID, f.userID, role); err != nil {
		t.Fatal(err)
	}
	var auditID int64
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'identity.initial_library_created','library',$3::uuid::text,'success',$4,'{}'::jsonb) RETURNING event_id`, f.userID, f.sessionID, f.libraryID, key).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	// Keep the audit witness; a viewer membership remains deliberately
	// insufficient for schema-52 initial publication.
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,origin,activation_validation_state,actor_user_id,actor_session_id,audit_event_id) VALUES($1::uuid,1,$2::uuid,$3,'initial','unvalidated',$4::uuid,$5::uuid,$6) RETURNING binding_id::text`, f.libraryID, policyID, digest, f.userID, f.sessionID, auditID).Scan(&f.bindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_policy_states(library_id,current_binding_id,generation,policy_id,policy_definition_digest) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4)`, f.libraryID, f.bindingID, policyID, digest); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}

func assertBackfilledBinding(t *testing.T, ctx context.Context, p *pgxpool.Pool, libraryID, policyID, digest string) string {
	t.Helper()
	var bindingID string
	var generation int64
	var gotPolicy, gotDigest, origin, state string
	if err := p.QueryRow(ctx, `SELECT binding_id::text,generation,policy_id::text,policy_definition_digest,origin,activation_validation_state FROM carlina.library_derivative_policy_current WHERE library_id=$1::uuid`, libraryID).Scan(&bindingID, &generation, &gotPolicy, &gotDigest, &origin, &state); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || gotPolicy != policyID || gotDigest != digest || origin != "migration" || state != "unvalidated" {
		t.Fatalf("backfilled binding = (%d,%q,%q,%q,%q)", generation, gotPolicy, gotDigest, origin, state)
	}
	return bindingID
}

func assertCurrentHead(t *testing.T, ctx context.Context, p *pgxpool.Pool, libraryID, bindingID, policyID, digest string) {
	t.Helper()
	var gotBinding, gotPolicy, gotDigest string
	if err := p.QueryRow(ctx, `SELECT binding_id::text,policy_id::text,policy_definition_digest FROM carlina.library_derivative_policy_current WHERE library_id=$1::uuid`, libraryID).Scan(&gotBinding, &gotPolicy, &gotDigest); err != nil {
		t.Fatal(err)
	}
	if gotBinding != bindingID || gotPolicy != policyID || gotDigest != digest {
		t.Fatalf("current head = (%q,%q,%q), want (%q,%q,%q)", gotBinding, gotPolicy, gotDigest, bindingID, policyID, digest)
	}
}

func assertMissingBindingFails(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, policyID string) {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var storeID, libraryID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("library without binding unexpectedly committed")
	}
}

func assertMissingStateFails(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, policyID, digest string) {
	t.Helper()
	// This is a structurally valid audited initial binding; only its state
	// head is omitted, so the deferred head guard—not the migration-origin or
	// provenance guards—is the intended failure.
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var userID, sessionID, storeID, libraryID, bindingID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'admin') RETURNING user_id::text`, key+"-user", key).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('a',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, key).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	var auditID int64
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'identity.initial_library_created','library',$3::uuid::text,'success',$4,'{}'::jsonb) RETURNING event_id`, userID, sessionID, libraryID, key).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,origin,activation_validation_state,actor_user_id,actor_session_id,audit_event_id) VALUES($1::uuid,1,$2::uuid,$3,'initial','unvalidated',$4::uuid,$5::uuid,$6) RETURNING binding_id::text`, libraryID, policyID, digest, userID, sessionID, auditID).Scan(&bindingID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("valid initial binding without state unexpectedly committed")
	}
}

func assertInitialFailure(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, policyID, digest string, failure initialFailure) {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var userID, sessionID, otherSessionID, storeID, libraryID string
	role := "admin"
	if failure == initialFailureNonAdmin {
		role = "user"
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,$3) RETURNING user_id::text`, key+"-user", key, role).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('a',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, key).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if failure == initialFailureWrongSession {
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('b',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, key+"-other").Scan(&otherSessionID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	var auditID int64
	eventType := "identity.initial_library_created"
	if failure == initialFailureNoAudit {
		eventType = "identity.other_event"
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'library',$3::uuid::text,'success',$5,'{}'::jsonb) RETURNING event_id`, userID, sessionID, libraryID, eventType, key).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if failure == initialFailureRevokedSession {
		if _, err := tx.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance' WHERE session_id=$1::uuid`, sessionID); err != nil {
			t.Fatal(err)
		}
	}
	bindingDigest := digest
	if failure == initialFailureWrongDigest {
		bindingDigest = strings.Repeat("d", 64)
	}
	bindingSession := sessionID
	if failure == initialFailureWrongSession {
		bindingSession = otherSessionID
	}
	var bindingID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,origin,actor_user_id,actor_session_id,audit_event_id) VALUES($1::uuid,1,$2::uuid,$3,'initial',$4::uuid,$5::uuid,$6) RETURNING binding_id::text`, libraryID, policyID, bindingDigest, userID, bindingSession, auditID).Scan(&bindingID); err != nil {
		if failure == initialFailureWrongDigest {
			assertPostgresCode(t, err, "23503")
			return
		}
		t.Fatal(err)
	}
	if failure == initialFailureWrongDigest {
		t.Fatal("wrong-digest binding unexpectedly passed its policy/digest foreign key")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_policy_states(library_id,current_binding_id,generation,policy_id,policy_definition_digest) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4)`, libraryID, bindingID, policyID, digest); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("invalid initial binding unexpectedly committed")
	} else {
		assertPostgresCode(t, err, "23514")
	}
}

func assertSQLState(t *testing.T, ctx context.Context, p *pgxpool.Pool, statement, want string, args ...any) {
	t.Helper()
	_, err := p.Exec(ctx, statement, args...)
	assertPostgresCode(t, err, want)
}

func assertSQLStates(t *testing.T, ctx context.Context, p *pgxpool.Pool, statement string, wants ...string) {
	t.Helper()
	_, err := p.Exec(ctx, statement)
	if err == nil {
		t.Fatalf("database operation unexpectedly succeeded, want one of SQLSTATE %v", wants)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("database error = %v, want one of SQLSTATE %v", err, wants)
	}
	for _, want := range wants {
		if pgErr.Code == want {
			return
		}
	}
	t.Fatalf("database error = %v, want one of SQLSTATE %v", err, wants)
}

func assertCommitSQLState(t *testing.T, ctx context.Context, p *pgxpool.Pool, statement, want string, args ...any) {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, statement, args...); err != nil {
		assertPostgresCode(t, err, want)
		_ = tx.Rollback(ctx)
		return
	}
	err = tx.Commit(ctx)
	assertPostgresCode(t, err, want)
	_ = tx.Rollback(ctx)
}

func assertPostgresCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("database operation unexpectedly succeeded, want SQLSTATE %s", want)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != want {
		t.Fatalf("database error = %v, want SQLSTATE %s", err, want)
	}
}

func assertPostgresCodes(t *testing.T, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("database operation unexpectedly succeeded, want one of SQLSTATE %v", wants)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("database error = %v, want one of SQLSTATE %v", err, wants)
	}
	for _, want := range wants {
		if pgErr.Code == want {
			return
		}
	}
	t.Fatalf("database error = %v, want one of SQLSTATE %v", err, wants)
}

func concurrentClosedSuccessors(t *testing.T, ctx context.Context, p *pgxpool.Pool, libraryID, policyID, digest string) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			tx, err := p.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			_, err = tx.Exec(ctx, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,predecessor_binding_id,origin,actor_user_id,actor_session_id,audit_event_id) VALUES($1::uuid,2,$2::uuid,$3,$4::uuid,'initial',NULL,NULL,NULL)`, libraryID, policyID, digest, libraryID)
			if err == nil {
				err = tx.Commit(ctx)
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil {
			t.Fatal("concurrent generation-two successor unexpectedly succeeded")
		}
	}
}

// assertAuthorityInterleavings exercises the deferred initial-binding
// validator itself. The publication transaction creates a fresh library,
// owner membership, audit witness, binding, and state, but does not commit.
// An updater first acquires the committed actor/session row lock and commits
// a role downgrade or session revocation. Publication then commits and must
// observe the changed authority and fail with the validator's 23514. A
// separate RepeatableRead case pre-creates only a committed library and
// membership through the explicit test-fixture trigger bypass; publication
// creates its matching audit, binding, and state, then a membership revoke
// commits before the deferred validator's stale-snapshot locking read. This
// reaches the validator itself rather than an earlier actor foreign-key or
// stale-audit check.
func assertAuthorityInterleavings(t *testing.T, ctx context.Context, p *pgxpool.Pool, policyID, digest, suffix string) {
	t.Helper()
	for _, test := range []struct {
		name          string
		keyFragment   string
		mutate        string
		isolation     pgx.TxIsoLevel
		allowedErrors []string
	}{
		{name: "role change", keyFragment: "role", mutate: `UPDATE carlina.users SET system_role='user',auth_revision=auth_revision+1 WHERE user_id=$1::uuid`, isolation: pgx.ReadCommitted, allowedErrors: []string{"23514"}},
		{name: "session revoke", keyFragment: "session", mutate: `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance' WHERE session_id=$1::uuid`, isolation: pgx.ReadCommitted, allowedErrors: []string{"23514"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := "binding-publication-race-" + test.keyFragment + "-" + suffix
			userID, sessionID := insertCommittedPublicationActor(t, ctx, p, key)
			publication, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: test.isolation})
			if err != nil {
				t.Fatal(err)
			}
			defer publication.Rollback(ctx) //nolint:errcheck
			if test.isolation == pgx.RepeatableRead {
				var snapshotMarker int
				if err := publication.QueryRow(ctx, `SELECT 1`).Scan(&snapshotMarker); err != nil {
					t.Fatal(err)
				}
			}
			var storeID, libraryID, bindingID string
			if err := publication.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
				t.Fatal(err)
			}
			if err := publication.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&libraryID); err != nil {
				t.Fatal(err)
			}

			updater, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := updater.Exec(ctx, `SELECT user_id FROM carlina.users WHERE user_id=$1::uuid FOR UPDATE`, userID); err != nil {
				updater.Rollback(ctx) //nolint:errcheck
				t.Fatal(err)
			}
			if test.name == "session revoke" {
				if _, err := updater.Exec(ctx, test.mutate, sessionID); err != nil {
					updater.Rollback(ctx) //nolint:errcheck
					t.Fatal(err)
				}
			} else if _, err := updater.Exec(ctx, test.mutate, userID); err != nil {
				updater.Rollback(ctx) //nolint:errcheck
				t.Fatal(err)
			}
			if err := updater.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			if _, err := publication.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, userID); err != nil {
				t.Fatal(err)
			}
			var auditID int64
			if err := publication.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'identity.initial_library_created','library',$3::uuid::text,'success',$4,'{}'::jsonb) RETURNING event_id`, userID, sessionID, libraryID, key).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			if err := publication.QueryRow(ctx, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,origin,activation_validation_state,actor_user_id,actor_session_id,audit_event_id) VALUES($1::uuid,1,$2::uuid,$3,'initial','unvalidated',$4::uuid,$5::uuid,$6) RETURNING binding_id::text`, libraryID, policyID, digest, userID, sessionID, auditID).Scan(&bindingID); err != nil {
				t.Fatal(err)
			}
			if _, err := publication.Exec(ctx, `INSERT INTO carlina.library_derivative_policy_states(library_id,current_binding_id,generation,policy_id,policy_definition_digest) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4)`, libraryID, bindingID, policyID, digest); err != nil {
				t.Fatal(err)
			}
			if err := publication.Commit(ctx); err == nil {
				t.Fatal("publication unexpectedly committed after authority change")
			} else {
				assertPostgresCodes(t, err, test.allowedErrors...)
			}

			var libraries, bindings, states, audits int
			if err := p.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.libraries WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.library_derivative_policy_bindings WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.library_derivative_policy_states WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.audit_events WHERE request_id=$2)`, libraryID, key).Scan(&libraries, &bindings, &states, &audits); err != nil {
				t.Fatal(err)
			}
			if libraries != 0 || bindings != 0 || states != 0 || audits != 0 {
				t.Fatalf("failed publication left residue libraries=%d bindings=%d states=%d audits=%d", libraries, bindings, states, audits)
			}
		})
	}
	t.Run("membership revoke repeatable read", func(t *testing.T) {
		assertRepeatableReadMembershipInterleaving(t, ctx, p, policyID, digest, suffix)
	})
}

func assertRepeatableReadMembershipInterleaving(t *testing.T, ctx context.Context, p *pgxpool.Pool, policyID, digest, suffix string) {
	t.Helper()
	key := "binding-publication-race-rr-membership-" + suffix
	userID, sessionID := insertCommittedPublicationActor(t, ctx, p, key)
	libraryID := insertCommittedMembershipPublicationShape(t, ctx, p, key, userID, policyID)

	publication, err := p.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer publication.Rollback(ctx) //nolint:errcheck
	// Force the RepeatableRead snapshot before the authority updater commits.
	var snapshotMarker int
	if err := publication.QueryRow(ctx, `SELECT 1`).Scan(&snapshotMarker); err != nil {
		t.Fatal(err)
	}
	var auditID int64
	if err := publication.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'identity.initial_library_created','library',$3::uuid::text,'success',$4,'{}'::jsonb) RETURNING event_id`, userID, sessionID, libraryID, key).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	var bindingID string
	if err := publication.QueryRow(ctx, `INSERT INTO carlina.library_derivative_policy_bindings(library_id,generation,policy_id,policy_definition_digest,origin,activation_validation_state,actor_user_id,actor_session_id,audit_event_id) VALUES($1::uuid,1,$2::uuid,$3,'initial','unvalidated',$4::uuid,$5::uuid,$6) RETURNING binding_id::text`, libraryID, policyID, digest, userID, sessionID, auditID).Scan(&bindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := publication.Exec(ctx, `INSERT INTO carlina.library_derivative_policy_states(library_id,current_binding_id,generation,policy_id,policy_definition_digest) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4)`, libraryID, bindingID, policyID, digest); err != nil {
		t.Fatal(err)
	}

	updater, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := updater.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp(),membership_revision=membership_revision+1 WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, userID); err != nil {
		updater.Rollback(ctx) //nolint:errcheck
		t.Fatal(err)
	}
	if err := updater.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	if err := publication.Commit(ctx); err == nil {
		t.Fatal("repeatable-read publication unexpectedly committed after membership revoke")
	} else {
		// PostgreSQL normally reports serialization_failure from the validator's
		// FOR SHARE stale-snapshot lock; 23514 is accepted if the deferred
		// predicate observes the revoked membership directly.
		assertPostgresCodes(t, err, "40001", "23514")
	}
	cleanupPublicationShape(t, ctx, p, libraryID, key)
}

func insertCommittedMembershipPublicationShape(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, userID, policyID string) string {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	setAcceptanceLibraryBindingTriggers(t, ctx, tx, false)
	var storeID, libraryID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, key+"-store").Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_policy_id) VALUES($1,$2,$3::uuid,$4::uuid) RETURNING library_id::text`, key, key, storeID, policyID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'owner','active','exact',1,$2::uuid)`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	setAcceptanceLibraryBindingTriggers(t, ctx, tx, true)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return libraryID
}

func setAcceptanceLibraryBindingTriggers(t *testing.T, ctx context.Context, tx pgx.Tx, enable bool) {
	t.Helper()
	verb := "DISABLE"
	if enable {
		verb = "ENABLE"
	}
	for _, tableTrigger := range []string{
		"libraries_derivative_policy_mirror_valid",
		"library_derivative_policy_bindings_immutable",
		"library_derivative_policy_bindings_initial_valid",
		"library_derivative_policy_bindings_head_valid",
		"library_derivative_policy_states_rewrite_guard",
		"library_derivative_policy_states_head_valid",
	} {
		statement := "ALTER TABLE carlina.libraries " + verb + " TRIGGER " + tableTrigger
		switch tableTrigger {
		case "library_derivative_policy_bindings_immutable", "library_derivative_policy_bindings_initial_valid", "library_derivative_policy_bindings_head_valid":
			statement = "ALTER TABLE carlina.library_derivative_policy_bindings " + verb + " TRIGGER " + tableTrigger
		case "library_derivative_policy_states_rewrite_guard", "library_derivative_policy_states_head_valid":
			statement = "ALTER TABLE carlina.library_derivative_policy_states " + verb + " TRIGGER " + tableTrigger
		}
		if _, err := tx.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
}

func cleanupPublicationShape(t *testing.T, ctx context.Context, p *pgxpool.Pool, libraryID, key string) {
	t.Helper()
	if _, err := p.Exec(ctx, `DELETE FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Exec(ctx, `DELETE FROM carlina.stores WHERE backend_key=$1`, key+"-store"); err != nil {
		t.Fatal(err)
	}
	var libraries, bindings, states, audits int
	if err := p.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.libraries WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.library_derivative_policy_bindings WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.library_derivative_policy_states WHERE library_id=$1::uuid),(SELECT count(*) FROM carlina.audit_events WHERE request_id=$2)`, libraryID, key).Scan(&libraries, &bindings, &states, &audits); err != nil {
		t.Fatal(err)
	}
	if libraries != 0 || bindings != 0 || states != 0 || audits != 0 {
		t.Fatalf("failed publication left residue libraries=%d bindings=%d states=%d audits=%d", libraries, bindings, states, audits)
	}
}

func insertCommittedPublicationActor(t *testing.T, ctx context.Context, p *pgxpool.Pool, key string) (string, string) {
	t.Helper()
	var userID, sessionID string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'admin') RETURNING user_id::text`, key+"-user", key).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := p.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('a',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, key).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return userID, sessionID
}

func policyRoot(t *testing.T, ctx context.Context, p *pgxpool.Pool, key string, version int) (string, string) {
	t.Helper()
	var id, digest string
	if err := p.QueryRow(ctx, `SELECT policy_id::text,definition_digest FROM carlina.derivative_policies WHERE policy_key=$1 AND version=$2`, key, version).Scan(&id, &digest); err != nil {
		t.Fatal(err)
	}
	return id, digest
}

func insertPolicyRoot(t *testing.T, ctx context.Context, p *pgxpool.Pool, key, digest string) (string, string) {
	t.Helper()
	var id string
	if err := p.QueryRow(ctx, `INSERT INTO carlina.derivative_policies(policy_key,version,name,definition_digest) VALUES($1,2,$1,$2) RETURNING policy_id::text`, key, digest).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id, digest
}
