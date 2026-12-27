//go:build integration

package nextcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport/sessionpolicy"
)

type validationCleanupObservation struct {
	DirectClaimBlocked             bool   `json:"direct_claim_blocked"`
	ReplayPreservedLease           bool   `json:"replay_preserved_lease"`
	PartialClaimsRejected          int    `json:"partial_claims_rejected"`
	TargetRewriteRejected          bool   `json:"target_rewrite_rejected"`
	SubstitutedSecretRejected      bool   `json:"substituted_secret_rejected"`
	ConcurrentClaimWinners         int    `json:"concurrent_claim_winners"`
	StaleOwnerRejected             bool   `json:"stale_owner_rejected"`
	ReplacementStaged              bool   `json:"replacement_staged"`
	OldCandidatePaused             bool   `json:"old_candidate_paused"`
	SessionRevoked                 bool   `json:"session_revoked"`
	ActiveGateRejectedStagedOrigin bool   `json:"active_gate_rejected_staged_origin"`
	RemoteFailureAttemptCount      int    `json:"remote_failure_attempt_count"`
	CiphertextRetainedAfterFailure bool   `json:"ciphertext_retained_after_failure"`
	FinalCleanupState              string `json:"final_cleanup_state"`
	FinalAttemptState              string `json:"final_attempt_state"`
	FinalCandidateState            string `json:"final_candidate_state"`
	FinalEnvelopeCleared           bool   `json:"final_envelope_cleared"`
	FinalClaimCleared              bool   `json:"final_claim_cleared"`
	ConnectorCount                 int    `json:"connector_count"`
	RemoteDeleteCalls              int    `json:"remote_delete_calls"`
}

