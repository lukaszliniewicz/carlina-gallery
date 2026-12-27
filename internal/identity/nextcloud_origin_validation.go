package identity

// This file owns only local persistence for a temporary staged-origin
// validation attempt.  The future coordinator performs Login Flow v2, OCS and
// DAV outside these transactions and supplies only bounded opaque outcomes.

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

const (
	originValidationAttemptTTL = 20 * time.Minute
	// CandidateGate permits at most two minutes per HTTP request. A poll can
	// be followed by the three sequential VerifyAccount requests and then a
	// bounded cleanup DELETE. Keep the claim alive across that complete
	// candidate operation window, with a small local-write margin, so an
	// expired lease can never admit a second poll while the first still owns
	// the remote credential.
	originValidationCandidateRequestTimeout = 2 * time.Minute
	originValidationCleanupTimeout          = 30 * time.Second
	// The margin covers bounded cleanup-journal retries and final local state
	// writes in addition to the remote request window.
	originValidationLocalWriteMargin = 90 * time.Second
	originValidationClaimTTL         = 4*originValidationCandidateRequestTimeout + originValidationCleanupTimeout + originValidationLocalWriteMargin
	originValidationMaxPolls         = 500
	originValidationMaxPollBytes     = 4096
)

type OriginValidationAttemptState string

const (
	OriginValidationStarting           OriginValidationAttemptState = "starting"
	OriginValidationPending            OriginValidationAttemptState = "pending"
	OriginValidationReadySucceeded     OriginValidationAttemptState = "ready_succeeded"
	OriginValidationReadyFailed        OriginValidationAttemptState = "ready_failed"
	OriginValidationPublishedSucceeded OriginValidationAttemptState = "published_succeeded"
	OriginValidationPublishedFailed    OriginValidationAttemptState = "published_failed"
	OriginValidationCancelled          OriginValidationAttemptState = "cancelled"
	OriginValidationExpired            OriginValidationAttemptState = "expired"
	OriginValidationAbandoned          OriginValidationAttemptState = "abandoned"
)

// OriginValidationAttempt is a redacted local projection.  It contains no
// remote URL, poll token, app password, identity, capability or remote error.
type OriginValidationAttempt struct {
	ID          string
	Candidate   nextcloudorigin.CandidateFence
	State       OriginValidationAttemptState
	ExpiresAt   time.Time
	Replayed    bool
	RequestID   string
	ProofDigest string

	actorUserID    string
	actorSessionID string
}

type OriginValidationAttemptReservation struct {
	Attempt       OriginValidationAttempt
	BrowserSecret string
}

// OriginValidationPollEnvelope is accepted only after a remote Login Flow v2
// start. It is encrypted as one compact v1 document; no poll component is
// independently persisted or logged.
type OriginValidationPollEnvelope struct {
	PollURL   string
	PollToken []byte
}

type AcquiredOriginValidationPoll struct {
	AttemptID string
	ClaimID   string
	PollURL   string
	PollToken []byte
	ExpiresAt time.Time
}

type OriginValidationCleanupInput struct {
	LoginName   string
	AppPassword []byte
}

type originValidationEnvelope struct {
	SchemaVersion int    `json:"schema_version"`
	PollURL       string `json:"poll_url"`
	PollToken     []byte `json:"poll_token"`
}

func (repository *Repository) ReserveNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence) (OriginValidationAttemptReservation, error) {
	reservation, err := database.Retry(ctx, func() (OriginValidationAttemptReservation, error) {
		return repository.reserveNextcloudOriginValidationAttemptOnce(ctx, actor, candidate)
	})
	// The PostgreSQL cause stays inside this package.
	if errors.Is(err, ErrConflict) {
		err = ErrConflict
	}
	return reservation, err
}

