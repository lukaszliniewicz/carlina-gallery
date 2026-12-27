package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const (
	bootstrapProofTTL     = 15 * time.Minute
	bootstrapSessionTTL   = 10 * time.Minute
	bootstrapAttemptLimit = 5
	// bootstrapProofVerificationMinimumRemaining leaves enough database-clock
	// lifetime for root to fsync and publish a previously written artifact. A
	// proof closer to expiry remains operator evidence, but is never reported
	// usable by the crash-recovery bridge.
	bootstrapProofVerificationMinimumRemaining = 30 * time.Second
	bootstrapProofHashV1                       = "carlina.identity.bootstrap-proof.v1"
	bootstrapCookieHashV1                      = "carlina.identity.bootstrap-cookie.v1"
	bootstrapAuditSubject                      = "preauth-bootstrap"
	bootstrapAuditProof                        = "identity.bootstrap_proof_issued"
	bootstrapAuditRotation                     = "identity.bootstrap_proof_rotated"
	bootstrapAuditClaim                        = "identity.bootstrap_proof_claimed"
	bootstrapAuditExpired                      = "identity.bootstrap_expired"
	bootstrapAuditRejected                     = "identity.bootstrap_admin_rejected"
)

// IssueBootstrapProof creates the initial, operator-delivered proof. A live
// proof is deliberately not silently replaced: the operator must call
// RotateBootstrapProof to invalidate it explicitly.
func (repository *Repository) IssueBootstrapProof(ctx context.Context, requestID string) (IssuedBootstrapProof, error) {
	return repository.issueBootstrapProof(ctx, requestID, false)
}

// VerifyBootstrapProof performs a read-only, lock-serialized check of one
// locally held proof against the current bootstrap ledger. It intentionally
// does not expire rows, record attempts, or expose why a proof is not usable.
// A non-usable proof remains an explicit operator-recovery condition.
func (repository *Repository) VerifyBootstrapProof(ctx context.Context, proof string) (BootstrapProofVerification, error) {
	return database.Retry(ctx, func() (BootstrapProofVerification, error) {
		return repository.verifyBootstrapProofOnce(ctx, proof)
	})
}

