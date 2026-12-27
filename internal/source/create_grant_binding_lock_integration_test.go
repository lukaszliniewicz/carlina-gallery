//go:build integration

package source

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestScheduledReconcileLocksBindingBeforeGrantAuthority(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 10, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	t.Cleanup(func() { fixture.cleanup(t) })
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET next_reconcile_at = clock_timestamp() - interval '1 minute'
		WHERE source_binding_id = $1::uuid
	`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}
	scheduled, err := fixture.sources.scheduleReconciliations(ctx, time.Minute, 1)
	if err != nil || scheduled.Eligible != 1 || scheduled.Created != 1 {
		t.Fatalf("scheduleReconciliations() = %+v, %v", scheduled, err)
	}
	job, claimed, err := fixture.sources.jobs.ClaimKind(ctx, "source", "source.reconcile",
		"scheduled-reconcile-binding-order")
	if err != nil || !claimed {
		t.Fatalf("ClaimKind(source.reconcile) claimed=%v error=%v", claimed, err)
	}
	var target ScheduledReconcile
	if err := json.Unmarshal(job.Payload, &target); err != nil {
		t.Fatal(err)
	}
	if target.SourceBindingID != fixture.bindingID {
		t.Fatal("claimed unrelated scheduled reconciliation")
	}
	resolved, err := fixture.sources.resolveDAVScheduledTarget(ctx, target)
	if err != nil {
		t.Fatal(err)
	}

	bindingBarrier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bindingBarrier.Rollback(ctx) }()
	if _, err := bindingBarrier.Exec(ctx, `
		SELECT source_binding_id
		FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid
		FOR UPDATE
	`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}

	type acquisitionResult struct {
		step scanStep
		err  error
	}
	reconcileResult := make(chan acquisitionResult, 1)
	go func() {
		step, acquireErr := fixture.sources.acquireScheduledStep(ctx, job.CurrentLease(), resolved)
		reconcileResult <- acquisitionResult{step: step, err: acquireErr}
	}()
	waitForScheduledReconcileBindingWait(t, ctx, pool)
	select {
	case result := <-reconcileResult:
		t.Fatalf("acquireScheduledStep returned before binding release: %v", result.err)
	default:
	}

	// A reconcile waiting on the canonical binding must not already own the
	// grant row. Derivative publication can then finish its binding-first source
	// authority graph instead of cycling with a grant-first reconcile query.
	grantProbe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grantProbe.Exec(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
		_ = grantProbe.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := grantProbe.Exec(ctx, `
		SELECT source_grant_id
		FROM carlina.source_grants
		WHERE source_grant_id = $1::uuid
		FOR UPDATE
	`, fixture.bindingID); err != nil {
		_ = grantProbe.Rollback(ctx)
		t.Fatalf("grant must remain unlocked while reconcile waits for binding: %v", err)
	}
	if err := grantProbe.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := bindingBarrier.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var acquired scanStep
	select {
	case result := <-reconcileResult:
		if result.err != nil {
			t.Fatalf("acquireScheduledStep() after binding release = %v", result.err)
		}
		acquired = result.step
	case <-time.After(10 * time.Second):
		t.Fatal("acquireScheduledStep did not complete after binding release")
	}

	applyBarrier, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = applyBarrier.Rollback(ctx) }()
	if _, err := applyBarrier.Exec(ctx, `
		SELECT source_binding_id
		FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid
		FOR UPDATE
	`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}
	type applicationResult struct {
		scan Scan
		err  error
	}
	applyResult := make(chan applicationResult, 1)
	go func() {
		scan, applyErr := fixture.sources.applyStep(ctx, acquired, []discoveredObject{{
			ExternalID: "scheduled-reconcile-binding-root", IdentityKind: "fileid",
			Path: acquired.Directory, Name: "Existing", IsCollection: true,
		}}, 0, testDAVBinding{})
		applyResult <- applicationResult{scan: scan, err: applyErr}
	}()
	waitForScheduledReconcileBindingWait(t, ctx, pool)
	select {
	case result := <-applyResult:
		t.Fatalf("applyStep returned before binding release: %+v, %v", result.scan, result.err)
	default:
	}
	grantApplyProbe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grantApplyProbe.Exec(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
		_ = grantApplyProbe.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := grantApplyProbe.Exec(ctx, `
		SELECT source_grant_id
		FROM carlina.source_grants
		WHERE source_grant_id = $1::uuid
		FOR UPDATE
	`, fixture.bindingID); err != nil {
		_ = grantApplyProbe.Rollback(ctx)
		t.Fatalf("grant must remain unlocked while applyStep waits for binding: %v", err)
	}
	if err := grantApplyProbe.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := applyBarrier.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-applyResult:
		if result.err != nil {
			t.Fatalf("applyStep() after binding release = %v", result.err)
		}
		if result.scan.State != "completed" {
			t.Fatalf("applyStep() state = %q, want completed", result.scan.State)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("applyStep did not complete after binding release")
	}
}

func waitForScheduledReconcileBindingWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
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
				  AND query LIKE '%carlina:lock-dav-binding-for-reconcile%'
			)
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("scheduled reconcile did not wait on the binding-first lock barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCreateGrantLocksCanonicalBindingsBeforeMembershipRevocation(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 10, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	t.Cleanup(func() { fixture.cleanup(t) })

	publication, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = publication.Rollback(ctx) }()
	if _, err := publication.Exec(ctx, `
		SELECT source_binding_id
		FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid
		FOR UPDATE
	`, fixture.bindingID); err != nil {
		t.Fatal(err)
	}

	grantContext, cancelGrant := context.WithTimeout(ctx, 15*time.Second)
	defer cancelGrant()
	grantResult := make(chan error, 1)
	go func() {
		_, createErr := fixture.sources.createGrant(grantContext, fixture.session, CreateGrantInput{
			ConnectorAccountID: fixture.connectorID,
			LibraryID:          fixture.libraryID,
			RootPath:           "/New",
		}, "grant-binding-lock")
		grantResult <- createErr
	}()
	waitForCanonicalBindingWaits(t, ctx, pool, 1)

	revocationContext, cancelRevocation := context.WithTimeout(ctx, 15*time.Second)
	defer cancelRevocation()
	revocationResult := make(chan error, 1)
	go func() {
		revocationResult <- fixture.identities.RevokeMembership(revocationContext, fixture.adminID,
			fixture.libraryID, fixture.targetUserID, "grant-binding-lock-revoke")
	}()
	waitForCanonicalBindingWaits(t, ctx, pool, 2)

	// Both real operations must still be behind publication's canonical-binding
	// fence. The former createGrant order held this KEY SHARE lock before it
	// waited on the binding, which made RevokeMembership's binding-first UPDATE
	// lock a direct cycle.
	probe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probe.Exec(ctx, `SET LOCAL lock_timeout = '250ms'`); err != nil {
		_ = probe.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := probe.Exec(ctx, `
		SELECT library_id
		FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid
		FOR UPDATE
	`, fixture.libraryID, fixture.targetUserID); err != nil {
		_ = probe.Rollback(ctx)
		t.Fatalf("membership must remain unlocked while createGrant waits for binding: %v", err)
	}
	if err := probe.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := publication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-revocationResult:
		if err != nil {
			t.Fatalf("RevokeMembership() after binding release = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RevokeMembership did not complete after the binding was released")
	}
	select {
	case err := <-grantResult:
		if err != nil && !errors.Is(err, ErrForbidden) {
			t.Fatalf("createGrant() after membership revocation = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("createGrant did not complete after the binding was released")
	}

	var membershipState string
	if err := pool.QueryRow(ctx, `
		SELECT state
		FROM carlina.library_memberships
		WHERE library_id = $1::uuid AND user_id = $2::uuid
	`, fixture.libraryID, fixture.targetUserID).Scan(&membershipState); err != nil {
		t.Fatal(err)
	}
	if membershipState != "revoked" {
		t.Fatalf("membership state = %q, want revoked", membershipState)
	}
	var activeGrants, activeBindings int
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE source_grant.state = 'active'),
			count(*) FILTER (WHERE binding.state = 'active')
		FROM carlina.source_grants AS source_grant
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_grant.source_grant_id
		 AND binding.nextcloud_source_grant_id = source_grant.source_grant_id
		WHERE source_grant.connector_account_id = $1::uuid
		  AND source_grant.library_id = $2::uuid
	`, fixture.connectorID, fixture.libraryID).Scan(&activeGrants, &activeBindings); err != nil {
		t.Fatal(err)
	}
	if activeGrants != 0 || activeBindings != 0 {
		t.Fatalf("stale source authority after grant/revoke race = grants %d bindings %d", activeGrants, activeBindings)
	}
}