func (repository *Repository) reserveNextcloudOriginValidationAttemptOnce(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence) (OriginValidationAttemptReservation, error) {
	if repository == nil || repository.pool == nil || ctx == nil || !validOriginValidationActor(actor) || !validOriginValidationCandidate(candidate) {
		return OriginValidationAttemptReservation{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := nextcloudorigin.RevalidateCandidate(ctx, transaction, candidate); err != nil {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	if err := authorizeOriginValidationAdministrator(ctx, transaction, actor.UserID, actor.SessionID, repository.now().UTC(), true); err != nil {
		return OriginValidationAttemptReservation{}, err
	}
	var existing OriginValidationAttempt
	err = transaction.QueryRow(ctx, originValidationAttemptSelect+` WHERE actor_user_id=$1::uuid AND actor_session_id=$2::uuid AND request_id=$3`, actor.UserID, actor.SessionID, actor.RequestID).Scan(originValidationAttemptScan(&existing)...)
	if err == nil {
		if existing.Candidate != candidate {
			return OriginValidationAttemptReservation{}, ErrConflict
		}
		existing.Replayed = true
		if err := transaction.Commit(ctx); err != nil {
			return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
		}
		return OriginValidationAttemptReservation{Attempt: existing}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return OriginValidationAttemptReservation{}, ErrConflict
	}
	var outstanding bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.nextcloud_origin_validation_attempts WHERE origin_revision_id=$1::uuid AND lifecycle_revision_id=$2::uuid AND state IN ('starting','pending'))`, candidate.OriginRevisionID, candidate.LifecycleRevisionID).Scan(&outstanding); err != nil || outstanding {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	var attemptID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&attemptID); err != nil {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	browserSecret, browserHash, err := newOpaqueSecret()
	if err != nil {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	now := repository.now().UTC()
	expires := now.Add(originValidationAttemptTTL)
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_validation_attempts(
			attempt_id,origin_id,origin_revision_id,definition_digest,canonical_origin,network_policy,
			authority_generation,authority_generation_id,authority_digest,lifecycle_revision_id,lifecycle_generation,
			lifecycle_state,lifecycle_validation_state,lifecycle_validation_id,lifecycle_validation_fact_state,actor_user_id,actor_session_id,
			request_id,browser_secret_hash,state,created_at,expires_at)
		VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9,$10::uuid,$11,$12,$13,NULLIF($14,0),CASE WHEN $14=0 THEN NULL ELSE 'failed' END,$15::uuid,$16::uuid,$17,$18,'starting',$19,$20)`,
		attemptID, candidate.OriginID, candidate.OriginRevisionID, candidate.DefinitionDigest, candidate.CanonicalOrigin, candidate.NetworkPolicy,
		candidate.AuthorityGeneration, candidate.AuthorityGenerationID, candidate.AuthorityDigest, candidate.LifecycleRevisionID, candidate.LifecycleGeneration,
		candidate.State, candidate.ValidationState, candidate.ValidationID, actor.UserID, actor.SessionID, actor.RequestID, browserHash, now, expires); err != nil {
		return OriginValidationAttemptReservation{}, ErrConflict
	}
	if err := insertAudit(ctx, transaction, actor.UserID, actor.SessionID, "nextcloud.origin_validation_attempt_reserved", "nextcloud_origin_validation_attempt", attemptID, "success", actor.RequestID, map[string]any{"state": "starting"}); err != nil {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return OriginValidationAttemptReservation{}, fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return OriginValidationAttemptReservation{Attempt: OriginValidationAttempt{ID: attemptID, Candidate: candidate, State: OriginValidationStarting, ExpiresAt: expires, RequestID: actor.RequestID}, BrowserSecret: browserSecret}, nil
}

// FindNextcloudOriginValidationAttemptByRequest returns a historical attempt
// before candidate resolution. This is what makes a repeated Start request
// closed and non-reissuing even after a successful publication made the staged
// candidate ineligible for transport.
func (repository *Repository) FindNextcloudOriginValidationAttemptByRequest(ctx context.Context, actor nextcloudorigin.Actor) (OriginValidationAttempt, bool, error) {
	if repository == nil || repository.pool == nil || ctx == nil || !validOriginValidationActor(actor) {
		return OriginValidationAttempt{}, false, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return OriginValidationAttempt{}, false, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var attempt OriginValidationAttempt
	err = transaction.QueryRow(ctx, originValidationAttemptSelect+` WHERE actor_user_id=$1::uuid AND actor_session_id=$2::uuid AND request_id=$3`, actor.UserID, actor.SessionID, actor.RequestID).Scan(originValidationAttemptScan(&attempt)...)
	if errors.Is(err, pgx.ErrNoRows) {
		if err = authorizeOriginValidationAdministrator(ctx, transaction, actor.UserID, actor.SessionID, repository.now().UTC(), false); err != nil {
			return OriginValidationAttempt{}, false, err
		}
		if err = transaction.Commit(ctx); err != nil {
			return OriginValidationAttempt{}, false, ErrConflict
		}
		return OriginValidationAttempt{}, false, nil
	}
	if err != nil || !validOriginValidationCandidate(attempt.Candidate) {
		return OriginValidationAttempt{}, false, ErrConflict
	}
	if err = authorizeOriginValidationAdministrator(ctx, transaction, actor.UserID, actor.SessionID, repository.now().UTC(), false); err != nil {
		return OriginValidationAttempt{}, false, err
	}
	if err = transaction.Commit(ctx); err != nil {
		return OriginValidationAttempt{}, false, ErrConflict
	}
	attempt.Replayed = true
	return attempt, true, nil
}

func (repository *Repository) ReadNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, attemptID string) (OriginValidationAttempt, error) {
	if repository == nil || repository.pool == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) {
		return OriginValidationAttempt{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return OriginValidationAttempt{}, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var attempt OriginValidationAttempt
	err = transaction.QueryRow(ctx, originValidationAttemptSelect+` WHERE attempt_id=$1::uuid AND actor_user_id=$2::uuid AND actor_session_id=$3::uuid`, attemptID, actor.UserID, actor.SessionID).Scan(originValidationAttemptScan(&attempt)...)
	if err != nil || !validOriginValidationCandidate(attempt.Candidate) {
		return OriginValidationAttempt{}, ErrConflict
	}
	if err = authorizeOriginValidationAdministrator(ctx, transaction, actor.UserID, actor.SessionID, repository.now().UTC(), false); err != nil {
		return OriginValidationAttempt{}, err
	}
	if err = transaction.Commit(ctx); err != nil {
		return OriginValidationAttempt{}, ErrConflict
	}
	return attempt, nil
}

func (repository *Repository) AttachNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID string, envelope OriginValidationPollEnvelope) error {
	if repository == nil || repository.pool == nil || repository.credentialKeys == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) || !validOriginValidationCandidate(candidate) || !validOriginValidationEnvelope(envelope, candidate.CanonicalOrigin) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return err
	}
	if err := nextcloudorigin.RevalidateCandidate(ctx, transaction, candidate); err != nil {
		return ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil || attempt.Candidate != candidate || attempt.State != OriginValidationStarting || !attempt.belongsTo(actor) {
		return ErrConflict
	}
	if err := repository.authorizeStoredOriginValidationAttempt(ctx, transaction, attempt); err != nil {
		return err
	}
	document, err := json.Marshal(originValidationEnvelope{SchemaVersion: 1, PollURL: envelope.PollURL, PollToken: envelope.PollToken})
	if err != nil {
		return ErrInvalidInput
	}
	defer wipeSecretBytes(document)
	sealed, err := repository.credentialKeys.Seal(mustOriginValidationPurpose(attemptID), document)
	if err != nil {
		return ErrConflict
	}
	defer sealed.Wipe()
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET state='pending',key_id=$1,nonce=$2,ciphertext=$3,attached_at=clock_timestamp() WHERE attempt_id=$4::uuid AND state='starting'`, sealed.KeyID, sealed.Nonce, sealed.Ciphertext, attemptID)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) AcquireNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID, browserSecret string) (AcquiredOriginValidationPoll, error) {
	if repository == nil || repository.pool == nil || repository.credentialKeys == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) || !validOpaqueSecret(browserSecret) || !validOriginValidationCandidate(candidate) {
		return AcquiredOriginValidationPoll{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return AcquiredOriginValidationPoll{}, err
	}
	if err := nextcloudorigin.RevalidateCandidate(ctx, transaction, candidate); err != nil {
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil || attempt.Candidate != candidate || attempt.State != OriginValidationPending || !attempt.belongsTo(actor) {
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	var storedBrowserHash string
	if err := transaction.QueryRow(ctx, `SELECT browser_secret_hash FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, attemptID).Scan(&storedBrowserHash); err != nil || subtle.ConstantTimeCompare([]byte(storedBrowserHash), []byte(hashSecret(browserSecret))) != 1 {
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	if err := repository.authorizeStoredOriginValidationAttempt(ctx, transaction, attempt); err != nil {
		return AcquiredOriginValidationPoll{}, err
	}
	if !attempt.ExpiresAt.After(repository.now().UTC()) {
		return AcquiredOriginValidationPoll{}, ErrFlowExpired
	}
	var keyID string
	var nonce, ciphertext []byte
	if err := transaction.QueryRow(ctx, `SELECT key_id,nonce,ciphertext FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, attemptID).Scan(&keyID, &nonce, &ciphertext); err != nil {
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	defer wipeSecretBytes(nonce)
	defer wipeSecretBytes(ciphertext)
	plain, err := repository.credentialKeys.Open(mustOriginValidationPurpose(attemptID), keyID, nonce, ciphertext)
	if err != nil {
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	defer wipeSecretBytes(plain)
	var stored originValidationEnvelope
	if err := json.Unmarshal(plain, &stored); err != nil || stored.SchemaVersion != 1 || !validOriginValidationEnvelope(OriginValidationPollEnvelope{PollURL: stored.PollURL, PollToken: stored.PollToken}, candidate.CanonicalOrigin) {
		wipeSecretBytes(stored.PollToken)
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	claimID, err := allocateUUID(ctx, transaction)
	if err != nil {
		wipeSecretBytes(stored.PollToken)
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	now := repository.now().UTC()
	claimedUntil := now.Add(originValidationClaimTTL)
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET poll_claim_id=$1::uuid,poll_claimed_at=$2,poll_claim_expires_at=$3,last_poll_claim_id=$1::uuid,poll_attempt_count=poll_attempt_count+1 WHERE attempt_id=$4::uuid AND state='pending' AND poll_attempt_count<$5 AND (poll_claim_id IS NULL OR poll_claim_expires_at <= $2)`, claimID, now, claimedUntil, attemptID, originValidationMaxPolls)
	if err != nil || result.RowsAffected() != 1 {
		wipeSecretBytes(stored.PollToken)
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	if err := transaction.Commit(ctx); err != nil {
		wipeSecretBytes(stored.PollToken)
		return AcquiredOriginValidationPoll{}, ErrConflict
	}
	return AcquiredOriginValidationPoll{AttemptID: attemptID, ClaimID: claimID, PollURL: stored.PollURL, PollToken: stored.PollToken, ExpiresAt: attempt.ExpiresAt}, nil
}

func (repository *Repository) ReleaseNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID, claimID string) error {
	if repository == nil || repository.pool == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) || !uuidPattern.MatchString(claimID) || !validOriginValidationCandidate(candidate) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = nextcloudorigin.RevalidateCandidate(ctx, transaction, candidate); err != nil {
		return ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil || attempt.Candidate != candidate || !attempt.belongsTo(actor) {
		return ErrConflict
	}
	if err = repository.authorizeStoredOriginValidationAttempt(ctx, transaction, attempt); err != nil {
		return err
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET poll_claim_id=NULL,poll_claimed_at=NULL,poll_claim_expires_at=NULL WHERE attempt_id=$1::uuid AND state='pending' AND poll_claim_id=$2::uuid`, attemptID, claimID)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

// PersistNextcloudOriginValidationCleanup records an app-password deletion
// obligation before a remote outcome can be published. It intentionally uses
// the frozen attempt pin rather than current candidate authority: cleanup must
// remain possible even if an administrator pauses the candidate meanwhile.
func (repository *Repository) PersistNextcloudOriginValidationCleanup(ctx context.Context, actor nextcloudorigin.Actor, attemptID, claimID string, input OriginValidationCleanupInput) (string, error) {
	if repository == nil || repository.pool == nil || repository.credentialKeys == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) || !uuidPattern.MatchString(claimID) || strings.TrimSpace(input.LoginName) != input.LoginName || len(input.LoginName) < 1 || len(input.LoginName) > 512 || !utf8.ValidString(input.LoginName) || strings.ContainsAny(input.LoginName, "\x00\r\n") || len(input.AppPassword) < 16 || len(input.AppPassword) > 4096 || !utf8.Valid(input.AppPassword) {
		return "", ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return "", err
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil {
		return "", ErrConflict
	}
	if !attempt.belongsTo(actor) || (attempt.State != OriginValidationPending && attempt.State != OriginValidationCancelled && attempt.State != OriginValidationExpired && attempt.State != OriginValidationAbandoned) {
		return "", ErrConflict
	}
	var claimMatches bool
	if err = transaction.QueryRow(ctx, `SELECT last_poll_claim_id=$2::uuid FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, attemptID, claimID).Scan(&claimMatches); err != nil || !claimMatches {
		return "", ErrConflict
	}
	var stored, storedRevision, storedLogin, storedHash, storedClaimID, storedScope, storedOrigin, storedReason, storedState string
	err = transaction.QueryRow(ctx, `SELECT cleanup_id::text,origin_revision_id::text,login_name,secret_hash,
		COALESCE(cleanup_claim_id::text,''),cleanup_scope,server_url,reason,state
		FROM carlina.nextcloud_credential_cleanups WHERE origin_validation_attempt_id=$1::uuid FOR UPDATE`, attemptID).
		Scan(&stored, &storedRevision, &storedLogin, &storedHash, &storedClaimID, &storedScope, &storedOrigin, &storedReason, &storedState)
	if err == nil {
		if storedScope != NextcloudCleanupScopeOriginValidation || storedRevision != attempt.Candidate.OriginRevisionID ||
			storedOrigin != attempt.Candidate.CanonicalOrigin || storedReason != validationCleanupReason ||
			(storedState != "pending" && storedState != "deleted") || (storedClaimID != "" && storedClaimID != claimID) ||
			storedLogin != input.LoginName || subtle.ConstantTimeCompare([]byte(storedHash), []byte(hashSecretBytes(input.AppPassword))) != 1 {
			return "", ErrConflict
		}
		if err = transaction.Commit(ctx); err != nil {
			return "", ErrConflict
		}
		return stored, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	}
	cleanupID, err := allocateUUID(ctx, transaction)
	if err != nil {
		return "", ErrConflict
	}
	sealed, err := repository.credentialKeys.Seal(nextcloudCleanupPurpose(cleanupID), input.AppPassword)
	if err != nil {
		return "", ErrConflict
	}
	defer sealed.Wipe()
	_, err = transaction.Exec(ctx, `WITH claim_clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO carlina.nextcloud_credential_cleanups(
			cleanup_id,origin_revision_id,server_url,login_name,secret_hash,reason,key_id,nonce,ciphertext,envelope_version,
			cleanup_scope,origin_validation_attempt_id,cleanup_claim_id,cleanup_claimed_at,cleanup_claim_expires_at)
		SELECT $1::uuid,$2::uuid,$3,$4,$5,'origin_validation.cleanup',$6,$7,$8,1,'origin_validation',$9::uuid,
			$10::uuid,claim_clock.now,claim_clock.now+interval '8 minutes'
		FROM claim_clock
		ON CONFLICT(origin_validation_attempt_id) WHERE origin_validation_attempt_id IS NOT NULL DO NOTHING`,
		cleanupID, attempt.Candidate.OriginRevisionID, attempt.Candidate.CanonicalOrigin, input.LoginName,
		hashSecretBytes(input.AppPassword), sealed.KeyID, sealed.Nonce, sealed.Ciphertext, attemptID, claimID)
	if err != nil {
		return "", ErrConflict
	}
	if err = transaction.QueryRow(ctx, `SELECT cleanup_id::text,origin_revision_id::text,login_name,secret_hash,
		COALESCE(cleanup_claim_id::text,''),cleanup_scope,server_url,reason,state
		FROM carlina.nextcloud_credential_cleanups WHERE origin_validation_attempt_id=$1::uuid FOR UPDATE`, attemptID).
		Scan(&stored, &storedRevision, &storedLogin, &storedHash, &storedClaimID, &storedScope, &storedOrigin, &storedReason, &storedState); err != nil {
		return "", ErrConflict
	}
	if storedScope != NextcloudCleanupScopeOriginValidation || storedRevision != attempt.Candidate.OriginRevisionID ||
		storedOrigin != attempt.Candidate.CanonicalOrigin || storedReason != validationCleanupReason ||
		(storedState != "pending" && storedState != "deleted") || (storedClaimID != "" && storedClaimID != claimID) ||
		storedLogin != input.LoginName || subtle.ConstantTimeCompare([]byte(storedHash), []byte(hashSecretBytes(input.AppPassword))) != 1 {
		return "", ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return "", ErrConflict
	}
	return stored, nil
}

func (repository *Repository) FinishNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID, claimID string, succeeded bool, proofDigest string) error {
	if repository == nil || repository.pool == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) || !uuidPattern.MatchString(claimID) || !validOriginValidationCandidate(candidate) || (succeeded && !digestText(proofDigest)) || (!succeeded && proofDigest != "") {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return err
	}
	if err = nextcloudorigin.RevalidateCandidate(ctx, transaction, candidate); err != nil {
		return ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil || attempt.Candidate != candidate || attempt.State != OriginValidationPending || !attempt.belongsTo(actor) {
		return ErrConflict
	}
	if err = repository.authorizeStoredOriginValidationAttempt(ctx, transaction, attempt); err != nil {
		return err
	}
	if succeeded {
		var cleanupExists bool
		if err = transaction.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM carlina.nextcloud_credential_cleanups
			WHERE origin_validation_attempt_id=$1::uuid AND cleanup_scope='origin_validation'
			  AND state='deleted' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL
			  AND cleanup_claim_id IS NULL AND cleanup_claimed_at IS NULL AND cleanup_claim_expires_at IS NULL
		)`, attemptID).Scan(&cleanupExists); err != nil || !cleanupExists {
			return ErrConflict
		}
	}
	state := "ready_failed"
	if succeeded {
		state = "ready_succeeded"
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET state=$1,key_id=NULL,nonce=NULL,ciphertext=NULL,envelope_version=envelope_version+1,poll_claim_id=NULL,poll_claimed_at=NULL,poll_claim_expires_at=NULL,outcome_proof_digest=NULLIF($2,''),finished_at=clock_timestamp() WHERE attempt_id=$3::uuid AND state='pending' AND poll_claim_id=$4::uuid`, state, proofDigest, attemptID, claimID)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) RecordNextcloudOriginValidationPublication(ctx context.Context, actor nextcloudorigin.Actor, attemptID string, succeeded bool) error {
	if repository == nil || repository.pool == nil || ctx == nil || !validOriginValidationActor(actor) || !uuidPattern.MatchString(attemptID) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil || !attempt.belongsTo(actor) {
		return ErrConflict
	}
	ready, published, outcome := "ready_failed", "published_failed", "failed"
	if succeeded {
		ready, published, outcome = "ready_succeeded", "published_succeeded", "succeeded"
	}
	var commandID string
	err = transaction.QueryRow(ctx, `
		SELECT command.command_id::text
		FROM carlina.nextcloud_origin_commands AS command
		JOIN carlina.nextcloud_origin_command_results AS result ON result.command_id=command.command_id
		JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle ON lifecycle.lifecycle_revision_id=result.target_lifecycle_revision_id
		WHERE command.actor_user_id=$1::uuid AND command.actor_session_id=$2::uuid AND command.request_id=$3
		  AND command.command='validate' AND command.target_origin_revision_id=$4::uuid
		  AND command.expected_authority_generation=$5 AND command.expected_authority_generation_id=$6::uuid
		  AND command.expected_authority_digest=$7 AND command.previous_lifecycle_generation=$8
		  AND command.previous_lifecycle_state='staged' AND command.validation_outcome=$9
		  AND command.validation_proof_digest IS NOT DISTINCT FROM NULLIF($10,'')
		  AND lifecycle.origin_revision_id=$4::uuid AND lifecycle.predecessor_lifecycle_revision_id=$11::uuid
		  AND lifecycle.state='staged'`, actor.UserID, actor.SessionID, actor.RequestID,
		attempt.Candidate.OriginRevisionID, attempt.Candidate.AuthorityGeneration, attempt.Candidate.AuthorityGenerationID,
		attempt.Candidate.AuthorityDigest, attempt.Candidate.LifecycleGeneration, outcome, attempt.ProofDigest,
		attempt.Candidate.LifecycleRevisionID).Scan(&commandID)
	if err != nil {
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET state=$1,published_at=clock_timestamp(),publication_command_id=$2::uuid WHERE attempt_id=$3::uuid AND state=$4`, published, commandID, attemptID, ready)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) CancelNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID, browserSecret string) error {
	if !validOpaqueSecret(browserSecret) {
		return ErrInvalidInput
	}
	return repository.terminalizeOriginValidationAttempt(ctx, actor, candidate, attemptID, "cancelled", true, browserSecret)
}
func (repository *Repository) ExpireNextcloudOriginValidationAttempt(ctx context.Context, attemptID string) error {
	return repository.terminalizeOriginValidationAttempt(ctx, nextcloudorigin.Actor{}, nextcloudorigin.CandidateFence{}, attemptID, "expired", false, "")
}

// ExpireNextcloudOriginValidationAttempts clears bounded due flow material in
// one local transaction. In-flight poll rows are skipped and picked up by a
// later pass; expiry never publishes a failed validation fact.
func (repository *Repository) ExpireNextcloudOriginValidationAttempts(ctx context.Context, limit int) (int, error) {
	if repository == nil || repository.pool == nil || repository.credentialKeys == nil || ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return 0, err
	}
	result, err := transaction.Exec(ctx, `
		WITH due AS (
			SELECT attempt_id
			FROM carlina.nextcloud_origin_validation_attempts
				WHERE state IN ('starting','pending')
				  AND expires_at<=clock_timestamp()
				  AND (poll_claim_id IS NULL OR poll_claim_expires_at<=clock_timestamp())
			ORDER BY expires_at,attempt_id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE carlina.nextcloud_origin_validation_attempts AS attempt
		SET state='expired',key_id=NULL,nonce=NULL,ciphertext=NULL,
		    envelope_version=CASE WHEN attempt.key_id IS NULL THEN attempt.envelope_version ELSE attempt.envelope_version+1 END,
		    poll_claim_id=NULL,poll_claimed_at=NULL,poll_claim_expires_at=NULL,terminalized_at=clock_timestamp()
		FROM due WHERE attempt.attempt_id=due.attempt_id`, limit)
	if err != nil {
		return 0, ErrConflict
	}
	count := int(result.RowsAffected())
	if err = transaction.Commit(ctx); err != nil {
		return 0, ErrConflict
	}
	return count, nil
}

// AbandonNextcloudOriginValidationAttempt closes a flow which cannot safely be
// attached or published. It stores no remote failure and creates no validation
// fact, including when the candidate itself has drifted after remote Start.
func (repository *Repository) AbandonNextcloudOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID string) error {
	return repository.terminalizeOriginValidationAttempt(ctx, actor, candidate, attemptID, "abandoned", true, "")
}

func (repository *Repository) terminalizeOriginValidationAttempt(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID, state string, requireActor bool, browserSecret string) error {
	if repository == nil || repository.pool == nil || ctx == nil || !uuidPattern.MatchString(attemptID) || (requireActor && (!validOriginValidationActor(actor) || !validOriginValidationCandidate(candidate))) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if repository.credentialKeys != nil {
		if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
			return err
		}
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil {
		return ErrConflict
	}
	terminalizable := attempt.State == OriginValidationStarting || attempt.State == OriginValidationPending
	if state == "abandoned" {
		terminalizable = terminalizable || attempt.State == OriginValidationReadySucceeded || attempt.State == OriginValidationReadyFailed
	}
	if !terminalizable {
		return ErrConflict
	}
	if requireActor {
		if attempt.Candidate != candidate || !attempt.belongsTo(actor) {
			return ErrConflict
		}
		if err = repository.authorizeStoredOriginValidationAttempt(ctx, transaction, attempt); err != nil {
			return err
		}
		if browserSecret != "" {
			var storedHash string
			if err = transaction.QueryRow(ctx, `SELECT browser_secret_hash FROM carlina.nextcloud_origin_validation_attempts WHERE attempt_id=$1::uuid`, attemptID).Scan(&storedHash); err != nil || subtle.ConstantTimeCompare([]byte(storedHash), []byte(hashSecret(browserSecret))) != 1 {
				return ErrConflict
			}
		}
	}
	if state == "expired" && attempt.ExpiresAt.After(repository.now().UTC()) {
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_origin_validation_attempts SET state=$1,key_id=NULL,nonce=NULL,ciphertext=NULL,envelope_version=CASE WHEN key_id IS NULL THEN envelope_version ELSE envelope_version+1 END,poll_claim_id=NULL,poll_claimed_at=NULL,poll_claim_expires_at=NULL,outcome_proof_digest=NULL,finished_at=NULL,published_at=NULL,publication_command_id=NULL,terminalized_at=clock_timestamp() WHERE attempt_id=$2::uuid AND state IN ('starting','pending','ready_succeeded','ready_failed')`, state, attemptID)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

const originValidationAttemptSelect = `SELECT attempt_id::text,origin_id::text,origin_revision_id::text,definition_digest,canonical_origin,network_policy,authority_generation,authority_generation_id::text,authority_digest,lifecycle_revision_id::text,lifecycle_generation,lifecycle_state,lifecycle_validation_state,COALESCE(lifecycle_validation_id,0),state,expires_at,actor_user_id::text,actor_session_id::text,request_id,COALESCE(outcome_proof_digest,'') FROM carlina.nextcloud_origin_validation_attempts`

func originValidationAttemptScan(attempt *OriginValidationAttempt) []any {
	return []any{
		&attempt.ID, &attempt.Candidate.OriginID, &attempt.Candidate.OriginRevisionID, &attempt.Candidate.DefinitionDigest,
		&attempt.Candidate.CanonicalOrigin, &attempt.Candidate.NetworkPolicy, &attempt.Candidate.AuthorityGeneration,
		&attempt.Candidate.AuthorityGenerationID, &attempt.Candidate.AuthorityDigest, &attempt.Candidate.LifecycleRevisionID,
		&attempt.Candidate.LifecycleGeneration, &attempt.Candidate.State, &attempt.Candidate.ValidationState,
		&attempt.Candidate.ValidationID, &attempt.State, &attempt.ExpiresAt, &attempt.actorUserID, &attempt.actorSessionID,
		&attempt.RequestID, &attempt.ProofDigest,
	}
}

func (repository *Repository) lockOriginValidationAttempt(ctx context.Context, transaction pgx.Tx, attemptID string) (OriginValidationAttempt, error) {
	var attempt OriginValidationAttempt
	err := transaction.QueryRow(ctx, originValidationAttemptSelect+` WHERE attempt_id=$1::uuid FOR UPDATE`, attemptID).Scan(originValidationAttemptScan(&attempt)...)
	if err != nil || !validOriginValidationCandidate(attempt.Candidate) {
		return OriginValidationAttempt{}, ErrConflict
	}
	return attempt, nil
}

func (repository *Repository) authorizeStoredOriginValidationAttempt(ctx context.Context, transaction pgx.Tx, attempt OriginValidationAttempt) error {
	return authorizeOriginValidationAdministrator(ctx, transaction, attempt.actorUserID, attempt.actorSessionID, repository.now().UTC(), true)
}

func (attempt OriginValidationAttempt) belongsTo(actor nextcloudorigin.Actor) bool {
	return attempt.actorUserID == actor.UserID && attempt.actorSessionID == actor.SessionID
}

func validOriginValidationActor(actor nextcloudorigin.Actor) bool {
	return uuidPattern.MatchString(actor.UserID) && uuidPattern.MatchString(actor.SessionID) && actor.RequestID == strings.TrimSpace(actor.RequestID) && len(actor.RequestID) >= 1 && len(actor.RequestID) <= 128 && strings.IndexFunc(actor.RequestID, unicode.IsControl) < 0
}

func validOriginValidationCandidate(candidate nextcloudorigin.CandidateFence) bool {
	fence := candidate.Fence
	if !uuidPattern.MatchString(fence.OriginID) || !uuidPattern.MatchString(fence.OriginRevisionID) || !uuidPattern.MatchString(fence.LifecycleRevisionID) || !uuidPattern.MatchString(fence.AuthorityGenerationID) || fence.LifecycleGeneration < 1 || fence.AuthorityGeneration < 1 || !digestText(fence.AuthorityDigest) || !digestText(fence.DefinitionDigest) || !nextcloudorigin.ValidCanonicalOrigin(fence.CanonicalOrigin) || fence.State != nextcloudorigin.LifecycleStaged || (fence.NetworkPolicy != nextcloudorigin.NetworkPublic && fence.NetworkPolicy != nextcloudorigin.NetworkPrivateLAN) {
		return false
	}
	digest, err := nextcloudorigin.DefinitionDigest(fence.CanonicalOrigin, fence.NetworkPolicy)
	if err != nil || digest != fence.DefinitionDigest {
		return false
	}
	return (fence.ValidationState == nextcloudorigin.ValidationUnvalidated && candidate.ValidationID == 0) || (fence.ValidationState == nextcloudorigin.ValidationFailed && candidate.ValidationID > 0)
}

func digestText(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func validOriginValidationEnvelope(envelope OriginValidationPollEnvelope, canonicalOrigin string) bool {
	if len(envelope.PollURL) < 8 || len(envelope.PollURL) > originValidationMaxPollBytes || len(envelope.PollToken) < 32 || len(envelope.PollToken) > originValidationMaxPollBytes || !utf8.Valid(envelope.PollToken) {
		return false
	}
	parsed, err := url.Parse(envelope.PollURL)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Scheme != "https" || parsed.Host == "" {
		return false
	}
	normalized, err := nextcloudorigin.NormalizeCanonicalOrigin(parsed.Scheme + "://" + parsed.Host)
	return err == nil && normalized == canonicalOrigin
}

func mustOriginValidationPurpose(attemptID string) string {
	purpose, err := credentialpurpose.NextcloudOriginValidationFlow(attemptID)
	if err != nil {
		return ""
	}
	return purpose
}

func allocateUUID(ctx context.Context, transaction pgx.Tx) (string, error) {
	var id string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

func authorizeOriginValidationAdministrator(ctx context.Context, transaction pgx.Tx, userID, sessionID string, now time.Time, lock bool) error {
	var valid bool
	query := `SELECT true FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>$3 AND s.absolute_expires_at>$3 AND u.state='active' AND u.system_role='admin' LIMIT 1`
	if lock {
		query += ` FOR SHARE OF s,u`
	}
	err := transaction.QueryRow(ctx, query, sessionID, userID, now).Scan(&valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if database.IsTransactionConflict(err) {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	if err != nil {
		return ErrConflict
	}
	if !valid {
		return ErrUnauthenticated
	}
	return nil
}