func (repository *Repository) verifyBootstrapProofOnce(ctx context.Context, proof string) (BootstrapProofVerification, error) {
	if !validOpaqueSecret(proof) {
		return BootstrapProofVerification{State: BootstrapProofVerificationPending}, nil
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return BootstrapProofVerification{}, fmt.Errorf("begin bootstrap proof verification: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockBootstrapAuthority(ctx, transaction); err != nil {
		return BootstrapProofVerification{}, err
	}
	bootstrapped, err := bootstrapHasUsers(ctx, transaction)
	if err != nil {
		return BootstrapProofVerification{}, err
	}
	if bootstrapped {
		return BootstrapProofVerification{State: BootstrapProofVerificationClosed}, nil
	}

	pending, err := lockPendingBootstrapPairs(ctx, transaction)
	if err != nil {
		return BootstrapProofVerification{}, err
	}
	pair, err := lockBootstrapProofByHash(ctx, transaction, hashBootstrapToken(bootstrapProofHashV1, proof))
	if errors.Is(err, pgx.ErrNoRows) {
		return BootstrapProofVerification{State: BootstrapProofVerificationPending}, nil
	}
	if err != nil {
		return BootstrapProofVerification{}, err
	}
	if pair.proof.SessionID != "" {
		pair.session, err = lockBootstrapSession(ctx, transaction, pair.proof.SessionID, pair.proof.ID)
		if err != nil {
			return BootstrapProofVerification{}, err
		}
	}
	now, err := bootstrapDatabaseClock(ctx, transaction)
	if err != nil {
		return BootstrapProofVerification{}, err
	}
	if !bootstrapProofVerificationUsable(pair, pending, now) {
		return BootstrapProofVerification{State: BootstrapProofVerificationPending}, nil
	}
	return BootstrapProofVerification{State: BootstrapProofVerificationUsable}, nil
}

// RotateBootstrapProof invalidates every outstanding bootstrap proof and
// browser claim before issuing a replacement. It is the recovery action for a
// lost, abandoned, or expired proof; no existing secret is needed to rotate.
func (repository *Repository) RotateBootstrapProof(ctx context.Context, requestID string) (IssuedBootstrapProof, error) {
	return repository.issueBootstrapProof(ctx, requestID, true)
}

func (repository *Repository) issueBootstrapProof(ctx context.Context, rawRequestID string, rotate bool) (IssuedBootstrapProof, error) {
	return database.Retry(ctx, func() (IssuedBootstrapProof, error) {
		return repository.issueBootstrapProofOnce(ctx, rawRequestID, rotate)
	})
}

func (repository *Repository) issueBootstrapProofOnce(ctx context.Context, rawRequestID string, rotate bool) (IssuedBootstrapProof, error) {
	requestID, err := normalizeBootstrapRequestID(rawRequestID)
	if err != nil {
		return IssuedBootstrapProof{}, err
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return IssuedBootstrapProof{}, fmt.Errorf("begin bootstrap proof issuance: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockBootstrapAuthority(ctx, transaction); err != nil {
		return IssuedBootstrapProof{}, err
	}

	pending, err := lockPendingBootstrapPairs(ctx, transaction)
	if err != nil {
		return IssuedBootstrapProof{}, err
	}
	bootstrapped, err := bootstrapHasUsers(ctx, transaction)
	if err != nil {
		return IssuedBootstrapProof{}, err
	}
	if bootstrapped {
		return IssuedBootstrapProof{}, ErrAlreadyBootstrapped
	}

	now := repository.now().UTC()
	if !rotate && len(pending) != 0 {
		// A proof remains operator-controlled until rotation, including when its
		// wall-clock lifetime has elapsed. This avoids silently replacing an
		// abandoned credential with another one that the operator did not ask to
		// distribute.
		return IssuedBootstrapProof{}, ErrBootstrapPending
	}
	for _, pair := range pending {
		if rotate {
			if err := expireBootstrapPair(ctx, transaction, pair, now); err != nil {
				return IssuedBootstrapProof{}, err
			}
		}
	}
	if !rotate {
		exists, existsErr := bootstrapProofExists(ctx, transaction)
		if existsErr != nil {
			return IssuedBootstrapProof{}, existsErr
		}
		if exists {
			return IssuedBootstrapProof{}, ErrBootstrapPending
		}
	}

	proof, proofHash, err := newBootstrapToken(bootstrapProofHashV1)
	if err != nil {
		return IssuedBootstrapProof{}, err
	}
	expiresAt := now.Add(bootstrapProofTTL)
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.bootstrap_proofs (proof_hash, state, issued_at, proof_expires_at)
		VALUES ($1, 'issued', $2, $3)`, proofHash, now, expiresAt); err != nil {
		return IssuedBootstrapProof{}, fmt.Errorf("store bootstrap proof: %w", err)
	}
	eventType := bootstrapAuditProof
	operation := "issue"
	if rotate {
		eventType = bootstrapAuditRotation
		operation = "rotate"
	}
	if err := insertBootstrapAudit(ctx, transaction, eventType, "success", requestID, operation); err != nil {
		return IssuedBootstrapProof{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return IssuedBootstrapProof{}, fmt.Errorf("commit bootstrap proof issuance: %w", err)
	}
	return IssuedBootstrapProof{Proof: proof, ExpiresAt: expiresAt}, nil
}

// ClaimBootstrapProof exchanges a one-time operator proof for a browser-only
// cookie. Only the domain-separated hash of each bearer secret is persisted.
func (repository *Repository) ClaimBootstrapProof(ctx context.Context, proof, rawRequestID string) (BootstrapClaim, error) {
	return database.Retry(ctx, func() (BootstrapClaim, error) {
		return repository.claimBootstrapProofOnce(ctx, proof, rawRequestID)
	})
}

func (repository *Repository) claimBootstrapProofOnce(ctx context.Context, proof, rawRequestID string) (BootstrapClaim, error) {
	requestID, err := normalizeBootstrapRequestID(rawRequestID)
	if err != nil {
		return BootstrapClaim{}, err
	}
	if !validOpaqueSecret(proof) {
		return BootstrapClaim{}, ErrBootstrapUnavailable
	}
	cookie, cookieHash, err := newBootstrapToken(bootstrapCookieHashV1)
	if err != nil {
		return BootstrapClaim{}, err
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return BootstrapClaim{}, fmt.Errorf("begin bootstrap proof claim: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockBootstrapAuthority(ctx, transaction); err != nil {
		return BootstrapClaim{}, err
	}
	pair, err := lockBootstrapProofByHash(ctx, transaction, hashBootstrapToken(bootstrapProofHashV1, proof))
	if errors.Is(err, pgx.ErrNoRows) {
		return BootstrapClaim{}, ErrBootstrapUnavailable
	}
	if err != nil {
		return BootstrapClaim{}, err
	}
	if pair.proof.SessionID != "" {
		pair.session, err = lockBootstrapSession(ctx, transaction, pair.proof.SessionID, pair.proof.ID)
		if err != nil {
			return BootstrapClaim{}, err
		}
	}
	bootstrapped, err := bootstrapHasUsers(ctx, transaction)
	if err != nil {
		return BootstrapClaim{}, err
	}
	if bootstrapped {
		return BootstrapClaim{}, ErrAlreadyBootstrapped
	}
	now := repository.now().UTC()
	if bootstrapPairExpired(pair, now) {
		if err := terminalBootstrapUnavailable(ctx, transaction, pair, now, requestID, "expired"); err != nil {
			return BootstrapClaim{}, err
		}
		return BootstrapClaim{}, ErrBootstrapUnavailable
	}
	if pair.proof.State != "issued" || pair.session.ID != "" || pair.proof.FailedAttempts >= bootstrapAttemptLimit {
		return BootstrapClaim{}, ErrBootstrapUnavailable
	}

	expiresAt := now.Add(bootstrapSessionTTL)
	if expiresAt.After(pair.proof.ProofExpiresAt) {
		expiresAt = pair.proof.ProofExpiresAt
	}
	if !expiresAt.After(now) {
		if err := terminalBootstrapUnavailable(ctx, transaction, pair, now, requestID, "expired"); err != nil {
			return BootstrapClaim{}, err
		}
		return BootstrapClaim{}, ErrBootstrapUnavailable
	}
	var sessionID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.bootstrap_sessions
			(bootstrap_proof_id, cookie_hash, state, claimed_at, expires_at)
		VALUES ($1::uuid, $2, 'claimed', $3, $4)
		RETURNING bootstrap_session_id::text`, pair.proof.ID, cookieHash, now, expiresAt).Scan(&sessionID); err != nil {
		return BootstrapClaim{}, fmt.Errorf("create bootstrap session: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.bootstrap_proofs
		SET state = 'claimed', bootstrap_session_id = $2::uuid, claimed_at = $3, session_expires_at = $4
		WHERE bootstrap_proof_id = $1::uuid AND state = 'issued'`, pair.proof.ID, sessionID, now, expiresAt); err != nil {
		return BootstrapClaim{}, fmt.Errorf("claim bootstrap proof: %w", err)
	}
	if err := insertBootstrapAudit(ctx, transaction, bootstrapAuditClaim, "success", requestID, "claim"); err != nil {
		return BootstrapClaim{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return BootstrapClaim{}, fmt.Errorf("commit bootstrap proof claim: %w", err)
	}
	return BootstrapClaim{Cookie: cookie, ExpiresAt: expiresAt}, nil
}

// BootstrapStatus restores a claimed browser flow after a server restart. It
// returns Closed as soon as any administrator exists, even if an old browser
// sends no cookie or a stale cookie.
func (repository *Repository) BootstrapStatus(ctx context.Context, cookie string) (BootstrapStatus, error) {
	return database.Retry(ctx, func() (BootstrapStatus, error) {
		return repository.bootstrapStatusOnce(ctx, cookie)
	})
}

func (repository *Repository) bootstrapStatusOnce(ctx context.Context, cookie string) (BootstrapStatus, error) {
	bootstrapped, err := bootstrapHasUsers(ctx, repository.pool)
	if err != nil {
		return BootstrapStatus{}, fmt.Errorf("inspect bootstrap status: %w", err)
	}
	if bootstrapped {
		return BootstrapStatus{State: BootstrapStateClosed}, nil
	}
	if !validOpaqueSecret(cookie) {
		return BootstrapStatus{}, ErrBootstrapUnavailable
	}

	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return BootstrapStatus{}, fmt.Errorf("begin bootstrap status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockBootstrapAuthority(ctx, transaction); err != nil {
		return BootstrapStatus{}, err
	}
	pair, err := lockBootstrapProofByCookie(ctx, transaction, hashBootstrapToken(bootstrapCookieHashV1, cookie))
	if errors.Is(err, pgx.ErrNoRows) {
		return BootstrapStatus{}, ErrBootstrapUnavailable
	}
	if err != nil {
		return BootstrapStatus{}, err
	}
	pair.session, err = lockBootstrapSession(ctx, transaction, pair.proof.SessionID, pair.proof.ID)
	if err != nil {
		return BootstrapStatus{}, err
	}
	bootstrapped, err = bootstrapHasUsers(ctx, transaction)
	if err != nil {
		return BootstrapStatus{}, err
	}
	if bootstrapped {
		if err := transaction.Commit(ctx); err != nil {
			return BootstrapStatus{}, fmt.Errorf("commit closed bootstrap status: %w", err)
		}
		return BootstrapStatus{State: BootstrapStateClosed}, nil
	}
	now := repository.now().UTC()
	if bootstrapPairExpired(pair, now) {
		if err := expireBootstrapPair(ctx, transaction, pair, now); err != nil {
			return BootstrapStatus{}, err
		}
		if err := insertBootstrapAudit(ctx, transaction, bootstrapAuditExpired, "success", "", "status_expiry"); err != nil {
			return BootstrapStatus{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return BootstrapStatus{}, fmt.Errorf("commit expired bootstrap status: %w", err)
		}
		return BootstrapStatus{State: BootstrapStateExpired}, nil
	}
	if pair.proof.State == "expired" || pair.session.State == "expired" {
		if err := transaction.Commit(ctx); err != nil {
			return BootstrapStatus{}, fmt.Errorf("commit terminal bootstrap status: %w", err)
		}
		return BootstrapStatus{State: BootstrapStateExpired}, nil
	}
	if pair.proof.State != "claimed" || pair.session.State != "claimed" ||
		pair.proof.FailedAttempts >= bootstrapAttemptLimit || pair.session.FailedAttempts >= bootstrapAttemptLimit {
		return BootstrapStatus{}, ErrBootstrapUnavailable
	}
	expiresAt := pair.session.ExpiresAt
	if err := transaction.Commit(ctx); err != nil {
		return BootstrapStatus{}, fmt.Errorf("commit bootstrap status: %w", err)
	}
	return BootstrapStatus{State: BootstrapStateClaimed, ExpiresAt: &expiresAt}, nil
}

// CreateBootstrapAdmin atomically consumes the claimed cookie, creates the
// only administrator, claims existing libraries, and issues the ordinary
// browser session. A short authority transaction rejects unknown, closed, or
// unusable claims before password hashing. The authoritative locks and state
// are acquired again after hashing, so the precheck cannot weaken the
// one-administrator race fence.
func (repository *Repository) CreateBootstrapAdmin(ctx context.Context, cookie string, input BootstrapInput, clientLabel, rawRequestID string) (IssuedSession, error) {
	requestID, err := normalizeBootstrapRequestID(rawRequestID)
	if err != nil {
		return IssuedSession{}, err
	}
	if !validOpaqueSecret(cookie) {
		return IssuedSession{}, ErrBootstrapUnavailable
	}
	username, displayName, email, inputErr := normalizeUserInput(input.Username, input.DisplayName, input.Email)
	if inputErr == nil {
		inputErr = ValidatePassword(input.Password)
	}
	if inputErr != nil {
		if err := repository.recordBootstrapInputFailure(ctx, cookie, requestID); err != nil {
			return IssuedSession{}, err
		}
		return IssuedSession{}, inputErr
	}
	clientLabel = strings.TrimSpace(clientLabel)
	if len(clientLabel) > 200 {
		clientLabel = clientLabel[:200]
	}
	if err := repository.precheckBootstrapAdmin(ctx, cookie, requestID); err != nil {
		return IssuedSession{}, err
	}
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return IssuedSession{}, err
	}
	passwordHash, err := repository.passwords.Hash(input.Password)
	release()
	if err != nil {
		return IssuedSession{}, err
	}
	return database.Retry(ctx, func() (IssuedSession, error) {
		return repository.createBootstrapAdminWithHash(ctx, cookie, username, displayName, email, passwordHash, clientLabel, requestID)
	})
}

func (repository *Repository) createBootstrapAdminWithHash(ctx context.Context, cookie, username, displayName, email, passwordHash, clientLabel, requestID string) (IssuedSession, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return IssuedSession{}, fmt.Errorf("begin browser administrator bootstrap: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	pair, now, err := repository.lockUsableBootstrapAdminPair(ctx, transaction, cookie, requestID)
	if err != nil {
		return IssuedSession{}, err
	}

	user, err := insertLocalUser(ctx, transaction, username, displayName, email, SystemRoleAdmin, passwordHash)
	if err != nil {
		return IssuedSession{}, err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships
			(library_id, user_id, role, state, location_precision, membership_revision, created_by)
		SELECT library_id, $1::uuid, 'owner', 'active', 'exact', 1, $1::uuid
		FROM carlina.libraries
		ON CONFLICT (library_id, user_id) DO NOTHING`, user.ID); err != nil {
		return IssuedSession{}, fmt.Errorf("claim existing libraries for browser administrator: %w", err)
	}
	issued, err := repository.insertSession(ctx, transaction, user, clientLabel, now)
	if err != nil {
		return IssuedSession{}, err
	}
	if err := consumeBootstrapPair(ctx, transaction, pair, user.ID, now); err != nil {
		return IssuedSession{}, err
	}
	if err := insertAudit(ctx, transaction, user.ID, issued.Session.ID, "identity.admin_bootstrapped", "user", user.ID,
		"success", requestID, map[string]any{"method": "bootstrap_proof"}); err != nil {
		return IssuedSession{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return IssuedSession{}, fmt.Errorf("commit browser administrator bootstrap: %w", err)
	}
	return issued, nil
}

func (repository *Repository) precheckBootstrapAdmin(ctx context.Context, cookie, requestID string) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, repository.precheckBootstrapAdminOnce(ctx, cookie, requestID)
	})
	return err
}

