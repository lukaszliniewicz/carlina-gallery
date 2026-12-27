//go:build integration

package identity

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestRevocationLocksCanonicalSourceBindingsBeforeAuthority(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	repository, adminID, libraryID, cleanup := newBindingLockIdentityFixture(t, ctx, pool, suffix)
	t.Cleanup(func() { cleanup(t) })

	for _, test := range []struct {
		name   string
		revoke func(context.Context, string) error
		verify func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, targetUserID string, grantIDs []string)
	}{
		{
			name: "membership revocation",
			revoke: func(revocationContext context.Context, targetUserID string) error {
				return repository.RevokeMembership(revocationContext, adminID, libraryID, targetUserID,
					"binding-lock-membership-"+suffix)
			},
			verify: assertBindingLockMembershipRevocation,
		},
		{
			name: "user disable",
			revoke: func(revocationContext context.Context, targetUserID string) error {
				return repository.DisableUser(revocationContext, adminID, targetUserID,
					"binding-lock-disable-"+suffix)
			},
			verify: assertBindingLockUserDisable,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := insertBindingLockRevocationTarget(t, ctx, pool, libraryID, suffix+"."+test.name)
			publication, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = publication.Rollback(ctx) }()
			if _, err := publication.Exec(ctx, `
				SELECT binding.source_binding_id
				FROM carlina.source_bindings AS binding
				WHERE binding.source_binding_id = $1::uuid
				FOR UPDATE OF binding
			`, fixture.FirstBindingID); err != nil {
				t.Fatal(err)
			}

			revocationContext, cancelRevocation := context.WithTimeout(ctx, 15*time.Second)
			defer cancelRevocation()
			revocationResult := make(chan error, 1)
			go func() {
				revocationResult <- test.revoke(revocationContext, fixture.TargetUserID)
			}()
			waitForBindingLockWait(t, ctx, pool)

			if _, err := publication.Exec(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
				t.Fatal(err)
			}
			// Publication takes its source-owner and membership locks only after
			// the binding fence. If revocation took either authority lock first,
			// this is the opposing half of the deadlock and lock_timeout fires.
			if _, err := publication.Exec(ctx, `
				SELECT user_id
				FROM carlina.users
				WHERE user_id = $1::uuid
				FOR SHARE
			`, fixture.TargetUserID); err != nil {
				t.Fatalf("publication source-owner lock after binding = %v", err)
			}
			if _, err := publication.Exec(ctx, `
				SELECT library_id
				FROM carlina.libraries
				WHERE library_id = $1::uuid
				FOR SHARE
			`, libraryID); err != nil {
				t.Fatalf("publication library lock after binding = %v", err)
			}
			if _, err := publication.Exec(ctx, `
				SELECT library_id
				FROM carlina.library_memberships
				WHERE library_id = $1::uuid AND user_id = $2::uuid
				FOR SHARE
			`, libraryID, fixture.TargetUserID); err != nil {
				t.Fatalf("publication source-membership lock after binding = %v", err)
			}
			if err := publication.Rollback(ctx); err != nil {
				t.Fatal(err)
			}

			select {
			case err := <-revocationResult:
				if err != nil {
					t.Fatalf("revocation after binding release = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("revocation did not complete after publication released the binding")
			}
			test.verify(t, ctx, pool, fixture.TargetUserID, fixture.GrantIDs)
		})
	}
}

type bindingLockRevocationTarget struct {
	TargetUserID   string
	FirstBindingID string
	GrantIDs       []string
}

func newBindingLockIdentityFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	suffix string,
) (*Repository, string, string, func(*testing.T)) {
	t.Helper()
	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := NewCredentialCipher("binding-lock", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithOptions(pool, hasher, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, RepositoryOptions{CredentialKeyring: keyring})
	if err != nil {
		t.Fatal(err)
	}
	var previousCredentialKeyID pgtype.Text
	var previousCredentialGeneration int64
	if err := pool.QueryRow(ctx, `
		SELECT credential_active_key_id, credential_key_generation
		FROM carlina.installation
		WHERE singleton
	`).Scan(&previousCredentialKeyID, &previousCredentialGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET credential_active_key_id = $1, credential_key_generation = 1
		WHERE singleton
	`, cipher.KeyID()); err != nil {
		t.Fatal(err)
	}

	var storeID, libraryID, adminID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local')
		RETURNING store_id::text
	`, "binding-lock-store-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"binding-lock-library-"+suffix, "Binding lock library "+suffix, storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'admin')
		RETURNING user_id::text
	`, "binding-lock-admin-"+suffix, "Binding lock admin "+suffix).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)
	`, libraryID, adminID); err != nil {
		t.Fatal(err)
	}

	cleanup := func(t *testing.T) {
		t.Helper()
		cleanupContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanupContext, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = $2
			WHERE singleton
		`, previousCredentialKeyID, previousCredentialGeneration)
		_, _ = pool.Exec(cleanupContext, `
			DELETE FROM carlina.audit_events
			WHERE actor_user_id = $1::uuid OR subject_id = $1
		`, adminID)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.libraries WHERE library_id = $1::uuid`, libraryID)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.users WHERE user_id = $1::uuid`, adminID)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.stores WHERE store_id = $1::uuid`, storeID)
	}
	return repository, adminID, libraryID, cleanup
}