type createGrantBindingLockFixture struct {
	identities   *identity.Repository
	sources      *Repository
	session      identity.Session
	adminID      string
	targetUserID string
	libraryID    string
	connectorID  string
	bindingID    string
	storeID      string
}

func newCreateGrantBindingLockFixture(t *testing.T, ctx context.Context,
	pool *pgxpool.Pool,
) createGrantBindingLockFixture {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	identities, err := identity.New(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	sources, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	fixture := createGrantBindingLockFixture{identities: identities, sources: sources}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local')
		RETURNING store_id::text
	`, "grant-binding-lock-store-"+suffix).Scan(&fixture.storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if fixture.libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool,
		"grant-binding-lock-library-"+suffix, "Grant binding lock library "+suffix, fixture.storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'admin')
		RETURNING user_id::text
	`, "grant-binding-lock-admin-"+suffix, "Grant binding lock admin "+suffix).Scan(&fixture.adminID); err != nil {
		t.Fatal(err)
	}
	password := []byte("grant binding lock contributor password")
	passwordHash, err := hasher.Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO carlina.users (username, display_name)
			VALUES ($1, $2)
			RETURNING user_id
		), credential AS (
			INSERT INTO carlina.local_credentials (user_id, password_hash)
			SELECT user_id, $3 FROM inserted
		)
		SELECT user_id::text FROM inserted
	`, "grant-binding-lock-user-"+suffix, "Grant binding lock contributor "+suffix,
		passwordHash).Scan(&fixture.targetUserID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES
			($1::uuid, $2::uuid, 'owner', $2::uuid),
			($1::uuid, $3::uuid, 'contributor', $2::uuid)
	`, fixture.libraryID, fixture.adminID, fixture.targetUserID); err != nil {
		t.Fatal(err)
	}
	origin := "https://grant-binding-lock-" + suffix + ".test"
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, origin)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts
			(user_id, provider, server_url, origin_revision_id, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', $2, $3::uuid, $4, $4)
		RETURNING connector_account_id::text
	`, fixture.targetUserID, origin, originRevisionID,
		"grant-binding-lock-subject-"+suffix).Scan(&fixture.connectorID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := insertCreateGrantBindingLockCredential(ctx, pool, fixture.connectorID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Existing')
		RETURNING source_grant_id::text
	`, fixture.connectorID, fixture.libraryID).Scan(&fixture.bindingID); err != nil {
		t.Fatal(err)
	}
	issued, err := identities.AuthenticateLocal(ctx, "grant-binding-lock-user-"+suffix, password,
		"grant binding lock", "grant-binding-lock-authenticate")
	if err != nil {
		t.Fatal(err)
	}
	fixture.session = issued.Session
	return fixture
}