func TestStagedOriginCredentialCleanupRetryPostgreSQL(t *testing.T) {
	ctx, pool := openStagedCleanupFixture(t)
	observation := validationCleanupObservation{}
	defer func() {
		encoded, err := json.Marshal(observation)
		if err == nil {
			fmt.Printf("staged_cleanup_retry_observation=%s\n", encoded)
		}
	}()

	keyMaterial := []byte("0123456789abcdef0123456789abcdef")
	cipher, err := identity.NewCredentialCipher("cleanup-test-key", keyMaterial)
	if err != nil {
		t.Fatal("prepare synthetic cleanup key")
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal("prepare synthetic cleanup keyring")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.installation SET credential_active_key_id=$1,credential_key_generation=1 WHERE singleton`, cipher.KeyID()); err != nil {
		t.Fatal("activate synthetic cleanup key")
	}
	identityRepository, err := identity.NewWithOptions(pool, cleanupTestPasswordHasher{}, sessionpolicy.Default(),
		identity.RepositoryOptions{CredentialKeyring: keyring})
	if err != nil {
		t.Fatal("prepare identity repository")
	}

	var userID, sessionID string
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role)
		VALUES('cleanup.integration.admin','Cleanup integration admin','admin') RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal("create synthetic administrator")
	}
	if err = pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		VALUES($1::uuid,repeat('a',64),repeat('b',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours')
		RETURNING session_id::text`, userID).Scan(&sessionID); err != nil {
		t.Fatal("create synthetic administrator session")
	}
	actor := nextcloudorigin.Actor{UserID: userID, SessionID: sessionID, RequestID: "cleanup-stage-original"}
	originRepository := nextcloudorigin.NewRepository(pool)
	initialStatus, err := originRepository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal("read synthetic origin authority")
	}
	staged, err := originRepository.Stage(ctx, actor, initialStatus.Authority,
		nextcloudorigin.StageInput{CanonicalOrigin: "https://staged-cleanup.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic})
	if err != nil || len(staged.Origins) != 1 {
		t.Fatal("stage synthetic candidate")
	}
	candidate, err := nextcloudorigin.ResolveCandidate(ctx, pool, staged.Origins[0].OriginRevisionID)
	if err != nil {
		t.Fatal("resolve synthetic candidate")
	}

	originGate, err := NewOriginGate(pool, 5*time.Second, "")
	if err != nil {
		t.Fatal("prepare real origin gate")
	}
	if _, err = originGate.BindPinned(ctx, candidate.OriginRevisionID); err == nil {
		t.Fatal("normal source/login origin gate accepted a staged candidate")
	}
	observation.ActiveGateRejectedStagedOrigin = true

	reservation, err := identityRepository.ReserveNextcloudOriginValidationAttempt(ctx, actor, candidate)
	if err != nil || reservation.BrowserSecret == "" {
		t.Fatal("reserve synthetic validation attempt")
	}
	pollToken := []byte("synthetic-poll-token-with-more-than-32-bytes")
	defer clearBytes(pollToken)
	if err = identityRepository.AttachNextcloudOriginValidationAttempt(ctx, actor, candidate, reservation.Attempt.ID,
		identity.OriginValidationPollEnvelope{PollURL: candidate.CanonicalOrigin + "/login/v2/poll", PollToken: pollToken}); err != nil {
		t.Fatal("attach synthetic validation poll")
	}
	poll, err := identityRepository.AcquireNextcloudOriginValidationAttempt(ctx, actor, candidate, reservation.Attempt.ID, reservation.BrowserSecret)
	if err != nil {
		t.Fatal("acquire synthetic validation poll")
	}
	defer clearBytes(poll.PollToken)
	if err = identityRepository.CancelNextcloudOriginValidationAttempt(ctx, actor, candidate, reservation.Attempt.ID, reservation.BrowserSecret); err != nil {
		t.Fatal("cancel synthetic validation attempt")
	}
	appPassword := []byte("synthetic-temporary-validation-password")
	cleanupID, err := identityRepository.PersistNextcloudOriginValidationCleanup(ctx, actor, reservation.Attempt.ID, poll.ClaimID,
		identity.OriginValidationCleanupInput{LoginName: "synthetic-admin", AppPassword: appPassword})
	clearBytes(appPassword)
	if err != nil {
		t.Fatal("persist synthetic cleanup obligation")
	}

	var directClaimID string
	var directClaimedAt, directExpiresAt time.Time
	if err = pool.QueryRow(ctx, `SELECT cleanup_claim_id::text,cleanup_claimed_at,cleanup_claim_expires_at
		FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id=$1::uuid`, cleanupID).Scan(&directClaimID, &directClaimedAt, &directExpiresAt); err != nil {
		t.Fatal("read direct cleanup lease")
	}
	if directClaimID != poll.ClaimID || directExpiresAt.Sub(directClaimedAt) <= 7*time.Minute || directExpiresAt.Sub(directClaimedAt) > 8*time.Minute {
		t.Fatal("direct cleanup lease is not bound to the poll claim")
	}
	appPassword = []byte("synthetic-temporary-validation-password")
	replayedCleanupID, err := identityRepository.PersistNextcloudOriginValidationCleanup(ctx, actor, reservation.Attempt.ID, poll.ClaimID,
		identity.OriginValidationCleanupInput{LoginName: "synthetic-admin", AppPassword: appPassword})
	clearBytes(appPassword)
	if err != nil || replayedCleanupID != cleanupID {
		t.Fatal("replay the durable cleanup obligation")
	}
	var replayClaimID string
	var replayClaimedAt, replayExpiresAt time.Time
	if err = pool.QueryRow(ctx, `SELECT cleanup_claim_id::text,cleanup_claimed_at,cleanup_claim_expires_at
		FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id=$1::uuid`, cleanupID).Scan(&replayClaimID, &replayClaimedAt, &replayExpiresAt); err != nil {
		t.Fatal("read replayed cleanup lease")
	}
	observation.ReplayPreservedLease = replayClaimID == directClaimID && replayClaimedAt.Equal(directClaimedAt) && replayExpiresAt.Equal(directExpiresAt)
	if !observation.ReplayPreservedLease {
		t.Fatal("cleanup replay refreshed or changed its owner lease")
	}

	for _, assignment := range []string{
		"cleanup_claim_id=NULL",
		"cleanup_claimed_at=NULL",
		"cleanup_claim_expires_at=NULL",
	} {
		assertPartialCleanupClaimRejected(t, ctx, pool, cleanupID, assignment)
		observation.PartialClaimsRejected++
	}
	if observation.PartialClaimsRejected != 3 {
		t.Fatal("partial cleanup claim shape was accepted")
	}
	if err = rejectAuthorityRewrite(ctx, pool, cleanupID); err != nil {
		t.Fatal("cleanup authority rewrite was accepted")
	}
	observation.TargetRewriteRejected = true

	pending, err := identityRepository.LoadPendingNextcloudCredentialCleanups(ctx, 100)
	if err != nil || len(pending) != 0 {
		clearPendingTestCleanups(pending)
		t.Fatal("background loader exposed a live direct cleanup claim")
	}
	claim, err := identityRepository.AcquireNextcloudOriginValidationCleanup(ctx, reservation.Attempt.ID, cleanupID)
	if !errors.Is(err, identity.ErrConflict) {
		clearBytes(claim.AppPassword)
		t.Fatal("background acquired a live direct cleanup claim")
	}
	observation.DirectClaimBlocked = true
	if err = expireCleanupClaim(ctx, pool, cleanupID); err != nil {
		t.Fatal("expire test-owned direct cleanup claim")
	}

	originalEnvelope, err := readCleanupEnvelope(ctx, pool, cleanupID)
	if err != nil {
		t.Fatal("read synthetic cleanup envelope")
	}
	defer clearBytes(originalEnvelope.nonce)
	defer clearBytes(originalEnvelope.ciphertext)
	if err = tamperCleanupEnvelope(ctx, pool, keyring, cleanupID); err != nil {
		t.Fatal("prepare synthetic substituted cleanup ciphertext")
	}
	pending, err = identityRepository.LoadPendingNextcloudCredentialCleanups(ctx, 100)
	if !errors.Is(err, identity.ErrConflict) || pending != nil {
		clearPendingTestCleanups(pending)
		t.Fatal("cleanup loader disclosed substituted plaintext")
	}
	observation.SubstitutedSecretRejected = true
	if err = restoreCleanupEnvelope(ctx, pool, cleanupID, originalEnvelope); err != nil {
		t.Fatal("restore synthetic cleanup ciphertext")
	}

	actor.RequestID = "cleanup-stage-replacement"
	currentStatus, err := originRepository.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal("read authority before replacement stage")
	}
	replacement, err := originRepository.Stage(ctx, actor, currentStatus.Authority,
		nextcloudorigin.StageInput{CanonicalOrigin: "https://replacement-cleanup.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic})
	if err != nil || len(replacement.Origins) != 2 {
		t.Fatal("stage replacement candidate")
	}
	observation.ReplacementStaged = true
	actor.RequestID = "cleanup-pause-original"
	_, err = originRepository.Pause(ctx, actor, replacement.Authority, nextcloudorigin.LifecycleInput{
		OriginRevisionID: candidate.OriginRevisionID, ExpectedLifecycleGeneration: candidate.LifecycleGeneration,
		ExpectedLifecycleState: nextcloudorigin.LifecycleStaged,
	})
	if err != nil {
		t.Fatal("pause original candidate after journaling")
	}
	observation.OldCandidatePaused = true
	if err = identityRepository.RevokeSession(ctx, identity.Session{ID: sessionID, User: identity.User{ID: userID}}, "user_logout", "cleanup-revoke-session"); err != nil {
		t.Fatal("revoke synthetic administrator session")
	}
	observation.SessionRevoked = true

	winner, secondErr := competeForValidationCleanup(t, ctx, identityRepository, reservation.Attempt.ID, cleanupID)
	if !errors.Is(secondErr, identity.ErrConflict) {
		clearBytes(winner.AppPassword)
		t.Fatal("competing background cleanup claims did not have one winner")
	}
	observation.ConcurrentClaimWinners = 1
	staleAuthority, staleClaimID := winner.Authority, winner.ClaimID
	clearBytes(winner.AppPassword)
	if err = expireCleanupClaim(ctx, pool, cleanupID); err != nil {
		t.Fatal("expire abandoned background claim")
	}
	successor, err := identityRepository.AcquireNextcloudOriginValidationCleanup(ctx, reservation.Attempt.ID, cleanupID)
	if err != nil {
		t.Fatal("acquire successor cleanup claim")
	}
	var successorClaimedAt, successorExpiresAt time.Time
	if err = pool.QueryRow(ctx, `SELECT cleanup_claimed_at,cleanup_claim_expires_at
		FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id=$1::uuid`, cleanupID).
		Scan(&successorClaimedAt, &successorExpiresAt); err != nil || successor.ExpiresAt.Sub(successorClaimedAt) != successorExpiresAt.Sub(successorClaimedAt) ||
		successorExpiresAt.Sub(successorClaimedAt) <= 44*time.Second || successorExpiresAt.Sub(successorClaimedAt) > 45*time.Second {
		clearBytes(successor.AppPassword)
		t.Fatal("background claim lease is not the fixed 45-second DB lease")
	}
	clearBytes(successor.AppPassword)
	staleRejected := errors.Is(identityRepository.RevalidateNextcloudOriginValidationCleanup(ctx, staleAuthority, staleClaimID), identity.ErrConflict)
	staleRejected = staleRejected && errors.Is(identityRepository.RecordNextcloudOriginValidationCleanupFailure(ctx, staleAuthority, staleClaimID, "remote_delete_failed"), identity.ErrConflict)
	staleRejected = staleRejected && errors.Is(identityRepository.CompleteNextcloudOriginValidationCleanup(ctx, staleAuthority, staleClaimID), identity.ErrConflict)
	observation.StaleOwnerRejected = staleRejected
	if !staleRejected {
		t.Fatal("stale cleanup owner altered a successor claim")
	}
	if err = expireCleanupClaim(ctx, pool, cleanupID); err != nil {
		t.Fatal("expire successor cleanup claim")
	}

	var remoteDeleteCalls int
	failedGate := newTestValidationCleanupGate(t, identityRepository, func() (int, string) {
		remoteDeleteCalls++
		return http.StatusServiceUnavailable, `{"ocs":{"meta":{"status":"failure","statuscode":503},"data":{}}}`
	})
	coordinator, err := NewCoordinator(identityRepository, originGate, failedGate,
		slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal("prepare background cleanup coordinator")
	}
	loaded, failures, err := coordinator.cleanupPending(ctx, 100)
	if err != nil || loaded != 1 || failures != 1 {
		t.Fatal("record bounded remote cleanup failure")
	}
	var failureAttemptCount int
	var ciphertextRetained bool
	var backoffActive bool
	if err = pool.QueryRow(ctx, `SELECT attempt_count,key_id IS NOT NULL AND nonce IS NOT NULL AND ciphertext IS NOT NULL,
		next_attempt_at>clock_timestamp() FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id=$1::uuid`, cleanupID).
		Scan(&failureAttemptCount, &ciphertextRetained, &backoffActive); err != nil {
		t.Fatal("read remote failure state")
	}
	observation.RemoteFailureAttemptCount = failureAttemptCount
	observation.CiphertextRetainedAfterFailure = ciphertextRetained
	if failureAttemptCount != 1 || !ciphertextRetained || !backoffActive {
		t.Fatal("remote failure did not preserve the retry obligation and backoff")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups SET next_attempt_at=clock_timestamp()
		WHERE cleanup_id=$1::uuid AND state='pending' AND cleanup_claim_id IS NULL`, cleanupID); err != nil {
		t.Fatal("make synthetic retry due")
	}
	completionGate := newTestValidationCleanupGate(t, identityRepository, func() (int, string) {
		remoteDeleteCalls++
		return http.StatusOK, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{}}}`
	})
	coordinator, err = NewCoordinator(identityRepository, originGate, completionGate,
		slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal("prepare successful cleanup coordinator")
	}
	loaded, failures, err = coordinator.cleanupPending(ctx, 100)
	if err != nil || loaded != 1 || failures != 0 {
		t.Fatal("complete staged credential cleanup")
	}
	observation.RemoteDeleteCalls = remoteDeleteCalls
	if err = identityRepository.CompleteNextcloudOriginValidationCleanup(ctx, staleAuthority, staleClaimID); err != nil {
		t.Fatal("terminal cleanup completion was not idempotent")
	}
	deleted, err := identityRepository.NextcloudOriginValidationCleanupDeleted(ctx, staleAuthority)
	if err != nil || !deleted {
		t.Fatal("confirm exact deleted cleanup obligation")
	}
	var envelopeCleared, claimCleared, sessionRevoked bool
	if err = pool.QueryRow(ctx, `SELECT state,attempt_count,
		key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL,
		cleanup_claim_id IS NULL AND cleanup_claimed_at IS NULL AND cleanup_claim_expires_at IS NULL
		FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id=$1::uuid`, cleanupID).
		Scan(&observation.FinalCleanupState, &observation.RemoteFailureAttemptCount, &envelopeCleared, &claimCleared); err != nil {
		t.Fatal("read terminal cleanup state")
	}
	observation.FinalEnvelopeCleared = envelopeCleared
	observation.FinalClaimCleared = claimCleared
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, reservation.Attempt.ID).
		Scan(&observation.FinalAttemptState); err != nil {
		t.Fatal("read terminal validation attempt state")
	}
	if err = pool.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_origin_lifecycle_revisions
		WHERE origin_revision_id=$1::uuid ORDER BY lifecycle_generation DESC LIMIT 1`, candidate.OriginRevisionID).
		Scan(&observation.FinalCandidateState); err != nil {
		t.Fatal("read original candidate lifecycle state")
	}
	if err = pool.QueryRow(ctx, `SELECT revoked_at IS NOT NULL FROM carlina.sessions WHERE session_id=$1::uuid`, sessionID).
		Scan(&sessionRevoked); err != nil {
		t.Fatal("read synthetic session revocation")
	}
	observation.SessionRevoked = observation.SessionRevoked && sessionRevoked
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.connector_accounts`).Scan(&observation.ConnectorCount); err != nil {
		t.Fatal("read connector count")
	}
	if observation.FinalCleanupState != "deleted" || observation.FinalAttemptState != "cancelled" ||
		observation.FinalCandidateState != string(nextcloudorigin.LifecyclePaused) || !observation.FinalEnvelopeCleared ||
		!observation.FinalClaimCleared || !observation.SessionRevoked || observation.ConnectorCount != 0 || observation.RemoteDeleteCalls != 2 {
		t.Fatal("staged cleanup retry final authority did not match the required state")
	}
}