func (repository *Repository) precheckBootstrapAdminOnce(ctx context.Context, cookie, requestID string) error {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return fmt.Errorf("begin bootstrap administrator precheck: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, _, err := repository.lockUsableBootstrapAdminPair(ctx, transaction, cookie, requestID); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit bootstrap administrator precheck: %w", err)
	}
	return nil
}

func (repository *Repository) lockUsableBootstrapAdminPair(ctx context.Context, transaction pgx.Tx, cookie, requestID string) (bootstrapPair, time.Time, error) {
	if err := lockBootstrapAuthority(ctx, transaction); err != nil {
		return bootstrapPair{}, time.Time{}, err
	}
	pair, err := lockBootstrapProofByCookie(ctx, transaction, hashBootstrapToken(bootstrapCookieHashV1, cookie))
	if errors.Is(err, pgx.ErrNoRows) {
		return bootstrapPair{}, time.Time{}, ErrBootstrapUnavailable
	}
	if err != nil {
		return bootstrapPair{}, time.Time{}, err
	}
	pair.session, err = lockBootstrapSession(ctx, transaction, pair.proof.SessionID, pair.proof.ID)
	if err != nil {
		return bootstrapPair{}, time.Time{}, err
	}
	bootstrapped, err := bootstrapHasUsers(ctx, transaction)
	if err != nil {
		return bootstrapPair{}, time.Time{}, err
	}
	if bootstrapped {
		return bootstrapPair{}, time.Time{}, ErrAlreadyBootstrapped
	}
	now := repository.now().UTC()
	if bootstrapPairExpired(pair, now) {
		if err := terminalBootstrapUnavailable(ctx, transaction, pair, now, requestID, "expired"); err != nil {
			return bootstrapPair{}, time.Time{}, err
		}
		return bootstrapPair{}, time.Time{}, ErrBootstrapUnavailable
	}
	if pair.proof.State != "claimed" || pair.session.State != "claimed" ||
		pair.proof.FailedAttempts >= bootstrapAttemptLimit || pair.session.FailedAttempts >= bootstrapAttemptLimit {
		return bootstrapPair{}, time.Time{}, ErrBootstrapUnavailable
	}
	return pair, now, nil
}