func insertCreateGrantBindingLockCredential(ctx context.Context, pool *pgxpool.Pool, connectorID string) error {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var activeKeyID string
	var generation int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(credential_active_key_id, ''), credential_key_generation
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE
	`).Scan(&activeKeyID, &generation); err != nil {
		return err
	}
	if generation == 0 {
		activeKeyID = "source-integration"
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton
		`, activeKeyID); err != nil {
			return err
		}
	} else if activeKeyID == "" {
		return errors.New("active credential key authority is incomplete")
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.connector_credentials
			(connector_account_id, secret_kind, key_id, nonce, ciphertext)
		VALUES ($1::uuid, 'app_password', $2, $3, $4)
	`, connectorID, activeKeyID, []byte("012345678901"), []byte("01234567890123456")); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return err
	}
	return nil
}

func (fixture createGrantBindingLockFixture) cleanup(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = fixture.sources.pool.Exec(ctx, `
		DELETE FROM carlina.audit_events
		WHERE actor_user_id = $1::uuid OR actor_user_id = $2::uuid
		   OR subject_id = $1 OR subject_id = $2
	`, fixture.adminID, fixture.targetUserID)
	_, _ = fixture.sources.pool.Exec(ctx, `DELETE FROM carlina.libraries WHERE library_id = $1::uuid`, fixture.libraryID)
	if _, err := fixture.sources.pool.Exec(ctx, `DELETE FROM carlina.jobs
		WHERE kind = 'source.reconcile' AND COALESCE(payload->>'source_binding_id', payload->>'source_grant_id') = $1`, fixture.bindingID); err != nil {
		t.Errorf("clean up fixture reconciliation job: %v", err)
	}
	_, _ = fixture.sources.pool.Exec(ctx, `DELETE FROM carlina.users WHERE user_id = $1::uuid`, fixture.targetUserID)
	_, _ = fixture.sources.pool.Exec(ctx, `DELETE FROM carlina.users WHERE user_id = $1::uuid`, fixture.adminID)
	_, _ = fixture.sources.pool.Exec(ctx, `DELETE FROM carlina.stores WHERE store_id = $1::uuid`, fixture.storeID)
}

func waitForCanonicalBindingWaits(t *testing.T, ctx context.Context, pool *pgxpool.Pool, wanted int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `
			SELECT count(*)
			FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock' AND query LIKE '%source_bindings%'
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= wanted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("wanted %d source-binding lock waits, observed %d", wanted, waiting)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