func openStagedCleanupFixture(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal("parse staged cleanup database URL")
	}
	config.MaxConns = 4
	config.MinConns = 0
	config.ConnConfig.ConnectTimeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("create isolated staged cleanup pool")
	}
	t.Cleanup(pool.Close)
	if err = pool.Ping(ctx); err != nil {
		t.Fatal("connect to isolated staged cleanup fixture")
	}
	return ctx, pool
}

type cleanupTestPasswordHasher struct{}

func (cleanupTestPasswordHasher) Hash([]byte) (string, error)         { return "synthetic-test-hash", nil }
func (cleanupTestPasswordHasher) Verify([]byte, string) (bool, error) { return false, nil }

type cleanupRoundTripper func(*http.Request) (*http.Response, error)

func (roundTripper cleanupRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}

func newTestValidationCleanupGate(t *testing.T, store validationCleanupStore, next func() (int, string)) *ValidationCleanupGate {
	t.Helper()
	gate, err := newValidationCleanupGate(store, 5*time.Second, validationCleanupGateOptions{
		makeClient: func(candidate nextcloudorigin.CandidateFence, timeout time.Duration, options boundClientOptions) (*Client, error) {
			baseURL, parseErr := url.Parse(candidate.CanonicalOrigin)
			if parseErr != nil {
				return nil, ErrOriginUnavailable
			}
			transport := cleanupRoundTripper(func(request *http.Request) (*http.Response, error) {
				if options.Preflight == nil || options.Preflight(request.Context()) != nil {
					return nil, ErrOriginUnavailable
				}
				if request.Method != http.MethodDelete || request.URL.Path != "/ocs/v2.php/core/apppassword" {
					return nil, ErrOriginUnavailable
				}
				status, body := next()
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
			})
			return &Client{baseURL: baseURL, userAgent: defaultUserAgent, httpClient: &http.Client{Timeout: timeout,
				Transport: preflightRoundTripper{next: transport, preflight: options.Preflight}}}, nil
		},
	})
	if err != nil {
		t.Fatal("prepare deterministic cleanup transport")
	}
	return gate
}