func (repository *Repository) recordBootstrapInputFailure(ctx context.Context, cookie, requestID string) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, repository.recordBootstrapInputFailureOnce(ctx, cookie, requestID)
	})
	return err
}

func (repository *Repository) recordBootstrapInputFailureOnce(ctx context.Context, cookie, requestID string) error {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return fmt.Errorf("begin bootstrap input rejection: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := lockBootstrapAuthority(ctx, transaction); err != nil {
		return err
	}
	pair, err := lockBootstrapProofByCookie(ctx, transaction, hashBootstrapToken(bootstrapCookieHashV1, cookie))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrBootstrapUnavailable
	}
	if err != nil {
		return err
	}
	pair.session, err = lockBootstrapSession(ctx, transaction, pair.proof.SessionID, pair.proof.ID)
	if err != nil {
		return err
	}
	bootstrapped, err := bootstrapHasUsers(ctx, transaction)
	if err != nil {
		return err
	}
	if bootstrapped {
		return ErrAlreadyBootstrapped
	}
	now := repository.now().UTC()
	if bootstrapPairExpired(pair, now) || pair.proof.State != "claimed" || pair.session.State != "claimed" ||
		pair.proof.FailedAttempts >= bootstrapAttemptLimit || pair.session.FailedAttempts >= bootstrapAttemptLimit {
		if bootstrapPairExpired(pair, now) {
			if err := terminalBootstrapUnavailable(ctx, transaction, pair, now, requestID, "expired"); err != nil {
				return err
			}
		}
		return ErrBootstrapUnavailable
	}
	nextAttempts := pair.proof.FailedAttempts + 1
	if pair.session.FailedAttempts+1 > nextAttempts {
		nextAttempts = pair.session.FailedAttempts + 1
	}
	if nextAttempts >= bootstrapAttemptLimit {
		if err := expireBootstrapPairWithAttempts(ctx, transaction, pair, now, nextAttempts); err != nil {
			return err
		}
	} else if err := incrementBootstrapAttempts(ctx, transaction, pair, now, nextAttempts); err != nil {
		return err
	}
	if err := insertBootstrapAudit(ctx, transaction, bootstrapAuditRejected, "denied", requestID, "invalid_input"); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit bootstrap input rejection: %w", err)
	}
	if nextAttempts >= bootstrapAttemptLimit {
		return ErrBootstrapUnavailable
	}
	return nil
}

