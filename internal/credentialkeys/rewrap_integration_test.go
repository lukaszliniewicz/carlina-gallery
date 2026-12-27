//go:build integration

package credentialkeys

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestProcessRewrapAllClassesInOrderAndCompletesPostgreSQL(t *testing.T) {
	pool := rewrapTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	service, repository, claimed, oldKeyID, newKeyID := setupRewrapJob(t, ctx, pool)
	wantClasses := []string{
		"runtime_secret_materials",
		"connector_credentials",
		"nextcloud_login_flows",
		"nextcloud_origin_validation_attempts",
		"nextcloud_credential_cleanups",
		"credential_key_attestations",
	}
	for index, wantClass := range wantClasses {
		result, err := service.ProcessRewrap(ctx, claimed, 1)
		if err != nil {
			t.Fatalf("ProcessRewrap(class %s) = %v", wantClass, err)
		}
		if result.Processed != 1 || result.Completed || result.Remaining != int64(len(wantClasses)-index-1) {
			t.Fatalf("ProcessRewrap(class %s) = %+v", wantClass, result)
		}
		var progress struct {
			SchemaVersion int64  `json:"schema_version"`
			Processed     int    `json:"processed"`
			Remaining     int64  `json:"remaining"`
			Class         string `json:"class"`
		}
		var progressDocument []byte
		if err := pool.QueryRow(ctx, `SELECT progress FROM carlina.jobs WHERE job_id = $1::uuid`, claimed.ID).Scan(&progressDocument); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(progressDocument, &progress); err != nil {
			t.Fatal(err)
		}
		if progress.SchemaVersion != 1 || progress.Processed != 1 || progress.Remaining != result.Remaining || progress.Class != wantClass {
			t.Fatalf("progress after %s = %+v", wantClass, progress)
		}
		assertRewrapProgressRedacted(t, progressDocument, oldKeyID, newKeyID)
	}
	completed, err := service.ProcessRewrap(ctx, claimed, 1)
	if err != nil {
		t.Fatalf("ProcessRewrap(completion) = %v", err)
	}
	if !completed.Completed || completed.Processed != 0 || completed.Remaining != 0 {
		t.Fatalf("ProcessRewrap(completion) = %+v", completed)
	}
	job, err := repository.Get(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != jobs.StateSucceeded {
		t.Fatalf("completed job state = %q", job.State)
	}
	assertRewrapProgressRedacted(t, job.Result, oldKeyID, newKeyID)
	assertAllRewrapSourceEnvelopes(t, ctx, pool, newKeyID)
}

func TestProcessRewrapRollsBackForCancellationAndLostLeasePostgreSQL(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		pool := rewrapTestPool(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		service, repository, claimed, oldKeyID, _ := setupRewrapJob(t, ctx, pool)
		if _, err := repository.RequestCancellation(ctx, claimed.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ProcessRewrap(ctx, claimed, 1); !errors.Is(err, jobs.ErrCancellationRequested) {
			t.Fatalf("ProcessRewrap(cancelled) = %v, want ErrCancellationRequested", err)
		}
		assertRuntimeMaterialStillSource(t, ctx, pool, oldKeyID)
	})

	t.Run("lost lease", func(t *testing.T) {
		pool := rewrapTestPool(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		service, _, claimed, oldKeyID, _ := setupRewrapJob(t, ctx, pool)
		if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&claimed.LeaseToken); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ProcessRewrap(ctx, claimed, 1); !errors.Is(err, jobs.ErrLeaseLost) {
			t.Fatalf("ProcessRewrap(lost lease) = %v, want ErrLeaseLost", err)
		}
		assertRuntimeMaterialStillSource(t, ctx, pool, oldKeyID)
	})
}

func TestProcessRewrapLocksInstallationBeforeDomainPostgreSQL(t *testing.T) {
	pool := rewrapTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	service, _, claimed, _, _ := setupRewrapJob(t, ctx, pool)

	rowTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rowTransaction.Rollback(ctx) //nolint:errcheck
	if _, err := rowTransaction.Exec(ctx, `
		SELECT 1 FROM carlina.runtime_secret_materials
		ORDER BY secret_slot_id, material_version LIMIT 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	processed := make(chan error, 1)
	go func() {
		_, processErr := service.ProcessRewrap(ctx, claimed, 1)
		processed <- processErr
	}()
	waitForRewrapLock(t, ctx, pool, "runtime_secret_materials")

	authorityLocked := make(chan error, 1)
	go func() {
		_, lockErr := pool.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR UPDATE`)
		authorityLocked <- lockErr
	}()
	select {
	case err := <-authorityLocked:
		t.Fatalf("authority lock completed before blocked rewrap released it: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := rowTransaction.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-processed; err != nil {
		t.Fatalf("ProcessRewrap(lock order) = %v", err)
	}
	if err := <-authorityLocked; err != nil {
		t.Fatal(err)
	}
}

func setupRewrapJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (*Service, *jobs.Repository, jobs.Job, string, string) {
	t.Helper()
	oldKeyID, newKeyID := "rewrap-old", "rewrap-new"
	oldRing := rewrapTestKeyring(t, oldKeyID, nil)
	newRing := rewrapTestKeyring(t, newKeyID, []string{oldKeyID})
	repository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	oldService, err := NewService(pool, repository, oldRing)
	if err != nil {
		t.Fatal(err)
	}
	if err := oldService.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ('rewrap-test-admin', 'rewrap-test-admin', 'admin')
		RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('c',64),repeat('d',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	seedRewrapSourceRows(t, ctx, pool, oldRing, userID)
	originRepository := nextcloudorigin.NewRepository(pool)
	actor := nextcloudorigin.Actor{UserID: userID, SessionID: sessionID, RequestID: "rewrap-origin-stage"}
	status, err := originRepository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := originRepository.Stage(ctx, actor, status.Authority, nextcloudorigin.StageInput{CanonicalOrigin: "https://validation.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := nextcloudorigin.ResolveCandidate(ctx, pool, staged.Origins[len(staged.Origins)-1].OriginRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	seedRewrapOriginValidationAttempt(t, ctx, pool, oldRing, actor, candidate)
	service, err := NewService(pool, repository, newRing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Rotate(ctx, userID, 1, oldKeyID, "rewrap-test-rotation"); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := repository.Claim(ctx, rewrapQueue, "rewrap-test-worker")
	if err != nil || !found {
		t.Fatalf("claim rewrap job = %+v, found=%t, error=%v", claimed, found, err)
	}
	return service, repository, claimed, oldKeyID, newKeyID
}

func seedRewrapOriginValidationAttempt(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence) {
	t.Helper()
	var attemptID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&attemptID); err != nil {
		t.Fatal(err)
	}
	purpose, err := credentialpurpose.NextcloudOriginValidationFlow(attemptID)
	if err != nil {
		t.Fatal(err)
	}
	envelope := rewrapTestEnvelope(t, keyring, purpose, `{"schema_version":1,"poll_url":"https://validation.example.test/login/v2/poll","poll_token":"0123456789abcdef0123456789abcdef"}`)
	defer envelope.Wipe()
	if _, err = pool.Exec(ctx, `
		WITH stamp AS (SELECT clock_timestamp() AS value)
		INSERT INTO carlina.nextcloud_origin_validation_attempts(
			attempt_id,origin_id,origin_revision_id,definition_digest,canonical_origin,network_policy,
			authority_generation,authority_generation_id,authority_digest,lifecycle_revision_id,lifecycle_generation,
			lifecycle_state,lifecycle_validation_state,actor_user_id,actor_session_id,request_id,browser_secret_hash,
			state,key_id,nonce,ciphertext,created_at,expires_at,attached_at)
		SELECT $1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9,$10::uuid,$11,$12,$13,
		       $14::uuid,$15::uuid,'rewrap-origin-validation',repeat('e',64),'pending',$16,$17,$18,
		       stamp.value,stamp.value+interval '20 minutes',stamp.value
		FROM stamp`, attemptID, candidate.OriginID, candidate.OriginRevisionID, candidate.DefinitionDigest,
		candidate.CanonicalOrigin, candidate.NetworkPolicy, candidate.AuthorityGeneration, candidate.AuthorityGenerationID,
		candidate.AuthorityDigest, candidate.LifecycleRevisionID, candidate.LifecycleGeneration, candidate.State,
		candidate.ValidationState, actor.UserID, actor.SessionID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err != nil {
		t.Fatal(err)
	}
}

func seedRewrapSourceRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring, userID string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin rewrap source fixture transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	const canonicalOrigin = "https://cloud.example.test"
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, canonicalOrigin)
	if err != nil {
		t.Fatalf("ensure rewrap source origin pin: %v", err)
	}
	var slotID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ('rewrap.runtime', 'rewrap.runtime', 'rewrap.runtime', $1::uuid)
		RETURNING secret_slot_id::text`, userID).Scan(&slotID); err != nil {
		t.Fatal(err)
	}
	purpose, err := credentialpurpose.RuntimeMaterial(slotID, 1)
	if err != nil {
		t.Fatal(err)
	}
	envelope := rewrapTestEnvelope(t, keyring, purpose, "runtime")
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials
			(secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, created_by)
		VALUES ($1::uuid, 1, 'rewrap.runtime', $2, $3, $4, $5::uuid)`,
		slotID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, userID); err != nil {
		envelope.Wipe()
		t.Fatal(err)
	}
	envelope.Wipe()

	var accountID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts
			(user_id, provider, server_url, origin_revision_id, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', $2, $3::uuid, 'rewrap-subject', 'rewrap-login')
		RETURNING connector_account_id::text`, userID, canonicalOrigin, originRevisionID).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	purpose, err = credentialpurpose.NextcloudConnector(accountID)
	if err != nil {
		t.Fatal(err)
	}
	envelope = rewrapTestEnvelope(t, keyring, purpose, "connector")
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.connector_credentials
			(connector_account_id, secret_kind, key_id, nonce, ciphertext)
		VALUES ($1::uuid, 'app_password', $2, $3, $4)`, accountID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err != nil {
		envelope.Wipe()
		t.Fatal(err)
	}
	envelope.Wipe()

	var flowID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&flowID); err != nil {
		t.Fatal(err)
	}
	purpose, err = credentialpurpose.NextcloudFlow(flowID)
	if err != nil {
		t.Fatal(err)
	}
	envelope = rewrapTestEnvelope(t, keyring, purpose, "flow")
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_login_flows
			(flow_id, browser_secret_hash, expected_server_url, origin_revision_id, login_url, poll_url, key_id, nonce, poll_token_ciphertext, expires_at)
		VALUES ($1::uuid, repeat('a', 64), $2, $3::uuid, $2 || '/login', $2 || '/poll', $4, $5, $6, clock_timestamp() + interval '1 hour')`,
		flowID, canonicalOrigin, originRevisionID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err != nil {
		envelope.Wipe()
		t.Fatal(err)
	}
	envelope.Wipe()

	var cleanupID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&cleanupID); err != nil {
		t.Fatal(err)
	}
	purpose, err = credentialpurpose.NextcloudCleanup(cleanupID)
	if err != nil {
		t.Fatal(err)
	}
	envelope = rewrapTestEnvelope(t, keyring, purpose, "cleanup")
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_credential_cleanups
			(cleanup_id, server_url, origin_revision_id, login_name, secret_hash, reason, key_id, nonce, ciphertext)
		VALUES ($1::uuid, $2, $3::uuid, 'rewrap-cleanup', repeat('b', 64), 'rewrap.test', $4, $5, $6)`,
		cleanupID, canonicalOrigin, originRevisionID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err != nil {
		envelope.Wipe()
		t.Fatal(err)
	}
	envelope.Wipe()
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit rewrap source fixture transaction: %v", err)
	}
}

func rewrapTestEnvelope(t *testing.T, keyring *identity.CredentialKeyring, purpose, plaintext string) identity.CredentialEnvelope {
	t.Helper()
	envelope, err := keyring.Seal(purpose, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func assertAllRewrapSourceEnvelopes(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyID string) {
	t.Helper()
	for name, query := range map[string]string{
		"runtime":   `SELECT count(*) FROM carlina.runtime_secret_materials WHERE key_id <> $1 OR envelope_version <> 2`,
		"connector": `SELECT count(*) FROM carlina.connector_credentials WHERE state = 'active' AND (key_id <> $1 OR envelope_version <> 2)`,
		"flow":      `SELECT count(*) FROM carlina.nextcloud_login_flows WHERE state = 'pending' AND (key_id <> $1 OR envelope_version <> 2)`,
		"origin_validation": `SELECT count(*) FROM carlina.nextcloud_origin_validation_attempts
			WHERE state = 'pending' AND (key_id <> $1 OR envelope_version <> 2)`,
		"cleanup": `SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE state = 'pending' AND (key_id <> $1 OR envelope_version <> 2)`,
		"attestation": `SELECT count(*) FROM carlina.credential_key_attestations
			WHERE key_generation = 1 AND (key_id <> $1 OR envelope_version <> 2)`,
	} {
		var mismatches int
		if err := pool.QueryRow(ctx, query, keyID).Scan(&mismatches); err != nil {
			t.Fatal(err)
		}
		if mismatches != 0 {
			t.Fatalf("%s rewrap mismatch count = %d", name, mismatches)
		}
	}
}

func assertRuntimeMaterialStillSource(t *testing.T, ctx context.Context, pool *pgxpool.Pool, keyID string) {
	t.Helper()
	var gotKeyID string
	var version int64
	if err := pool.QueryRow(ctx, `
		SELECT key_id, envelope_version FROM carlina.runtime_secret_materials
		ORDER BY secret_slot_id, material_version LIMIT 1`).Scan(&gotKeyID, &version); err != nil {
		t.Fatal(err)
	}
	if gotKeyID != keyID || version != 1 {
		t.Fatalf("runtime source after rollback = (%q, %d), want source version 1", gotKeyID, version)
	}
}

func assertRewrapProgressRedacted(t *testing.T, document []byte, oldKeyID, newKeyID string) {
	t.Helper()
	for _, forbidden := range []string{oldKeyID, newKeyID, "nonce", "ciphertext", "job_id"} {
		if string(document) != "" && containsString(string(document), forbidden) {
			t.Fatalf("rewrap document disclosed %q: %s", forbidden, document)
		}
	}
}

func containsString(value, substring string) bool {
	for index := 0; index+len(substring) <= len(value); index++ {
		if value[index:index+len(substring)] == substring {
			return true
		}
	}
	return false
}

func waitForRewrapLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, table string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid()
					AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'
			)`, table).Scan(&blocked)
		if err != nil {
			t.Fatalf("inspect rewrap lock: %v", err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("rewrap did not block on %s", table)
}

func rewrapTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func rewrapTestKeyring(t *testing.T, activeID string, previousIDs []string) *identity.CredentialKeyring {
	t.Helper()
	active, err := identity.NewCredentialCipher(activeID, rewrapTestKeyBytes(activeID))
	if err != nil {
		t.Fatal(err)
	}
	previous := make([]*identity.CredentialCipher, 0, len(previousIDs))
	for _, keyID := range previousIDs {
		cipher, err := identity.NewCredentialCipher(keyID, rewrapTestKeyBytes(keyID))
		if err != nil {
			t.Fatal(err)
		}
		previous = append(previous, cipher)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous...)
	if err != nil {
		t.Fatal(err)
	}
	return keyring
}

func rewrapTestKeyBytes(keyID string) []byte {
	sum := sha256.Sum256([]byte(keyID))
	return append([]byte(nil), sum[:]...)
}
