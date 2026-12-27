package identity

import (
	"context"
	"crypto/subtle"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

const (
	NextcloudCleanupScopeConnector        = "connector"
	NextcloudCleanupScopeOriginValidation = "origin_validation"
	validationCleanupClaimTTL             = 45 * time.Second
	validationCleanupPersistClaimTTL      = 8 * time.Minute
	validationCleanupReason               = "origin_validation.cleanup"
)

// ValidationCleanupAuthority is the immutable local tuple that authorizes
// deletion of one temporary validation credential. It intentionally carries
// no session or current-candidate authority.
type ValidationCleanupAuthority struct {
	CleanupID  string                         `json:"-"`
	AttemptID  string                         `json:"-"`
	LoginName  string                         `json:"-"`
	SecretHash string                         `json:"-"`
	Candidate  nextcloudorigin.CandidateFence `json:"-"`
}

// ValidationCleanupClaim owns the pending encrypted obligation for a bounded
// interval. AppPassword is owned by the receiver and must be wiped after use.
type ValidationCleanupClaim struct {
	Authority   ValidationCleanupAuthority `json:"-"`
	ClaimID     string                     `json:"-"`
	ExpiresAt   time.Time                  `json:"-"`
	AppPassword []byte                     `json:"-"`
}

func (ValidationCleanupAuthority) String() string { return "ValidationCleanupAuthority(redacted)" }

func (ValidationCleanupAuthority) GoString() string {
	return "identity.ValidationCleanupAuthority(redacted)"
}

func (ValidationCleanupClaim) String() string { return "ValidationCleanupClaim(redacted)" }

func (ValidationCleanupClaim) GoString() string { return "identity.ValidationCleanupClaim(redacted)" }

type validationCleanupRow struct {
	cleanupID    string
	originID     string
	serverURL    string
	loginName    string
	secretHash   string
	reason       string
	scope        string
	attemptID    string
	state        string
	envelope     int64
	keyID        pgtype.Text
	nonce        []byte
	ciphertext   []byte
	claimID      pgtype.Text
	claimedAt    pgtype.Timestamptz
	claimExpires pgtype.Timestamptz
	claimLive    bool
	due          bool
}

const validationCleanupRowSelect = `SELECT cleanup_id::text, origin_revision_id::text, server_url, login_name,
	secret_hash, reason, cleanup_scope, COALESCE(origin_validation_attempt_id::text,''), state,
	envelope_version, key_id, nonce, ciphertext, cleanup_claim_id::text, cleanup_claimed_at,
	cleanup_claim_expires_at, COALESCE(cleanup_claim_expires_at > clock_timestamp(),false),
	next_attempt_at <= clock_timestamp()
	FROM carlina.nextcloud_credential_cleanups
	WHERE cleanup_id=$1::uuid AND origin_validation_attempt_id=$2::uuid
	FOR UPDATE`

func scanValidationCleanupRow(row *validationCleanupRow) []any {
	return []any{
		&row.cleanupID, &row.originID, &row.serverURL, &row.loginName,
		&row.secretHash, &row.reason, &row.scope, &row.attemptID, &row.state,
		&row.envelope, &row.keyID, &row.nonce, &row.ciphertext, &row.claimID,
		&row.claimedAt, &row.claimExpires, &row.claimLive, &row.due,
	}
}

func (repository *Repository) ResolveNextcloudOriginValidationCleanup(ctx context.Context, attemptID, cleanupID, claimID string) (ValidationCleanupClaim, error) {
	if repository == nil || repository.pool == nil || repository.credentialKeys == nil || ctx == nil ||
		!uuidPattern.MatchString(attemptID) || !uuidPattern.MatchString(cleanupID) || !uuidPattern.MatchString(claimID) {
		return ValidationCleanupClaim{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ValidationCleanupClaim{}, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return ValidationCleanupClaim{}, ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil {
		return ValidationCleanupClaim{}, ErrConflict
	}
	row, err := lockValidationCleanupRow(ctx, transaction, attemptID, cleanupID)
	if err != nil || !validValidationCleanupPendingRow(row, attempt) || !row.claimID.Valid ||
		row.claimID.String != claimID || !row.claimLive {
		wipeValidationCleanupRow(&row)
		return ValidationCleanupClaim{}, ErrConflict
	}
	claim, err := repository.openValidationCleanupClaim(row, attempt)
	if err != nil {
		wipeValidationCleanupRow(&row)
		return ValidationCleanupClaim{}, ErrConflict
	}
	claim.ClaimID = claimID
	claim.ExpiresAt = row.claimExpires.Time
	wipeValidationCleanupRow(&row)
	if err = transaction.Commit(ctx); err != nil {
		wipeSecretBytes(claim.AppPassword)
		return ValidationCleanupClaim{}, ErrConflict
	}
	return claim, nil
}

func (repository *Repository) AcquireNextcloudOriginValidationCleanup(ctx context.Context, attemptID, cleanupID string) (ValidationCleanupClaim, error) {
	if repository == nil || repository.pool == nil || repository.credentialKeys == nil || ctx == nil ||
		!uuidPattern.MatchString(attemptID) || !uuidPattern.MatchString(cleanupID) {
		return ValidationCleanupClaim{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ValidationCleanupClaim{}, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return ValidationCleanupClaim{}, ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, attemptID)
	if err != nil {
		return ValidationCleanupClaim{}, ErrConflict
	}
	row, err := lockValidationCleanupRow(ctx, transaction, attemptID, cleanupID)
	if err != nil || !validValidationCleanupPendingRow(row, attempt) || !row.due || (row.claimID.Valid && row.claimLive) {
		wipeValidationCleanupRow(&row)
		return ValidationCleanupClaim{}, ErrConflict
	}
	claimID, err := allocateUUID(ctx, transaction)
	if err != nil {
		wipeValidationCleanupRow(&row)
		return ValidationCleanupClaim{}, ErrConflict
	}
	err = transaction.QueryRow(ctx, `WITH claim_clock AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE carlina.nextcloud_credential_cleanups AS cleanup
		SET cleanup_claim_id=$3::uuid, cleanup_claimed_at=claim_clock.now,
		    cleanup_claim_expires_at=claim_clock.now+interval '45 seconds'
		FROM claim_clock
		WHERE cleanup.cleanup_id=$1::uuid AND cleanup.origin_validation_attempt_id=$2::uuid
		  AND cleanup.cleanup_scope='origin_validation' AND cleanup.state='pending' AND cleanup.next_attempt_at<=clock_timestamp()
		  AND (cleanup.cleanup_claim_id IS NULL OR cleanup.cleanup_claim_expires_at<=clock_timestamp())
		RETURNING cleanup.cleanup_claimed_at,cleanup.cleanup_claim_expires_at`, cleanupID, attemptID, claimID).
		Scan(&row.claimedAt, &row.claimExpires)
	if err != nil || !row.claimedAt.Valid || !row.claimExpires.Valid {
		wipeValidationCleanupRow(&row)
		return ValidationCleanupClaim{}, ErrConflict
	}
	row.claimID = pgtype.Text{String: claimID, Valid: true}
	claim, err := repository.openValidationCleanupClaim(row, attempt)
	if err != nil {
		wipeValidationCleanupRow(&row)
		return ValidationCleanupClaim{}, ErrConflict
	}
	claim.ClaimID = claimID
	claim.ExpiresAt = row.claimExpires.Time
	wipeValidationCleanupRow(&row)
	if err = transaction.Commit(ctx); err != nil {
		wipeSecretBytes(claim.AppPassword)
		return ValidationCleanupClaim{}, ErrConflict
	}
	return claim, nil
}

func (repository *Repository) RevalidateNextcloudOriginValidationCleanup(ctx context.Context, authority ValidationCleanupAuthority, claimID string) error {
	if err := validateValidationCleanupAuthority(authority); err != nil || !uuidPattern.MatchString(claimID) || repository == nil || repository.pool == nil || ctx == nil {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, authority.AttemptID)
	if err != nil {
		return ErrConflict
	}
	row, err := lockValidationCleanupRow(ctx, transaction, authority.AttemptID, authority.CleanupID)
	if err != nil || !validationCleanupAuthorityMatches(authority, row, attempt) || row.state != "pending" ||
		!validValidationCleanupEnvelope(row) || !validValidationCleanupClaimShape(row) ||
		!row.claimID.Valid || row.claimID.String != claimID || !row.claimLive {
		wipeValidationCleanupRow(&row)
		return ErrConflict
	}
	wipeValidationCleanupRow(&row)
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) CompleteNextcloudOriginValidationCleanup(ctx context.Context, authority ValidationCleanupAuthority, claimID string) error {
	if err := validateValidationCleanupAuthority(authority); err != nil || !uuidPattern.MatchString(claimID) || repository == nil || repository.pool == nil || ctx == nil {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, authority.AttemptID)
	if err != nil {
		return ErrConflict
	}
	row, err := lockValidationCleanupRow(ctx, transaction, authority.AttemptID, authority.CleanupID)
	if err != nil || !validationCleanupAuthorityMatches(authority, row, attempt) {
		wipeValidationCleanupRow(&row)
		return ErrConflict
	}
	if row.state == "deleted" && validValidationCleanupTerminalRow(row) {
		wipeValidationCleanupRow(&row)
		if err = transaction.Commit(ctx); err != nil {
			return ErrConflict
		}
		return nil
	}
	if row.state != "pending" || !validValidationCleanupEnvelope(row) || !validValidationCleanupClaimShape(row) ||
		!row.claimID.Valid || row.claimID.String != claimID {
		wipeValidationCleanupRow(&row)
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups
		SET state='deleted', key_id=NULL, nonce=NULL, ciphertext=NULL, envelope_version=envelope_version+1,
		    cleanup_claim_id=NULL, cleanup_claimed_at=NULL, cleanup_claim_expires_at=NULL,
		    completed_at=clock_timestamp(), last_attempt_at=clock_timestamp(), last_error_code=NULL
		WHERE cleanup_id=$1::uuid AND origin_validation_attempt_id=$2::uuid AND cleanup_scope='origin_validation'
		  AND state='pending' AND envelope_version=$3 AND cleanup_claim_id=$4::uuid`,
		authority.CleanupID, authority.AttemptID, row.envelope, claimID)
	wipeValidationCleanupRow(&row)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) RecordNextcloudOriginValidationCleanupFailure(ctx context.Context, authority ValidationCleanupAuthority, claimID, safeErrorCode string) error {
	if err := validateValidationCleanupAuthority(authority); err != nil || !uuidPattern.MatchString(claimID) || !reasonPattern.MatchString(safeErrorCode) || repository == nil || repository.pool == nil || ctx == nil {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, authority.AttemptID)
	if err != nil {
		return ErrConflict
	}
	row, err := lockValidationCleanupRow(ctx, transaction, authority.AttemptID, authority.CleanupID)
	if err != nil || !validationCleanupAuthorityMatches(authority, row, attempt) || row.state != "pending" ||
		!validValidationCleanupEnvelope(row) || !validValidationCleanupClaimShape(row) ||
		!row.claimID.Valid || row.claimID.String != claimID {
		wipeValidationCleanupRow(&row)
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `UPDATE carlina.nextcloud_credential_cleanups
		SET attempt_count=LEAST(attempt_count+1,1000000), last_attempt_at=clock_timestamp(), last_error_code=$3,
		    next_attempt_at=clock_timestamp()+CASE
		      WHEN attempt_count=0 THEN interval '1 minute'
		      WHEN attempt_count=1 THEN interval '2 minutes'
		      WHEN attempt_count=2 THEN interval '5 minutes'
		      WHEN attempt_count=3 THEN interval '15 minutes'
		      ELSE interval '1 hour' END,
		    cleanup_claim_id=NULL, cleanup_claimed_at=NULL, cleanup_claim_expires_at=NULL
		WHERE cleanup_id=$1::uuid AND origin_validation_attempt_id=$2::uuid AND cleanup_scope='origin_validation'
		  AND state='pending' AND cleanup_claim_id=$4::uuid`, authority.CleanupID, authority.AttemptID, safeErrorCode, claimID)
	wipeValidationCleanupRow(&row)
	if err != nil || result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err = transaction.Commit(ctx); err != nil {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) NextcloudOriginValidationCleanupDeleted(ctx context.Context, authority ValidationCleanupAuthority) (bool, error) {
	if err := validateValidationCleanupAuthority(authority); err != nil || repository == nil || repository.pool == nil || ctx == nil {
		return false, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return false, ErrConflict
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err = repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return false, ErrConflict
	}
	attempt, err := repository.lockOriginValidationAttempt(ctx, transaction, authority.AttemptID)
	if err != nil {
		return false, ErrConflict
	}
	row, err := lockValidationCleanupRow(ctx, transaction, authority.AttemptID, authority.CleanupID)
	if err != nil || !validationCleanupAuthorityMatches(authority, row, attempt) {
		wipeValidationCleanupRow(&row)
		return false, ErrConflict
	}
	deleted := row.state == "deleted" && validValidationCleanupTerminalRow(row)
	wipeValidationCleanupRow(&row)
	if err = transaction.Commit(ctx); err != nil {
		return false, ErrConflict
	}
	return deleted, nil
}

func lockValidationCleanupRow(ctx context.Context, transaction pgx.Tx, attemptID, cleanupID string) (validationCleanupRow, error) {
	var row validationCleanupRow
	err := transaction.QueryRow(ctx, validationCleanupRowSelect, cleanupID, attemptID).Scan(scanValidationCleanupRow(&row)...)
	if err != nil {
		wipeValidationCleanupRow(&row)
		return validationCleanupRow{}, ErrConflict
	}
	return row, nil
}

func (repository *Repository) openValidationCleanupClaim(row validationCleanupRow, attempt OriginValidationAttempt) (ValidationCleanupClaim, error) {
	if !validValidationCleanupPendingRow(row, attempt) {
		return ValidationCleanupClaim{}, ErrConflict
	}
	password, err := repository.credentialKeys.Open(nextcloudCleanupPurpose(row.cleanupID), row.keyID.String, row.nonce, row.ciphertext)
	if err != nil || subtle.ConstantTimeCompare([]byte(hashSecretBytes(password)), []byte(row.secretHash)) != 1 {
		wipeSecretBytes(password)
		return ValidationCleanupClaim{}, ErrConflict
	}
	return ValidationCleanupClaim{
		Authority: ValidationCleanupAuthority{CleanupID: row.cleanupID, AttemptID: row.attemptID, LoginName: row.loginName,
			SecretHash: row.secretHash, Candidate: attempt.Candidate},
		AppPassword: password,
	}, nil
}

func validValidationCleanupPendingRow(row validationCleanupRow, attempt OriginValidationAttempt) bool {
	return row.scope == NextcloudCleanupScopeOriginValidation && row.attemptID == attempt.ID && row.state == "pending" &&
		row.reason == validationCleanupReason && row.originID == attempt.Candidate.OriginRevisionID &&
		row.serverURL == attempt.Candidate.CanonicalOrigin && validOriginValidationCandidate(attempt.Candidate) &&
		strings.TrimSpace(row.loginName) == row.loginName && row.loginName != "" && len(row.loginName) <= 512 && utf8.ValidString(row.loginName) &&
		digestText(row.secretHash) && validValidationCleanupEnvelope(row) && validValidationCleanupClaimShape(row)
}

func validValidationCleanupClaimShape(row validationCleanupRow) bool {
	if !row.claimID.Valid && !row.claimedAt.Valid && !row.claimExpires.Valid {
		return true
	}
	return row.claimID.Valid && uuidPattern.MatchString(row.claimID.String) && row.claimedAt.Valid && row.claimExpires.Valid &&
		row.claimExpires.Time.After(row.claimedAt.Time) && !row.claimExpires.Time.After(row.claimedAt.Time.Add(validationCleanupPersistClaimTTL))
}

func validValidationCleanupEnvelope(row validationCleanupRow) bool {
	return row.keyID.Valid && row.keyID.String != "" && len(row.nonce) >= 12 && len(row.nonce) <= 32 && len(row.ciphertext) >= 17 && len(row.ciphertext) <= 16384 && row.envelope > 0
}

func validValidationCleanupTerminalRow(row validationCleanupRow) bool {
	return !row.keyID.Valid && row.nonce == nil && row.ciphertext == nil && !row.claimID.Valid && !row.claimedAt.Valid && !row.claimExpires.Valid
}

func validationCleanupAuthorityMatches(authority ValidationCleanupAuthority, row validationCleanupRow, attempt OriginValidationAttempt) bool {
	return row.scope == NextcloudCleanupScopeOriginValidation && row.reason == validationCleanupReason &&
		row.cleanupID == authority.CleanupID && row.attemptID == authority.AttemptID &&
		row.originID == authority.Candidate.OriginRevisionID && row.serverURL == authority.Candidate.CanonicalOrigin &&
		row.loginName == authority.LoginName && subtle.ConstantTimeCompare([]byte(row.secretHash), []byte(authority.SecretHash)) == 1 &&
		attempt.ID == authority.AttemptID && attempt.Candidate == authority.Candidate && validOriginValidationCandidate(attempt.Candidate)
}

func validateValidationCleanupAuthority(authority ValidationCleanupAuthority) error {
	if !uuidPattern.MatchString(authority.CleanupID) || !uuidPattern.MatchString(authority.AttemptID) ||
		strings.TrimSpace(authority.LoginName) != authority.LoginName || authority.LoginName == "" || len(authority.LoginName) > 512 ||
		!utf8.ValidString(authority.LoginName) || !digestText(authority.SecretHash) || !validOriginValidationCandidate(authority.Candidate) {
		return ErrInvalidInput
	}
	return nil
}

func wipeValidationCleanupRow(row *validationCleanupRow) {
	if row == nil {
		return
	}
	wipeSecretBytes(row.nonce)
	wipeSecretBytes(row.ciphertext)
	row.nonce = nil
	row.ciphertext = nil
}