type bootstrapProofRow struct {
	ID               string
	SessionID        string
	State            string
	ProofExpiresAt   time.Time
	SessionExpiresAt *time.Time
	FailedAttempts   int
}

type bootstrapSessionRow struct {
	ID             string
	ProofID        string
	State          string
	ClaimedAt      time.Time
	ExpiresAt      time.Time
	FailedAttempts int
}

type bootstrapPair struct {
	proof   bootstrapProofRow
	session bootstrapSessionRow
}

func lockBootstrapAuthority(ctx context.Context, transaction pgx.Tx) error {
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.bootstrap'))`); err != nil {
		return fmt.Errorf("lock bootstrap authority: %w", err)
	}
	return nil
}

func lockPendingBootstrapPairs(ctx context.Context, transaction pgx.Tx) ([]bootstrapPair, error) {
	rows, err := transaction.Query(ctx, `
		SELECT bootstrap_proof_id::text, bootstrap_session_id::text, state, proof_expires_at,
			session_expires_at, failed_attempts
		FROM carlina.bootstrap_proofs
		WHERE state IN ('issued', 'claimed')
		ORDER BY bootstrap_proof_id
		FOR UPDATE`)
	if err != nil {
		return nil, fmt.Errorf("lock pending bootstrap proofs: %w", err)
	}
	defer rows.Close()
	pairs := make([]bootstrapPair, 0)
	for rows.Next() {
		proof, scanErr := scanBootstrapProof(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan pending bootstrap proof: %w", scanErr)
		}
		pairs = append(pairs, bootstrapPair{proof: proof})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending bootstrap proofs: %w", err)
	}
	rows.Close()
	for index := range pairs {
		if pairs[index].proof.SessionID == "" {
			continue
		}
		session, sessionErr := lockBootstrapSession(ctx, transaction, pairs[index].proof.SessionID, pairs[index].proof.ID)
		if sessionErr != nil {
			return nil, sessionErr
		}
		pairs[index].session = session
	}
	return pairs, nil
}