func assertPartialCleanupClaimRejected(t *testing.T, ctx context.Context, pool *pgxpool.Pool, cleanupID, assignment string) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal("begin partial claim guard transaction")
	}
	_, err = transaction.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups SET `+assignment+` WHERE cleanup_id=$1::uuid`, cleanupID)
	_ = transaction.Rollback(ctx)
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) || databaseError.Code != "23514" || databaseError.ConstraintName != "nextcloud_credential_cleanups_claim_shape" {
		t.Fatal("partial cleanup claim tuple was accepted")
	}
}

func rejectAuthorityRewrite(ctx context.Context, pool *pgxpool.Pool, cleanupID string) error {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	_, err = transaction.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups SET server_url='https://rewritten.example.test' WHERE cleanup_id=$1::uuid`, cleanupID)
	_ = transaction.Rollback(ctx)
	var databaseError *pgconn.PgError
	if !errors.As(err, &databaseError) || databaseError.Code != "55000" || databaseError.Message != "Nextcloud credential cleanup authority is immutable" {
		return errors.New("immutable cleanup authority was rewritten")
	}
	return nil
}

type cleanupEnvelopeSnapshot struct {
	keyID      string
	nonce      []byte
	ciphertext []byte
}

func readCleanupEnvelope(ctx context.Context, pool *pgxpool.Pool, cleanupID string) (cleanupEnvelopeSnapshot, error) {
	var envelope cleanupEnvelopeSnapshot
	err := pool.QueryRow(ctx, `SELECT key_id,nonce,ciphertext FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id=$1::uuid`, cleanupID).
		Scan(&envelope.keyID, &envelope.nonce, &envelope.ciphertext)
	return envelope, err
}