func insertBindingLockRevocationTarget(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, suffix string,
) bindingLockRevocationTarget {
	t.Helper()
	name := strconv.FormatInt(time.Now().UnixNano(), 36)
	var targetUserID, connectorID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, $2)
		RETURNING user_id::text
	`, "binding-lock-member-"+name, "Binding lock member "+suffix).Scan(&targetUserID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanupContext, `
			DELETE FROM carlina.audit_events
			WHERE actor_user_id = $1::uuid OR subject_id = $1
		`, targetUserID)
		_, _ = pool.Exec(cleanupContext, `DELETE FROM carlina.users WHERE user_id = $1::uuid`, targetUserID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'contributor', $2::uuid)
	`, libraryID, targetUserID); err != nil {
		t.Fatal(err)
	}
	connectorOrigin := "https://binding-lock-" + name + ".test"
	originTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	connectorOriginRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, originTransaction, connectorOrigin)
	if err != nil {
		_ = originTransaction.Rollback(ctx)
		t.Fatalf("ensure connector origin fixture pin: %v", err)
	}
	if err := originTransaction.Commit(ctx); err != nil {
		t.Fatalf("commit connector origin fixture pin: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts
			(user_id, provider, origin_revision_id, server_url, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', $2::uuid, $3, $4, $4)
		RETURNING connector_account_id::text
	`, targetUserID, connectorOriginRevisionID, connectorOrigin, "binding-lock-subject-"+name).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	result := bindingLockRevocationTarget{TargetUserID: targetUserID, GrantIDs: make([]string, 0, 2)}
	for _, rootPath := range []string{"/One", "/Two"} {
		var grantID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
			VALUES ($1::uuid, $2::uuid, $3)
			RETURNING source_grant_id::text
		`, connectorID, libraryID, rootPath).Scan(&grantID); err != nil {
			t.Fatal(err)
		}
		result.GrantIDs = append(result.GrantIDs, grantID)
	}
	if err := pool.QueryRow(ctx, `
		SELECT source_binding_id::text
		FROM carlina.source_bindings
		WHERE source_binding_id = ANY($1::uuid[])
		ORDER BY source_binding_id
		LIMIT 1
	`, result.GrantIDs).Scan(&result.FirstBindingID); err != nil {
		t.Fatal(err)
	}
	return result
}

func waitForBindingLockWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
				  AND (query LIKE '%source_bindings%' OR query LIKE '%UPDATE carlina.source_grants%')
			)
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("revocation did not wait on the publication-held canonical source binding")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertBindingLockMembershipRevocation(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	targetUserID string, grantIDs []string,
) {
	t.Helper()
	var membershipState, userState string
	if err := pool.QueryRow(ctx, `
		SELECT membership.state, user_row.state
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS user_row ON user_row.user_id = membership.user_id
		WHERE membership.user_id = $1::uuid
		ORDER BY membership.library_id
		LIMIT 1
	`, targetUserID).Scan(&membershipState, &userState); err != nil {
		t.Fatal(err)
	}
	if membershipState != "revoked" || userState != "active" {
		t.Fatalf("membership revocation authority state = membership %q user %q", membershipState, userState)
	}
	assertBindingLockGrantsRevoked(t, ctx, pool, grantIDs)
}

func assertBindingLockUserDisable(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	targetUserID string, grantIDs []string,
) {
	t.Helper()
	var membershipState, userState string
	if err := pool.QueryRow(ctx, `
		SELECT membership.state, user_row.state
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS user_row ON user_row.user_id = membership.user_id
		WHERE membership.user_id = $1::uuid
		ORDER BY membership.library_id
		LIMIT 1
	`, targetUserID).Scan(&membershipState, &userState); err != nil {
		t.Fatal(err)
	}
	if membershipState != "revoked" || userState != "disabled" {
		t.Fatalf("disabled user authority state = membership %q user %q", membershipState, userState)
	}
	assertBindingLockGrantsRevoked(t, ctx, pool, grantIDs)
}

func assertBindingLockGrantsRevoked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, grantIDs []string) {
	t.Helper()
	var revokedGrants, revokedBindings int
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE source_grant.state = 'revoked'),
			count(*) FILTER (WHERE binding.state = 'revoked')
		FROM carlina.source_grants AS source_grant
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_grant.source_grant_id
		 AND binding.nextcloud_source_grant_id = source_grant.source_grant_id
		WHERE source_grant.source_grant_id = ANY($1::uuid[])
	`, grantIDs).Scan(&revokedGrants, &revokedBindings); err != nil {
		t.Fatal(err)
	}
	if revokedGrants != len(grantIDs) || revokedBindings != len(grantIDs) {
		t.Fatalf("terminal source authority = grants %d bindings %d, want %d each",
			revokedGrants, revokedBindings, len(grantIDs))
	}
}