func lockBootstrapProofByHash(ctx context.Context, transaction pgx.Tx, proofHash string) (bootstrapPair, error) {
	row := transaction.QueryRow(ctx, `
		SELECT bootstrap_proof_id::text, bootstrap_session_id::text, state, proof_expires_at,
			session_expires_at, failed_attempts
		FROM carlina.bootstrap_proofs
		WHERE proof_hash = $1
		FOR UPDATE`, proofHash)
	proof, err := scanBootstrapProof(row)
	if err != nil {
		return bootstrapPair{}, err
	}
	return bootstrapPair{proof: proof}, nil
}

func lockBootstrapProofByCookie(ctx context.Context, transaction pgx.Tx, cookieHash string) (bootstrapPair, error) {
	row := transaction.QueryRow(ctx, `
		SELECT p.bootstrap_proof_id::text, p.bootstrap_session_id::text, p.state, p.proof_expires_at,
			p.session_expires_at, p.failed_attempts
		FROM carlina.bootstrap_proofs AS p
		JOIN carlina.bootstrap_sessions AS s ON s.bootstrap_proof_id = p.bootstrap_proof_id
		WHERE s.cookie_hash = $1
		FOR UPDATE OF p`, cookieHash)
	proof, err := scanBootstrapProof(row)
	if err != nil {
		return bootstrapPair{}, err
	}
	if proof.SessionID == "" {
		return bootstrapPair{}, fmt.Errorf("bootstrap proof has no claimed session")
	}
	return bootstrapPair{proof: proof}, nil
}