func tamperCleanupEnvelope(ctx context.Context, pool *pgxpool.Pool, keyring *identity.CredentialKeyring, cleanupID string) error {
	purpose, err := credentialpurpose.NextcloudCleanup(cleanupID)
	if err != nil {
		return err
	}
	substituted := []byte("synthetic-substituted-password")
	defer clearBytes(substituted)
	envelope, err := keyring.Seal(purpose, substituted)
	if err != nil {
		return err
	}
	defer envelope.Wipe()
	_, err = pool.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups
		SET key_id=$2,nonce=$3,ciphertext=$4,envelope_version=envelope_version+1 WHERE cleanup_id=$1::uuid`,
		cleanupID, envelope.KeyID, envelope.Nonce, envelope.Ciphertext)
	return err
}

func restoreCleanupEnvelope(ctx context.Context, pool *pgxpool.Pool, cleanupID string, envelope cleanupEnvelopeSnapshot) error {
	_, err := pool.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups
		SET key_id=$2,nonce=$3,ciphertext=$4,envelope_version=envelope_version+1 WHERE cleanup_id=$1::uuid`,
		cleanupID, envelope.keyID, envelope.nonce, envelope.ciphertext)
	return err
}

func expireCleanupClaim(ctx context.Context, pool *pgxpool.Pool, cleanupID string) error {
	_, err := pool.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups
		SET cleanup_claimed_at=clock_timestamp()-interval '60 seconds',
		    cleanup_claim_expires_at=clock_timestamp()-interval '30 seconds'
		WHERE cleanup_id=$1::uuid AND cleanup_claim_id IS NOT NULL`, cleanupID)
	return err
}

func competeForValidationCleanup(t *testing.T, ctx context.Context, store *identity.Repository, attemptID, cleanupID string) (identity.ValidationCleanupClaim, error) {
	t.Helper()
	type result struct {
		claim identity.ValidationCleanupClaim
		err   error
	}
	results := make(chan result, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			claim, err := store.AcquireNextcloudOriginValidationCleanup(ctx, attemptID, cleanupID)
			results <- result{claim: claim, err: err}
		}()
	}
	wait.Wait()
	close(results)
	var winner identity.ValidationCleanupClaim
	var winnerCount int
	var loserErr error
	for item := range results {
		if item.err == nil {
			winner = item.claim
			winnerCount++
		} else {
			loserErr = item.err
		}
	}
	if winnerCount != 1 {
		clearBytes(winner.AppPassword)
		t.Fatal("competing cleanup claims did not have exactly one winner")
	}
	return winner, loserErr
}

func clearPendingTestCleanups(cleanups []identity.PendingNextcloudCredentialCleanup) {
	for index := range cleanups {
		clearBytes(cleanups[index].AppPassword)
	}
}
