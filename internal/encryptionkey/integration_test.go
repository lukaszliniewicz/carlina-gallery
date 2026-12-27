//go:build integration

package encryptionkey

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func openGallery(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func writeKey(t *testing.T, letter string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential.key")
	if err := os.WriteFile(path, []byte(strings.Repeat(letter, 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func storedCheck(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	check, err := readCheck(ctx, pool, "")
	if err != nil {
		t.Fatal(err)
	}
	return string(check)
}

func TestLoadAcceptsOnlyTheKeyOfTheFirstStart(t *testing.T) {
	ctx, pool := openGallery(t)
	key, missing := writeKey(t, "a"), filepath.Join(t.TempDir(), "credential.key")

	if _, err := Load(ctx, pool, missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first start without a key file: %v", err)
	}
	if known, err := Known(ctx, pool); err != nil || known {
		t.Fatalf("a gallery without a key: known %t, %v", known, err)
	}

	// The server and the workers start at the same time.
	results := make(chan error, 3)
	for range cap(results) {
		go func() {
			_, err := Load(ctx, pool, key)
			results <- err
		}()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatalf("first start: %v", err)
		}
	}
	check := storedCheck(t, ctx, pool)
	if known, err := Known(ctx, pool); err != nil || !known || check == "" || strings.Contains(check, checkText) {
		t.Fatalf("after the first start: known %t, %v, check value of %d bytes", known, err, len(check))
	}

	cipher, err := Load(ctx, pool, key)
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	nonce, ciphertext, err := cipher.Seal("test", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if text, err := cipher.Open("test", nonce, ciphertext); err != nil || string(text) != "value" {
		t.Fatalf("the loaded cipher does not work: %v", err)
	}
	if _, err := Load(ctx, pool, writeKey(t, "b")); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("start with another key: %v", err)
	}
	if _, err := Load(ctx, pool, missing); !errors.Is(err, ErrMissingKey) {
		t.Fatalf("later start without the key file: %v", err)
	}
	if storedCheck(t, ctx, pool) != check {
		t.Fatal("a later start changed the check value")
	}
}

func TestLoadDoesNotAdoptAKeyForValuesThatExist(t *testing.T) {
	ctx, pool := openGallery(t)
	key := writeKey(t, "a")
	for name, insert := range map[string]string{
		"API key": `
			WITH person AS (INSERT INTO carlina.users (display_name) VALUES ('Key test') RETURNING user_id),
			slot AS (INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
				SELECT 'key-test', 'embedding.api_key', 'api_key', user_id FROM person RETURNING secret_slot_id, created_by)
			INSERT INTO carlina.runtime_secret_materials (secret_slot_id, material_version, purpose, nonce, ciphertext, created_by)
			SELECT secret_slot_id, 1, 'embedding.api_key', repeat('n', 12)::bytea, repeat('c', 17)::bytea, created_by FROM slot`,
		"app password": `
			WITH person AS (INSERT INTO carlina.users (display_name) VALUES ('Key test') RETURNING user_id),
			account AS (INSERT INTO carlina.connector_accounts
					(user_id, provider, server_url, origin_revision_id, external_subject, login_name)
				SELECT user_id, 'nextcloud', 'https://cloud.example.test', $1::uuid, 'key-test', 'key-test' FROM person
				RETURNING connector_account_id)
			INSERT INTO carlina.connector_credentials (connector_account_id, secret_kind, nonce, ciphertext)
			SELECT connector_account_id, 'app_password', repeat('n', 12)::bytea, repeat('c', 17)::bytea FROM account`,
	} {
		t.Run(name, func(t *testing.T) {
			transaction, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer transaction.Rollback(ctx) //nolint:errcheck
			var arguments []any
			if strings.Contains(insert, "$1") {
				originID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, "https://cloud.example.test")
				if err != nil {
					t.Fatal(err)
				}
				arguments = append(arguments, originID)
			}
			if _, err := transaction.Exec(ctx, insert, arguments...); err != nil {
				t.Fatal(err)
			}
			if err := transaction.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(ctx, pool, key); !errors.Is(err, ErrNoCheck) {
				t.Fatalf("start: %v", err)
			}
			if storedCheck(t, ctx, pool) != "" {
				t.Fatal("the gallery took a key that its values may not belong to")
			}
			if _, err := Forget(ctx, pool, nothingRuns); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := Load(ctx, pool, key); err != nil {
		t.Fatalf("start after the values were forgotten: %v", err)
	}
}

func nothingRuns(context.Context, pgx.Tx) error { return nil }

func TestAGalleryThatStartsMeanwhileWaitsForTheNewKey(t *testing.T) {
	ctx, pool := openGallery(t)
	if _, err := Load(ctx, pool, writeKey(t, "a")); err != nil {
		t.Fatal(err)
	}
	check, refusal := storedCheck(t, ctx, pool), errors.New("still running")
	if _, err := Forget(ctx, pool, func(context.Context, pgx.Tx) error { return refusal }); !errors.Is(err, refusal) {
		t.Fatalf("forgetting while the gallery runs: %v", err)
	}
	if storedCheck(t, ctx, pool) != check {
		t.Fatal("a refused command changed the check value")
	}

	next, started := writeKey(t, "b"), make(chan error, 1)
	if _, err := Forget(ctx, pool, func(context.Context, pgx.Tx) error {
		go func() {
			_, err := Load(ctx, pool, next)
			started <- err
		}()
		select {
		case err := <-started:
			t.Errorf("a gallery started before everything was forgotten: %v", err)
			started <- err
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatalf("start with the new key: %v", err)
	}
}

// tableContents returns a hash of the rows of every table.
func tableContents(t *testing.T, ctx context.Context, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT tablename::text FROM pg_tables WHERE schemaname = 'carlina'`)
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{}
	var table string
	for rows.Next() {
		if err := rows.Scan(&table); err != nil {
			t.Fatal(err)
		}
		contents[table] = ""
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for table := range contents {
		var hash string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(md5(string_agg(entry::text, E'\n' ORDER BY entry::text)), '') FROM carlina.`+
			table+` AS entry`).Scan(&hash); err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		contents[table] = hash
	}
	return contents
}

type gallery struct {
	repository *identity.Repository
	settings   *settings.Repository
	pool       *pgxpool.Pool
	originID   string
	session    identity.Session
}

// fence is the current state of the Nextcloud address. It is resolved for each
// request, as the server does.
func (g gallery) fence(t *testing.T, ctx context.Context) nextcloudorigin.Fence {
	t.Helper()
	fence, err := nextcloudorigin.ResolvePinned(ctx, g.pool, g.originID)
	if err != nil {
		t.Fatal(err)
	}
	return fence
}

const cloudURL = "https://cloud.example.test"

func openRepositories(t *testing.T, pool *pgxpool.Pool, cipher *identity.CredentialCipher) (*identity.Repository, *settings.Repository) {
	t.Helper()
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	settingsRepository, err := settings.NewRepository(pool, cipher)
	if err != nil {
		t.Fatal(err)
	}
	return repository, settingsRepository
}

func (g gallery) startFlow(t *testing.T, ctx context.Context) identity.NextcloudPoll {
	t.Helper()
	flow, secret, err := g.repository.CreateNextcloudFlow(ctx, &g.session, g.fence(t, ctx), cloudURL,
		cloudURL+"/login/v2/flow/test", cloudURL+"/login/v2/poll", []byte("forget-test-poll-token-0123456789"), "forget-test")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := g.repository.AcquireNextcloudFlow(ctx, &g.session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	return poll
}

func (g gallery) connect(t *testing.T, ctx context.Context, password string) identity.ConnectorAccount {
	t.Helper()
	poll := g.startFlow(t, ctx)
	account, _, err := g.repository.CompleteNextcloudFlow(ctx, g.fence(t, ctx), poll, identity.NextcloudAccountInput{
		ServerURL: cloudURL, UserID: "forget-test", LoginName: "forget-test", DisplayName: "Forget test",
		Capabilities: map[string]any{"version": map[string]any{"major": 34}},
	}, []byte(password), "forget-test", "forget-test")
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func TestForgetLeavesOnlyWhatTheLostKeyCannotOpen(t *testing.T) {
	ctx, pool := openGallery(t)
	cipher, err := Load(ctx, pool, writeKey(t, "a"))
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix("forget"))
	if err != nil {
		t.Fatal(err)
	}
	g := gallery{pool: pool}
	g.repository, g.settings = openRepositories(t, pool, cipher)
	g.session = identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	g.originID, err = testsupport.EnsureNextcloudOriginActive(ctx, transaction, cloudURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// A photo, an album, a connected account with a folder, and one value in
	// each table that holds encrypted ones.
	var photoID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text`,
		fixture.LibraryID).Scan(&photoID); err != nil {
		t.Fatal(err)
	}
	account := g.connect(t, ctx, "forget-test-app-password-one")
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos')`, account.ID, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	g.startFlow(t, ctx)
	if err := g.repository.EnqueueNextcloudCredentialCleanup(ctx, g.originID, cloudURL, "forget-test",
		[]byte("forget-test-old-app-password"), "forget_test"); err != nil {
		t.Fatal(err)
	}
	input := settings.CreateSecretSlotInput{Key: "forget-test", Purpose: "embedding.api_key", Kind: "api_key"}
	slot, reference, err := g.settings.EnsureSecretMaterial(ctx, fixture.Actor.UserID, input, []byte("forget-test-api-key"), "forget-test")
	if err != nil {
		t.Fatal(err)
	}
	pendingOriginValidation(t, ctx, pool, g.repository, fixture.Actor)

	before := tableContents(t, ctx, pool)
	forgotten, err := Forget(ctx, pool, nothingRuns)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Forgotten{APIKeys: 1, Accounts: 1, AppPasswords: 1, LoginFlows: 1, PasswordCleanups: 1}); forgotten != want {
		t.Fatalf("forgotten = %+v, want %+v", forgotten, want)
	}
	after := tableContents(t, ctx, pool)
	var changed []string
	for table, contents := range after {
		if before[table] != contents {
			changed = append(changed, table)
		}
	}
	slices.Sort(changed)
	// The visibility epochs are counters. A trigger raises them when an account
	// changes, so that background work looks at its libraries again.
	if want := []string{"audit_events", "connector_accounts", "connector_credentials", "installation",
		"library_derivative_preparation_execution_visibility_epochs", "nextcloud_credential_cleanups", "nextcloud_login_flows", "nextcloud_origin_validation_attempts",
		"runtime_secret_materials", "runtime_secret_slots"}; !slices.Equal(changed, want) {
		t.Fatalf("changed tables = %v, want %v", changed, want)
	}
	for _, table := range []string{"assets", "libraries", "library_memberships", "sessions", "source_bindings", "source_grants", "users"} {
		if after[table] == "" {
			t.Errorf("the test has no row in %s", table)
		}
	}
	var encrypted int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM carlina.runtime_secret_materials WHERE COALESCE(nonce, ciphertext) IS NOT NULL)
			+ (SELECT count(*) FROM carlina.connector_credentials WHERE COALESCE(nonce, ciphertext) IS NOT NULL)
			+ (SELECT count(*) FROM carlina.nextcloud_login_flows WHERE COALESCE(nonce, poll_token_ciphertext) IS NOT NULL)
			+ (SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE COALESCE(nonce, ciphertext) IS NOT NULL)
			+ (SELECT count(*) FROM carlina.nextcloud_origin_validation_attempts WHERE COALESCE(nonce, ciphertext) IS NOT NULL)`).
		Scan(&encrypted); err != nil || encrypted != 0 {
		t.Fatalf("%d encrypted values are left, %v", encrypted, err)
	}
	var auditEvents int
	var details map[string]int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) OVER (), details FROM carlina.audit_events
		WHERE event_type = 'installation.secrets_forgotten' AND outcome = 'success'`).Scan(&auditEvents, &details); err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"api_keys": 1, "accounts": 1, "app_passwords": 1, "login_flows": 1, "password_cleanups": 1}; auditEvents != 1 || !maps.Equal(details, want) {
		t.Fatalf("%d audit events with %v, want one with %v", auditEvents, details, want)
	}
	if accounts, err := g.repository.ListConnectorAccounts(ctx, fixture.Actor.UserID); err != nil || len(accounts) != 1 ||
		accounts[0].ID != account.ID || accounts[0].State != "reauthorization_required" {
		t.Fatalf("accounts after forgetting = %+v, %v", accounts, err)
	}
	if known, err := Known(ctx, pool); err != nil || known {
		t.Fatalf("the gallery still knows its lost key: %t, %v", known, err)
	}

	// The next key is taken, and accounts and API keys work with it.
	if cipher, err = Load(ctx, pool, writeKey(t, "b")); err != nil {
		t.Fatalf("start with a new key: %v", err)
	}
	g.repository, g.settings = openRepositories(t, pool, cipher)
	again := g.connect(t, ctx, "forget-test-app-password-two")
	if again.ID != account.ID || again.State != "active" {
		t.Fatalf("connected again = %+v, want account %s", again, account.ID)
	}
	credential, err := g.repository.LoadNextcloudCredentialForWorker(ctx, account.ID)
	if err != nil || string(credential.AppPassword) != "forget-test-app-password-two" {
		t.Fatalf("app password after connecting again: %v", err)
	}
	if err := g.settings.WithSecretMaterial(ctx, *reference, func([]byte) error { return nil }); !errors.Is(err, settings.ErrNotFound) {
		t.Fatalf("read the forgotten API key: %v", err)
	}
	current, err := g.settings.GetSecretSlot(ctx, slot.ID)
	if err != nil || current.State != "unset" || current.ActiveMaterialVersion != nil {
		t.Fatalf("slot after forgetting = %+v, %v", current, err)
	}
	current, err = g.settings.AddSecretMaterial(ctx, fixture.Actor.UserID, settings.AddSecretMaterialInput{
		SecretSlotID: slot.ID, ExpectedSlotRevision: current.Revision,
	}, []byte("forget-test-new-api-key"), "forget-test")
	if err != nil || current.State != "set" || current.ActiveMaterialVersion == nil || *current.ActiveMaterialVersion != 2 {
		t.Fatalf("enter an API key again = %+v, %v", current, err)
	}
	var value string
	if err := g.settings.WithSecretMaterial(ctx, settings.SecretMaterialReference{
		SecretSlotID: slot.ID, MaterialVersion: 2,
	}, func(plaintext []byte) error { value = string(plaintext); return nil }); err != nil || value != "forget-test-new-api-key" {
		t.Fatalf("read the new API key: %v", err)
	}
}

// pendingOriginValidation leaves an administrator half way through checking a
// Nextcloud address, with a stored poll token.
func pendingOriginValidation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, repository *identity.Repository,
	fixture testsupport.Schema54Actor,
) {
	t.Helper()
	const address = "https://validation.example.test"
	actor := nextcloudorigin.Actor{UserID: fixture.UserID, SessionID: fixture.SessionID, RequestID: "forget-test"}
	origins := nextcloudorigin.NewRepository(pool)
	status, err := origins.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := origins.Stage(ctx, actor, status.Authority,
		nextcloudorigin.StageInput{CanonicalOrigin: address, NetworkPolicy: nextcloudorigin.NetworkPublic})
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range staged.Origins {
		if origin.CanonicalOrigin != address {
			continue
		}
		candidate, err := nextcloudorigin.ResolveCandidate(ctx, pool, origin.OriginRevisionID)
		if err != nil {
			t.Fatal(err)
		}
		reservation, err := repository.ReserveNextcloudOriginValidationAttempt(ctx, actor, candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := repository.AttachNextcloudOriginValidationAttempt(ctx, actor, candidate, reservation.Attempt.ID,
			identity.OriginValidationPollEnvelope{PollURL: address + "/login/v2/poll", PollToken: []byte(strings.Repeat("p", 32))}); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("the staged address is missing")
}

func TestCheckValueHasItsOwnPurpose(t *testing.T) {
	ctx, pool := openGallery(t)
	cipher, err := Load(ctx, pool, writeKey(t, "a"))
	if err != nil {
		t.Fatal(err)
	}
	check := []byte(storedCheck(t, ctx, pool))
	if _, err := cipher.Open(credentialpurpose.KeyCheck, check[:nonceSize], check[nonceSize:]); err != nil {
		t.Fatal(err)
	}
	// Another sealed value is not a check value, even with the right key.
	nonce, ciphertext, err := cipher.Seal("test", []byte(checkText))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string][]byte{"other purpose": append(nonce, ciphertext...), "too short": check[:nonceSize]} {
		if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET encryption_key_check = $1 WHERE singleton`, value); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(ctx, pool, writeKey(t, "a")); !errors.Is(err, ErrWrongKey) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