func lockBootstrapSession(ctx context.Context, transaction pgx.Tx, sessionID, proofID string) (bootstrapSessionRow, error) {
	if !uuidPattern.MatchString(sessionID) || !uuidPattern.MatchString(proofID) {
		return bootstrapSessionRow{}, fmt.Errorf("bootstrap proof/session linkage is invalid")
	}
	row := transaction.QueryRow(ctx, `
		SELECT bootstrap_session_id::text, bootstrap_proof_id::text, state, claimed_at, expires_at, failed_attempts
		FROM carlina.bootstrap_sessions
		WHERE bootstrap_session_id = $1::uuid AND bootstrap_proof_id = $2::uuid
		FOR UPDATE`, sessionID, proofID)
	session, err := scanBootstrapSession(row)
	if err != nil {
		return bootstrapSessionRow{}, err
	}
	return session, nil
}

func bootstrapHasUsers(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	var exists bool
	if err := queryer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM carlina.users)`).Scan(&exists); err != nil {
		return false, fmt.Errorf("inspect existing users: %w", err)
	}
	return exists, nil
}

func bootstrapProofExists(ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	var exists bool
	if err := queryer.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM carlina.bootstrap_proofs)`).Scan(&exists); err != nil {
		return false, fmt.Errorf("inspect existing bootstrap proof: %w", err)
	}
	return exists, nil
}

func bootstrapDatabaseClock(ctx context.Context, transaction pgx.Tx) (time.Time, error) {
	var now time.Time
	if err := transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read bootstrap database clock: %w", err)
	}
	return now.UTC(), nil
}

func bootstrapProofVerificationUsable(pair bootstrapPair, pending []bootstrapPair, now time.Time) bool {
	if now.IsZero() || len(pending) != 1 || pending[0].proof.ID != pair.proof.ID ||
		pair.proof.State != "issued" || pair.proof.SessionID != "" || pair.session.ID != "" ||
		pair.proof.FailedAttempts != 0 || !pair.proof.ProofExpiresAt.After(now.Add(bootstrapProofVerificationMinimumRemaining)) {
		return false
	}
	return true
}

func bootstrapPairExpired(pair bootstrapPair, now time.Time) bool {
	if !now.Before(pair.proof.ProofExpiresAt) {
		return true
	}
	if pair.proof.State == "claimed" {
		return pair.session.ID == "" || !now.Before(pair.session.ExpiresAt)
	}
	return false
}

func expireBootstrapPair(ctx context.Context, transaction pgx.Tx, pair bootstrapPair, now time.Time) error {
	return expireBootstrapPairWithAttempts(ctx, transaction, pair, now, -1)
}

func expireBootstrapPairWithAttempts(ctx context.Context, transaction pgx.Tx, pair bootstrapPair, now time.Time, attempts int) error {
	if pair.proof.State == "claimed" {
		if pair.session.ID == "" {
			return fmt.Errorf("claimed bootstrap proof has no session")
		}
		if attempts >= 0 {
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.bootstrap_sessions
				SET state = 'expired', failed_attempts = $2, last_attempt_at = $3
				WHERE bootstrap_session_id = $1::uuid AND state = 'claimed'`, pair.session.ID, attempts, now); err != nil {
				return fmt.Errorf("expire bootstrap session: %w", err)
			}
		} else if _, err := transaction.Exec(ctx, `
			UPDATE carlina.bootstrap_sessions SET state = 'expired'
			WHERE bootstrap_session_id = $1::uuid AND state = 'claimed'`, pair.session.ID); err != nil {
			return fmt.Errorf("expire bootstrap session: %w", err)
		}
	}
	if attempts >= 0 {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.bootstrap_proofs
			SET state = 'expired', failed_attempts = $2, last_attempt_at = $3
			WHERE bootstrap_proof_id = $1::uuid AND state IN ('issued', 'claimed')`, pair.proof.ID, attempts, now); err != nil {
			return fmt.Errorf("expire bootstrap proof: %w", err)
		}
	} else if _, err := transaction.Exec(ctx, `
		UPDATE carlina.bootstrap_proofs SET state = 'expired'
		WHERE bootstrap_proof_id = $1::uuid AND state IN ('issued', 'claimed')`, pair.proof.ID); err != nil {
		return fmt.Errorf("expire bootstrap proof: %w", err)
	}
	return nil
}

