//go:build integration

package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestNextcloudOriginValidationAttemptLifecyclePostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	var userID, firstSessionID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES('origin.validation.admin','Origin validation admin','admin') RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('a',64),repeat('b',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID).Scan(&firstSessionID); err != nil {
		t.Fatal(err)
	}
	originRepository := nextcloudorigin.NewRepository(pool)
	firstActor := nextcloudorigin.Actor{UserID: userID, SessionID: firstSessionID, RequestID: "origin-validation-cancel"}
	status, err := originRepository.AdministratorStatus(ctx, firstActor)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := originRepository.Stage(ctx, firstActor, status.Authority, nextcloudorigin.StageInput{CanonicalOrigin: "https://validation.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic})
	if err != nil {
		t.Fatal(err)
	}
	var revisionID string
	for _, origin := range staged.Origins {
		if origin.CanonicalOrigin == "https://validation.example.test" {
			revisionID = origin.OriginRevisionID
			break
		}
	}
	if revisionID == "" {
		t.Fatal("staged origin revision was not returned")
	}
	candidate, err := nextcloudorigin.ResolveCandidate(ctx, pool, revisionID)
	if err != nil {
		t.Fatal(err)
	}

	cipher, err := NewCredentialCipher("origin-validation-test", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.installation SET credential_active_key_id=$1,credential_key_generation=1 WHERE singleton`, cipher.KeyID()); err != nil {
		t.Fatal(err)
	}
	hasher, err := NewArgon2idHasher(Argon2Parameters{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewWithOptions(pool, hasher, SessionPolicy{IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute, PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute}, RepositoryOptions{CredentialKeyring: keyring})
	if err != nil {
		t.Fatal(err)
	}

	reservation, err := repository.ReserveNextcloudOriginValidationAttempt(ctx, firstActor, candidate)
	if err != nil || reservation.BrowserSecret == "" || reservation.Attempt.Replayed {
		t.Fatalf("reserve = %+v, %v", reservation, err)
	}
	replayed, err := repository.ReserveNextcloudOriginValidationAttempt(ctx, firstActor, candidate)
	if err != nil || !replayed.Attempt.Replayed || replayed.BrowserSecret != "" || replayed.Attempt.ID != reservation.Attempt.ID {
		t.Fatalf("reserve replay = %+v, %v", replayed, err)
	}
	pollToken := []byte(strings.Repeat("p", 32))
	if err = repository.AttachNextcloudOriginValidationAttempt(ctx, firstActor, candidate, reservation.Attempt.ID, OriginValidationPollEnvelope{PollURL: "https://validation.example.test/login/v2/poll", PollToken: pollToken}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.AcquireNextcloudOriginValidationAttempt(ctx, firstActor, candidate, reservation.Attempt.ID, "wrong-secret"); !errors.Is(err, ErrInvalidInput) && !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong browser secret acquire = %v", err)
	}
	acquired, err := repository.AcquireNextcloudOriginValidationAttempt(ctx, firstActor, candidate, reservation.Attempt.ID, reservation.BrowserSecret)
	if err != nil || acquired.ClaimID == "" || string(acquired.PollToken) != string(pollToken) {
		t.Fatalf("acquire = %+v, %v", acquired, err)
	}
	wipeSecretBytes(acquired.PollToken)
	if err = repository.CancelNextcloudOriginValidationAttempt(ctx, firstActor, candidate, reservation.Attempt.ID, reservation.BrowserSecret); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='origin_validation_test' WHERE session_id=$1::uuid`, firstSessionID); err != nil {
		t.Fatal(err)
	}
	cleanupID, err := repository.PersistNextcloudOriginValidationCleanup(ctx, firstActor, reservation.Attempt.ID, acquired.ClaimID, OriginValidationCleanupInput{LoginName: "validation-admin", AppPassword: []byte("temporary-origin-app-password")})
	if err != nil {
		t.Fatalf("persist cleanup after cancellation/session revocation: %v", err)
	}
	cleanupClaim, resolveErr := repository.ResolveNextcloudOriginValidationCleanup(ctx, reservation.Attempt.ID, cleanupID, acquired.ClaimID)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	wipeSecretBytes(cleanupClaim.AppPassword)
	if err = repository.CompleteNextcloudOriginValidationCleanup(ctx, cleanupClaim.Authority, cleanupClaim.ClaimID); err != nil {
		t.Fatal(err)
	}
	var cancelledState string
	var cancelledEnvelopeCleared bool
	if err = pool.QueryRow(ctx, `SELECT state,key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, reservation.Attempt.ID).Scan(&cancelledState, &cancelledEnvelopeCleared); err != nil || cancelledState != "cancelled" || !cancelledEnvelopeCleared {
		t.Fatalf("cancelled attempt = %q cleared=%t err=%v", cancelledState, cancelledEnvelopeCleared, err)
	}

	var secondSessionID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('c',64),repeat('d',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID).Scan(&secondSessionID); err != nil {
		t.Fatal(err)
	}
	secondActor := nextcloudorigin.Actor{UserID: userID, SessionID: secondSessionID, RequestID: "origin-validation-success"}
	second, err := repository.ReserveNextcloudOriginValidationAttempt(ctx, secondActor, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err = repository.AttachNextcloudOriginValidationAttempt(ctx, secondActor, candidate, second.Attempt.ID, OriginValidationPollEnvelope{PollURL: "https://validation.example.test/login/v2/poll", PollToken: pollToken}); err != nil {
		t.Fatal(err)
	}
	secondPoll, err := repository.AcquireNextcloudOriginValidationAttempt(ctx, secondActor, candidate, second.Attempt.ID, second.BrowserSecret)
	if err != nil {
		t.Fatal(err)
	}
	wipeSecretBytes(secondPoll.PollToken)
	secondCleanupID, err := repository.PersistNextcloudOriginValidationCleanup(ctx, secondActor, second.Attempt.ID, secondPoll.ClaimID, OriginValidationCleanupInput{LoginName: "validation-admin", AppPassword: []byte("second-temporary-app-password")})
	if err != nil {
		t.Fatal(err)
	}
	secondCleanupClaim, resolveErr := repository.ResolveNextcloudOriginValidationCleanup(ctx, second.Attempt.ID, secondCleanupID, secondPoll.ClaimID)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	wipeSecretBytes(secondCleanupClaim.AppPassword)
	if err = repository.CompleteNextcloudOriginValidationCleanup(ctx, secondCleanupClaim.Authority, secondCleanupClaim.ClaimID); err != nil {
		t.Fatal(err)
	}
	proof := strings.Repeat("f", 64)
	if err = repository.FinishNextcloudOriginValidationAttempt(ctx, secondActor, candidate, second.Attempt.ID, secondPoll.ClaimID, true, proof); err != nil {
		t.Fatal(err)
	}
	var expirySessionID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('e',64),repeat('f',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID).Scan(&expirySessionID); err != nil {
		t.Fatal(err)
	}
	expiryActor := nextcloudorigin.Actor{UserID: userID, SessionID: expirySessionID, RequestID: "origin-validation-expiry"}
	repository.now = func() time.Time { return time.Now().UTC().Add(-30 * time.Minute) }
	expiring, err := repository.ReserveNextcloudOriginValidationAttempt(ctx, expiryActor, candidate)
	repository.now = time.Now
	if err != nil {
		t.Fatal(err)
	}
	if expired, expireErr := repository.ExpireNextcloudOriginValidationAttempts(ctx, 100); expireErr != nil || expired != 1 {
		t.Fatalf("expire due attempts = %d, %v", expired, expireErr)
	}
	var expiredState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, expiring.Attempt.ID).Scan(&expiredState); err != nil || expiredState != "expired" {
		t.Fatalf("expired attempt state = %q, %v", expiredState, err)
	}
	claimNow := time.Now().UTC()
	repository.now = func() time.Time { return claimNow.Add(-21 * time.Minute) }
	claimedExpiryActor := nextcloudorigin.Actor{UserID: userID, SessionID: expirySessionID, RequestID: "origin-validation-expiry-claim"}
	claimedExpiry, err := repository.ReserveNextcloudOriginValidationAttempt(ctx, claimedExpiryActor, candidate)
	if err != nil {
		t.Fatal(err)
	}
	repository.now = func() time.Time { return claimNow.Add(-2 * time.Minute) }
	if err = repository.AttachNextcloudOriginValidationAttempt(ctx, claimedExpiryActor, candidate, claimedExpiry.Attempt.ID, OriginValidationPollEnvelope{PollURL: "https://validation.example.test/login/v2/poll", PollToken: pollToken}); err != nil {
		t.Fatal(err)
	}
	claimedExpiryPoll, err := repository.AcquireNextcloudOriginValidationAttempt(ctx, claimedExpiryActor, candidate, claimedExpiry.Attempt.ID, claimedExpiry.BrowserSecret)
	repository.now = time.Now
	if err != nil {
		t.Fatal(err)
	}
	wipeSecretBytes(claimedExpiryPoll.PollToken)
	if expired, expireErr := repository.ExpireNextcloudOriginValidationAttempts(ctx, 100); expireErr != nil || expired != 0 {
		t.Fatalf("expiry sweep with active claim = %d, %v", expired, expireErr)
	}
	var claimedState string
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, claimedExpiry.Attempt.ID).Scan(&claimedState); err != nil || claimedState != "pending" {
		t.Fatalf("claimed due attempt state = %q, %v", claimedState, err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET poll_claim_expires_at=clock_timestamp()-interval '1 second' WHERE attempt_id=$1::uuid`, claimedExpiry.Attempt.ID); err != nil {
		t.Fatal(err)
	}
	if expired, expireErr := repository.ExpireNextcloudOriginValidationAttempts(ctx, 100); expireErr != nil || expired != 1 {
		t.Fatalf("expiry sweep after claim expiry = %d, %v", expired, expireErr)
	}
	if _, err = originRepository.PublishValidation(ctx, secondActor, nextcloudorigin.ExpectedAuthority{Generation: candidate.AuthorityGeneration, GenerationID: candidate.AuthorityGenerationID, Digest: candidate.AuthorityDigest}, nextcloudorigin.ValidationInput{OriginRevisionID: candidate.OriginRevisionID, ExpectedLifecycleGeneration: candidate.LifecycleGeneration, ExpectedLifecycleState: nextcloudorigin.LifecycleStaged, Outcome: nextcloudorigin.ValidationSucceeded, ProofDigest: proof}); err != nil {
		t.Fatal(err)
	}
	if err = repository.RecordNextcloudOriginValidationPublication(ctx, secondActor, second.Attempt.ID, true); err != nil {
		t.Fatal(err)
	}
	finalAttempt, err := repository.ReadNextcloudOriginValidationAttempt(ctx, secondActor, second.Attempt.ID)
	if err != nil || finalAttempt.State != OriginValidationPublishedSucceeded || finalAttempt.ProofDigest != proof {
		t.Fatalf("published attempt = %+v, %v", finalAttempt, err)
	}
	found, ok, err := repository.FindNextcloudOriginValidationAttemptByRequest(ctx, secondActor)
	if err != nil || !ok || !found.Replayed || found.ID != second.Attempt.ID {
		t.Fatalf("historical request replay = %+v found=%t err=%v", found, ok, err)
	}
	var publicationLinked, retainedSecrets int
	if err = pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid AND publication_command_id IS NOT NULL AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL),(SELECT count(*) FROM carlina.nextcloud_credential_cleanups WHERE origin_validation_attempt_id IN ($1::uuid,$2::uuid) AND state='pending')`, second.Attempt.ID, reservation.Attempt.ID).Scan(&publicationLinked, &retainedSecrets); err != nil || publicationLinked != 1 || retainedSecrets != 0 {
		t.Fatalf("publication/cleanup closure = %d/%d err=%v", publicationLinked, retainedSecrets, err)
	}
}