func incrementBootstrapAttempts(ctx context.Context, transaction pgx.Tx, pair bootstrapPair, now time.Time, attempts int) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.bootstrap_sessions
		SET failed_attempts = $2, last_attempt_at = $3
		WHERE bootstrap_session_id = $1::uuid AND state = 'claimed'`, pair.session.ID, attempts, now); err != nil {
		return fmt.Errorf("record bootstrap session attempt: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.bootstrap_proofs
		SET failed_attempts = $2, last_attempt_at = $3
		WHERE bootstrap_proof_id = $1::uuid AND state = 'claimed'`, pair.proof.ID, attempts, now); err != nil {
		return fmt.Errorf("record bootstrap proof attempt: %w", err)
	}
	return nil
}

func consumeBootstrapPair(ctx context.Context, transaction pgx.Tx, pair bootstrapPair, userID string, now time.Time) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.bootstrap_sessions
		SET state = 'consumed', consumed_at = $2
		WHERE bootstrap_session_id = $1::uuid AND state = 'claimed'`, pair.session.ID, now); err != nil {
		return fmt.Errorf("consume bootstrap session: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.bootstrap_proofs
		SET state = 'consumed', consumed_by = $2::uuid, consumed_at = $3
		WHERE bootstrap_proof_id = $1::uuid AND state = 'claimed'`, pair.proof.ID, userID, now); err != nil {
		return fmt.Errorf("consume bootstrap proof: %w", err)
	}
	return nil
}

func terminalBootstrapUnavailable(ctx context.Context, transaction pgx.Tx, pair bootstrapPair, now time.Time, requestID, reason string) error {
	if err := expireBootstrapPair(ctx, transaction, pair, now); err != nil {
		return err
	}
	if err := insertBootstrapAudit(ctx, transaction, bootstrapAuditExpired, "success", requestID, reason); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit terminal bootstrap state: %w", err)
	}
	return nil
}

func insertBootstrapAudit(ctx context.Context, transaction pgx.Tx, eventType, outcome, _ string, operation string) error {
	// Pre-authentication requests do not have a trusted trace identifier yet.
	// Keep actorless events deliberately uncorrelated rather than risk recording
	// bearer material supplied by a future HTTP adapter as a request identifier.
	return insertAudit(ctx, transaction, "", "", eventType, "bootstrap", bootstrapAuditSubject,
		outcome, "", map[string]any{"operation": operation})
}

func scanBootstrapProof(row rowScanner) (bootstrapProofRow, error) {
	var proof bootstrapProofRow
	var sessionID pgtype.Text
	var sessionExpires pgtype.Timestamptz
	if err := row.Scan(&proof.ID, &sessionID, &proof.State, &proof.ProofExpiresAt, &sessionExpires, &proof.FailedAttempts); err != nil {
		return bootstrapProofRow{}, err
	}
	if sessionID.Valid {
		proof.SessionID = sessionID.String
	}
	if sessionExpires.Valid {
		value := sessionExpires.Time
		proof.SessionExpiresAt = &value
	}
	return proof, nil
}

func scanBootstrapSession(row rowScanner) (bootstrapSessionRow, error) {
	var session bootstrapSessionRow
	if err := row.Scan(&session.ID, &session.ProofID, &session.State, &session.ClaimedAt, &session.ExpiresAt, &session.FailedAttempts); err != nil {
		return bootstrapSessionRow{}, err
	}
	return session, nil
}

func normalizeBootstrapRequestID(raw string) (string, error) {
	requestID := strings.TrimSpace(raw)
	if requestID == "" {
		return "", nil
	}
	if len(requestID) > 128 {
		return "", ErrInvalidInput
	}
	for _, character := range requestID {
		if unicode.IsControl(character) {
			return "", ErrInvalidInput
		}
	}
	return requestID, nil
}

func newBootstrapToken(domain string) (string, string, error) {
	buffer := make([]byte, 32)
	defer wipeSecretBytes(buffer)
	if _, err := rand.Read(buffer); err != nil {
		return "", "", fmt.Errorf("generate bootstrap credential: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(buffer)
	return token, hashBootstrapToken(domain, token), nil
}

func hashBootstrapToken(domain, token string) string {
	material := make([]byte, len(domain)+1+len(token))
	defer wipeSecretBytes(material)
	offset := copy(material, domain)
	material[offset] = 0
	copy(material[offset+1:], token)
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:])
}
