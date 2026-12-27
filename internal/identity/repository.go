package identity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

var (
	usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{2,63}$`)
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	reasonPattern   = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
)

// Repository is the PostgreSQL identity and authorization implementation.
type Repository struct {
	pool                    *pgxpool.Pool
	passwords               PasswordHasher
	dummyHash               string
	policy                  SessionPolicy
	now                     func() time.Time
	passwordSlots           chan struct{}
	credentialKeys          *CredentialKeyring
	managedOriginalStoreKey string
	derivativeStoreKey      string
}

var _ places.ResultMapAccessResolver = (*Repository)(nil)

type RepositoryOptions struct {
	CredentialKeyring *CredentialKeyring
	// ManagedOriginalStoreKey and DerivativeStoreKey are trusted process
	// configuration for the fixed initial Photos library. They are never
	// browser inputs or API response fields.
	ManagedOriginalStoreKey string
	DerivativeStoreKey      string
}

func New(pool *pgxpool.Pool, passwords PasswordHasher, policy SessionPolicy) (*Repository, error) {
	return NewWithOptions(pool, passwords, policy, RepositoryOptions{})
}

func NewWithOptions(pool *pgxpool.Pool, passwords PasswordHasher, policy SessionPolicy, options RepositoryOptions) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("identity database pool is required")
	}
	if passwords == nil {
		return nil, fmt.Errorf("identity password hasher is required")
	}
	if err := validateSessionPolicy(policy); err != nil {
		return nil, err
	}
	// A real hash keeps an unknown username on the same Argon2id code path as a
	// known username. It is computed once at process startup.
	dummyHash, err := passwords.Hash([]byte("carlina-dummy-password-never-used"))
	if err != nil {
		return nil, fmt.Errorf("prepare password timing equalizer: %w", err)
	}
	return &Repository{
		pool: pool, passwords: passwords, dummyHash: dummyHash, policy: policy, now: time.Now,
		passwordSlots: make(chan struct{}, policy.PasswordConcurrency), credentialKeys: options.CredentialKeyring,
		managedOriginalStoreKey: strings.TrimSpace(options.ManagedOriginalStoreKey),
		derivativeStoreKey:      strings.TrimSpace(options.DerivativeStoreKey),
	}, nil
}

// lockCredentialKeyAuthority serializes an envelope mutation with a credential
// authority change.  Callers must take this lock before any authorization or
// domain row lock, and only in the transaction that performs the mutation.
// It intentionally does not expose a configured or persisted key identifier.
func (repository *Repository) lockCredentialKeyAuthority(ctx context.Context, transaction pgx.Tx) error {
	if repository.credentialKeys == nil || repository.credentialKeys.ActiveKeyID() == "" {
		return fmt.Errorf("credential key authority is not configured")
	}

	var activeKeyID pgtype.Text
	var generation int64
	err := transaction.QueryRow(ctx, `
		SELECT credential_active_key_id, credential_key_generation
		FROM carlina.installation
		WHERE singleton
		FOR SHARE`).Scan(&activeKeyID, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("credential key authority is unavailable")
	}
	if err != nil {
		return fmt.Errorf("lock credential key authority: %w", err)
	}
	if !activeKeyID.Valid || generation < 1 || activeKeyID.String != repository.credentialKeys.ActiveKeyID() {
		return fmt.Errorf("credential key authority does not match configured active key")
	}
	return nil
}

func validateSessionPolicy(policy SessionPolicy) error {
	if policy.IdleTimeout < time.Minute || policy.IdleTimeout > 365*24*time.Hour {
		return fmt.Errorf("session idle timeout must be between one minute and one year")
	}
	if policy.AbsoluteTimeout < policy.IdleTimeout || policy.AbsoluteTimeout > 365*24*time.Hour {
		return fmt.Errorf("session absolute timeout must be at least the idle timeout and no more than one year")
	}
	if policy.MapFilterTTL < 30*time.Second || policy.MapFilterTTL > time.Hour {
		return fmt.Errorf("map filter TTL must be between 30 seconds and one hour")
	}
	if policy.PasswordConcurrency < 1 || policy.PasswordConcurrency > 16 {
		return fmt.Errorf("password concurrency must be between 1 and 16")
	}
	if policy.LoginFailureLimit < 2 || policy.LoginFailureLimit > 100 {
		return fmt.Errorf("login failure limit must be between 2 and 100")
	}
	if policy.LoginLockDuration < time.Minute || policy.LoginLockDuration > 24*time.Hour {
		return fmt.Errorf("login lock duration must be between one minute and 24 hours")
	}
	return nil
}

func (repository *Repository) BootstrapAdmin(ctx context.Context, input BootstrapInput, requestID string) (User, error) {
	username, displayName, email, err := normalizeUserInput(input.Username, input.DisplayName, input.Email)
	if err != nil {
		return User{}, err
	}
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return User{}, err
	}
	passwordHash, err := repository.passwords.Hash(input.Password)
	release()
	if err != nil {
		return User{}, err
	}

	// The advisory lock may have waited with an older Serializable snapshot.
	// Running the authority transaction again, with the same password hash,
	// lets the fresh users predicate classify a competing winner.
	return database.Retry(ctx, func() (User, error) {
		return repository.bootstrapAdminWithHash(ctx, username, displayName, email, passwordHash, requestID)
	})
}

func (repository *Repository) bootstrapAdminWithHash(ctx context.Context, username, displayName, email, passwordHash, requestID string) (User, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return User{}, fmt.Errorf("begin administrator bootstrap: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.bootstrap'))`); err != nil {
		return User{}, fmt.Errorf("lock administrator bootstrap: %w", err)
	}
	var count int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.users`).Scan(&count); err != nil {
		return User{}, fmt.Errorf("inspect existing users: %w", err)
	}
	if count != 0 {
		return User{}, ErrAlreadyBootstrapped
	}

	user, err := insertLocalUser(ctx, transaction, username, displayName, email, SystemRoleAdmin, passwordHash)
	if err != nil {
		return User{}, err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships
			(library_id, user_id, role, state, location_precision, membership_revision, created_by)
		SELECT library_id, $1::uuid, 'owner', 'active', 'exact', 1, $1::uuid
		FROM carlina.libraries
		ON CONFLICT (library_id, user_id) DO NOTHING`, user.ID); err != nil {
		return User{}, fmt.Errorf("claim existing libraries for administrator: %w", err)
	}
	if err := insertAudit(ctx, transaction, user.ID, "", "identity.admin_bootstrapped", "user", user.ID,
		"success", requestID, map[string]any{"username": username}); err != nil {
		return User{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("commit administrator bootstrap: %w", err)
	}
	return user, nil
}

func (repository *Repository) AuthenticateLocal(ctx context.Context, rawUsername string, password []byte, clientLabel, requestID string) (IssuedSession, error) {
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return IssuedSession{}, err
	}
	defer release()
	username := strings.ToLower(strings.TrimSpace(rawUsername))
	if !usernamePattern.MatchString(username) {
		_, _ = repository.passwords.Verify(password, repository.dummyHash)
		return IssuedSession{}, ErrInvalidCredentials
	}
	clientLabel = strings.TrimSpace(clientLabel)
	if len(clientLabel) > 200 {
		clientLabel = clientLabel[:200]
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return IssuedSession{}, fmt.Errorf("begin local authentication: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	row := transaction.QueryRow(ctx, `
		SELECT u.user_id::text, u.username, u.display_name, u.email, u.state, u.system_role,
			u.auth_revision, u.created_at, u.updated_at, u.disabled_at,
			c.password_hash, c.failed_attempts, c.locked_until
		FROM carlina.users AS u
		JOIN carlina.local_credentials AS c ON c.user_id = u.user_id
		WHERE u.username = $1
		FOR UPDATE OF u, c`, username)
	user, passwordHash, failedAttempts, lockedUntil, scanErr := scanCredentialUser(row)
	if errors.Is(scanErr, pgx.ErrNoRows) {
		_, _ = repository.passwords.Verify(password, repository.dummyHash)
		return IssuedSession{}, ErrInvalidCredentials
	}
	if scanErr != nil {
		return IssuedSession{}, fmt.Errorf("load local credential: %w", scanErr)
	}

	matched, err := repository.passwords.Verify(password, passwordHash)
	if err != nil {
		return IssuedSession{}, fmt.Errorf("verify stored local credential: %w", err)
	}
	now := repository.now().UTC()
	if user.State != "active" || (lockedUntil != nil && now.Before(*lockedUntil)) {
		return IssuedSession{}, ErrInvalidCredentials
	}
	if !matched {
		failedAttempts++
		if failedAttempts > 100 {
			failedAttempts = 100
		}
		var nextLockedUntil *time.Time
		if failedAttempts >= repository.policy.LoginFailureLimit {
			value := now.Add(repository.policy.LoginLockDuration)
			nextLockedUntil = &value
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.local_credentials
			SET failed_attempts = $2, locked_until = $3
			WHERE user_id = $1::uuid`, user.ID, failedAttempts, nextLockedUntil); err != nil {
			return IssuedSession{}, fmt.Errorf("record failed authentication: %w", err)
		}
		if err := insertAudit(ctx, transaction, user.ID, "", "identity.login", "user", user.ID,
			"denied", requestID, map[string]any{"method": "local"}); err != nil {
			return IssuedSession{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return IssuedSession{}, fmt.Errorf("commit failed authentication: %w", err)
		}
		return IssuedSession{}, ErrInvalidCredentials
	}

	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.local_credentials SET failed_attempts = 0, locked_until = NULL
		WHERE user_id = $1::uuid`, user.ID); err != nil {
		return IssuedSession{}, fmt.Errorf("reset authentication failures: %w", err)
	}
	issued, err := repository.insertSession(ctx, transaction, user, clientLabel, now)
	if err != nil {
		return IssuedSession{}, err
	}
	if err := insertAudit(ctx, transaction, user.ID, issued.Session.ID, "identity.login", "session",
		issued.Session.ID, "success", requestID, map[string]any{"method": "local"}); err != nil {
		return IssuedSession{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return IssuedSession{}, fmt.Errorf("commit local authentication: %w", err)
	}
	return issued, nil
}

func (repository *Repository) insertSession(ctx context.Context, transaction pgx.Tx, user User, clientLabel string, now time.Time) (IssuedSession, error) {
	token, tokenHash, err := newOpaqueSecret()
	if err != nil {
		return IssuedSession{}, err
	}
	csrf, csrfHash, err := newOpaqueSecret()
	if err != nil {
		return IssuedSession{}, err
	}
	absoluteExpiry := now.Add(repository.policy.AbsoluteTimeout)
	idleExpiry := now.Add(repository.policy.IdleTimeout)
	if idleExpiry.After(absoluteExpiry) {
		idleExpiry = absoluteExpiry
	}
	var sessionID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.sessions
			(user_id, token_hash, csrf_hash, auth_revision, client_label, created_at, last_seen_at,
			 rotated_at, idle_expires_at, absolute_expires_at)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, ''), $6, $6, $6, $7, $8)
		RETURNING session_id::text`, user.ID, tokenHash, csrfHash, user.AuthRevision, clientLabel,
		now, idleExpiry, absoluteExpiry).Scan(&sessionID); err != nil {
		return IssuedSession{}, fmt.Errorf("create browser session: %w", err)
	}
	return IssuedSession{
		Session: Session{ID: sessionID, User: user, CSRFHash: csrfHash, CreatedAt: now, LastSeenAt: now,
			IdleExpiresAt: idleExpiry, AbsoluteExpiresAt: absoluteExpiry},
		Token: token, CSRFToken: csrf,
	}, nil
}

// sessionTouchInterval limits how often a session's last use is written. A page
// of thumbnails is hundreds of requests, and each one resolves the session.
const sessionTouchInterval = time.Minute

func (repository *Repository) ResolveSession(ctx context.Context, token string) (Session, error) {
	if !validOpaqueSecret(token) {
		return Session{}, ErrUnauthenticated
	}
	now := repository.now().UTC()
	row := repository.pool.QueryRow(ctx, `
		SELECT s.session_id::text, s.csrf_hash, s.created_at, s.last_seen_at,
			s.idle_expires_at, s.absolute_expires_at,
			u.user_id::text, u.username, u.display_name, u.email, u.state, u.system_role,
			u.auth_revision, u.created_at, u.updated_at, u.disabled_at
		FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id
		WHERE s.token_hash = $1
		  AND s.revoked_at IS NULL
		  AND s.auth_revision = u.auth_revision
		  AND u.state = 'active'
		  AND s.idle_expires_at > $2
		  AND s.absolute_expires_at > $2`, hashSecret(token), now)
	session, err := scanSession(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrUnauthenticated
	}
	if err != nil {
		return Session{}, fmt.Errorf("resolve browser session: %w", err)
	}
	if now.Sub(session.LastSeenAt) < sessionTouchInterval {
		return session, nil
	}
	newIdleExpiry := now.Add(repository.policy.IdleTimeout)
	if newIdleExpiry.After(session.AbsoluteExpiresAt) {
		newIdleExpiry = session.AbsoluteExpiresAt
	}
	if err := repository.pool.QueryRow(ctx, `
		UPDATE carlina.sessions AS s
		SET last_seen_at = $2, idle_expires_at = $3
		FROM carlina.users AS u
		WHERE s.session_id = $1::uuid AND u.user_id = s.user_id
		  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision AND u.state = 'active'
		  AND s.idle_expires_at > $2 AND s.absolute_expires_at > $2
		RETURNING s.last_seen_at, s.idle_expires_at`, session.ID, now, newIdleExpiry).
		Scan(&session.LastSeenAt, &session.IdleExpiresAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Session{}, ErrUnauthenticated
		}
		return Session{}, fmt.Errorf("refresh browser session: %w", err)
	}
	return session, nil
}

func ValidateCSRF(session Session, token string) bool {
	if !validOpaqueSecret(token) || len(session.CSRFHash) != 64 {
		return false
	}
	actual := hashSecret(token)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(session.CSRFHash)) == 1
}

// RefreshCSRF repairs a missing client-side CSRF cookie without rotating the
// authenticated session. Callers should invoke it only when the current CSRF
// token is absent or invalid so concurrent tabs normally share one token.
func (repository *Repository) RefreshCSRF(ctx context.Context, session Session) (string, error) {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) {
		return "", ErrUnauthenticated
	}
	token, tokenHash, err := newOpaqueSecret()
	if err != nil {
		return "", err
	}
	now := repository.now().UTC()
	result, err := repository.pool.Exec(ctx, `
		UPDATE carlina.sessions AS s
		SET csrf_hash = $3
		FROM carlina.users AS u
		WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid AND u.user_id = s.user_id
		  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision AND u.state = 'active'
		  AND s.idle_expires_at > $4 AND s.absolute_expires_at > $4`,
		session.ID, session.User.ID, tokenHash, now)
	if err != nil {
		return "", fmt.Errorf("refresh CSRF token: %w", err)
	}
	if result.RowsAffected() == 0 {
		return "", ErrUnauthenticated
	}
	return token, nil
}

func (repository *Repository) RevokeSession(ctx context.Context, session Session, reason, requestID string) error {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) || !reasonPattern.MatchString(reason) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin session revocation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.sessions
		SET revoked_at = clock_timestamp(), revocation_reason = $3
		WHERE session_id = $1::uuid AND user_id = $2::uuid AND revoked_at IS NULL`,
		session.ID, session.User.ID, reason)
	if err != nil {
		return fmt.Errorf("revoke browser session: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrUnauthenticated
	}
	if err := insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.logout", "session",
		session.ID, "success", requestID, map[string]any{"reason": reason}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit session revocation: %w", err)
	}
	return nil
}

func (repository *Repository) ListMemberships(ctx context.Context, userID string) ([]Membership, error) {
	if !uuidPattern.MatchString(userID) {
		return nil, ErrInvalidInput
	}
	return queryMemberships(ctx, repository.pool, userID)
}

func (repository *Repository) ListUsers(ctx context.Context, actorUserID string) ([]User, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin user listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireAdmin(ctx, transaction, actorUserID); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		SELECT user_id::text, username, display_name, email, state, system_role, auth_revision,
			created_at, updated_at, disabled_at
		FROM carlina.users
		ORDER BY created_at, user_id`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	users := make([]User, 0)
	for rows.Next() {
		user, scanErr := scanUser(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan user: %w", scanErr)
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	rows.Close()
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit user listing: %w", err)
	}
	return users, nil
}

func (repository *Repository) CreateLocalUser(ctx context.Context, actorUserID string, input CreateLocalUserInput, requestID string) (User, error) {
	username, displayName, email, err := normalizeUserInput(input.Username, input.DisplayName, input.Email)
	if err != nil {
		return User{}, err
	}
	role := strings.TrimSpace(input.SystemRole)
	if role == "" {
		role = SystemRoleUser
	}
	if role != SystemRoleUser && role != SystemRoleAdmin {
		return User{}, fmt.Errorf("%w: unsupported system role", ErrInvalidInput)
	}
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return User{}, err
	}
	passwordHash, err := repository.passwords.Hash(input.Password)
	release()
	if err != nil {
		return User{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return User{}, fmt.Errorf("begin local user creation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return User{}, err
	}
	user, err := insertLocalUser(ctx, transaction, username, displayName, email, role, passwordHash)
	if err != nil {
		return User{}, err
	}
	if err := insertAudit(ctx, transaction, actorUserID, "", "identity.user_created", "user", user.ID,
		"success", requestID, map[string]any{"system_role": role, "authentication": "local"}); err != nil {
		return User{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return User{}, fmt.Errorf("commit local user creation: %w", err)
	}
	return user, nil
}

func (repository *Repository) acquirePasswordSlot(ctx context.Context) (func(), error) {
	select {
	case repository.passwordSlots <- struct{}{}:
		return func() { <-repository.passwordSlots }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("wait for password worker: %w", ctx.Err())
	}
}

func (repository *Repository) DisableUser(ctx context.Context, actorUserID, targetUserID, requestID string) error {
	if !uuidPattern.MatchString(actorUserID) || !uuidPattern.MatchString(targetUserID) {
		return ErrInvalidInput
	}
	if actorUserID == targetUserID {
		return fmt.Errorf("%w: an administrator cannot disable their current account", ErrForbidden)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin user disable: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.lockCredentialKeyAuthority(ctx, transaction); err != nil {
		return err
	}
	if err := lockCanonicalNextcloudSourceBindings(ctx, transaction, targetUserID, nil); err != nil {
		return err
	}
	if err := repository.requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return err
	}
	var orphanedLibrary string
	err = transaction.QueryRow(ctx, `
		SELECT m.library_id::text
		FROM carlina.library_memberships AS m
		WHERE m.user_id = $1::uuid AND m.state = 'active' AND m.role = 'owner'
		  AND NOT EXISTS (
			SELECT 1 FROM carlina.library_memberships AS another
			WHERE another.library_id = m.library_id AND another.user_id <> m.user_id
			  AND another.state = 'active' AND another.role = 'owner'
		  )
		LIMIT 1
		FOR UPDATE OF m`, targetUserID).Scan(&orphanedLibrary)
	if err == nil {
		return fmt.Errorf("%w: disabling this user would leave library %s without an active owner", ErrConflict, orphanedLibrary)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check disabled user's library ownership: %w", err)
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.users
		SET state = 'disabled', auth_revision = auth_revision + 1,
			updated_at = clock_timestamp(), disabled_at = clock_timestamp()
		WHERE user_id = $1::uuid AND state = 'active'`, targetUserID)
	if err != nil {
		return fmt.Errorf("disable user: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrConflict
	}
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.sessions
		SET revoked_at = $2, revocation_reason = 'user_disabled'
		WHERE user_id = $1::uuid AND revoked_at IS NULL`, targetUserID, now); err != nil {
		return fmt.Errorf("revoke disabled user sessions: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state = 'revoked', membership_revision = membership_revision + 1,
			updated_at = $2, revoked_at = $2
		WHERE user_id = $1::uuid AND state = 'active'`, targetUserID, now); err != nil {
		return fmt.Errorf("revoke disabled user memberships: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_grants AS g
		SET state = 'revoked', grant_revision = grant_revision + 1,
			updated_at = $2, revoked_at = $2
		FROM carlina.connector_accounts AS c
		WHERE g.connector_account_id = c.connector_account_id
		  AND c.user_id = $1::uuid AND g.state IN ('active', 'inaccessible')`, targetUserID, now); err != nil {
		return fmt.Errorf("revoke disabled user source grants: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans AS s
		SET state = 'cancelled', completed_at = $2, updated_at = $2,
			lease_token = NULL, lease_expires_at = NULL
		FROM carlina.source_grants AS g, carlina.connector_accounts AS c
		WHERE s.source_grant_id = g.source_grant_id
		  AND g.connector_account_id = c.connector_account_id
		  AND c.user_id = $1::uuid AND s.state = 'running'`, targetUserID, now); err != nil {
		return fmt.Errorf("cancel disabled user source scans: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects AS o
		SET state = 'missing', missing_at = $2, updated_at = $2
		FROM carlina.connector_accounts AS c
		WHERE o.connector_account_id = c.connector_account_id
		  AND c.user_id = $1::uuid AND o.state = 'active'`, targetUserID, now); err != nil {
		return fmt.Errorf("hide disabled user source objects: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_credentials AS k
		SET state = 'superseded', revoked_at = $2
		FROM carlina.connector_accounts AS c
		WHERE k.connector_account_id = c.connector_account_id
		  AND c.user_id = $1::uuid AND k.state = 'active'`, targetUserID, now); err != nil {
		return fmt.Errorf("retire disabled user connector credentials: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_accounts
		SET state = 'revoked', revoked_at = $2, updated_at = $2
		WHERE user_id = $1::uuid AND state <> 'revoked'`, targetUserID, now); err != nil {
		return fmt.Errorf("revoke disabled user connectors: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.external_identities
		SET state = 'revoked', revoked_at = $2
		WHERE user_id = $1::uuid AND state = 'linked'`, targetUserID, now); err != nil {
		return fmt.Errorf("revoke disabled user external identities: %w", err)
	}
	if err := insertAudit(ctx, transaction, actorUserID, "", "identity.user_disabled", "user", targetUserID,
		"success", requestID, map[string]any{}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit user disable: %w", err)
	}
	return nil
}

type mapFilterDocument struct {
	Version    string          `json:"version"`
	LibraryIDs []string        `json:"library_ids"`
	Selector   json.RawMessage `json:"selector"`
}

const mapFilterDocumentVersion = "map-filter-v2"

// canonicalMapFilterDocument is the single semantic representation of a map
// filter authority. PostgreSQL jsonb deliberately does not preserve input
// bytes, so resolution must regenerate these bytes from the strict stored
// shape before it can trust the persisted digest.
func canonicalMapFilterDocument(libraryIDs []string, selector catalogpredicate.Selector) ([]byte, string, []string, catalogpredicate.Selector, error) {
	normalizedLibraries, err := normalizeLibraryIDs(libraryIDs)
	if err != nil || len(normalizedLibraries) == 0 {
		return nil, "", nil, catalogpredicate.Selector{}, fmt.Errorf("map filter libraries are invalid")
	}
	normalizedSelector, err := catalogpredicate.NormalizeSelector(selector)
	if err != nil {
		return nil, "", nil, catalogpredicate.Selector{}, fmt.Errorf("map filter selector is invalid")
	}
	selectorDocument, err := normalizedSelector.CanonicalJSON()
	if err != nil {
		return nil, "", nil, catalogpredicate.Selector{}, fmt.Errorf("encode map selector: %w", err)
	}
	document, err := json.Marshal(mapFilterDocument{
		Version:    mapFilterDocumentVersion,
		LibraryIDs: normalizedLibraries,
		Selector:   selectorDocument,
	})
	if err != nil {
		return nil, "", nil, catalogpredicate.Selector{}, fmt.Errorf("encode map filter: %w", err)
	}
	digest := sha256.Sum256(document)
	return document, hex.EncodeToString(digest[:]), normalizedLibraries, normalizedSelector, nil
}

// decodeStoredMapFilterDocument accepts only the complete v2 envelope. Its
// field whitelist is intentionally separate from selector decoding: an
// apparently harmless additional outer field would otherwise be omitted from
// the authority digest after jsonb has normalized the document.
func decodeStoredMapFilterDocument(raw []byte) ([]string, catalogpredicate.Selector, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("decode map filter document: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("decode map filter document trailing data")
	}
	if fields == nil || len(fields) != 3 {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("map filter document fields are invalid")
	}
	for name := range fields {
		if name != "version" && name != "library_ids" && name != "selector" {
			return nil, catalogpredicate.Selector{}, fmt.Errorf("map filter document field is invalid")
		}
	}
	versionRaw, versionPresent := fields["version"]
	librariesRaw, librariesPresent := fields["library_ids"]
	selectorRaw, selectorPresent := fields["selector"]
	if !versionPresent || !librariesPresent || !selectorPresent ||
		bytes.Equal(bytes.TrimSpace(versionRaw), []byte("null")) ||
		bytes.Equal(bytes.TrimSpace(librariesRaw), []byte("null")) ||
		bytes.Equal(bytes.TrimSpace(selectorRaw), []byte("null")) {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("map filter document shape is invalid")
	}
	var version string
	if err := json.Unmarshal(versionRaw, &version); err != nil || version != mapFilterDocumentVersion {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("map filter document version is invalid")
	}
	var libraryIDs []string
	if err := json.Unmarshal(librariesRaw, &libraryIDs); err != nil {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("map filter document libraries are invalid")
	}
	selector, err := catalogpredicate.DecodeSelectorJSON(selectorRaw)
	if err != nil {
		return nil, catalogpredicate.Selector{}, fmt.Errorf("map filter document selector is invalid")
	}
	return libraryIDs, selector, nil
}

func mapFilterDigestMatches(stored, expected string) bool {
	if len(stored) != len(expected) || stored != strings.ToLower(stored) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(expected)) == 1
}

func (repository *Repository) IssueMapFilter(ctx context.Context, session Session, requestedLibraryIDs []string) (string, time.Time, error) {
	return repository.IssueMapFilterWithSelector(ctx, session, requestedLibraryIDs, catalogpredicate.Selector{
		Version: catalogpredicate.SelectorVersion,
		Scalar:  &catalogpredicate.Filter{},
	})
}

// IssueMapFilterWithSelector seals the normalized combined catalog selector
// into the private token document. The opaque token remains the only map
// capability exposed to the browser.
func (repository *Repository) IssueMapFilterWithSelector(ctx context.Context, session Session, requestedLibraryIDs []string, selector catalogpredicate.Selector) (string, time.Time, error) {
	if !uuidPattern.MatchString(session.ID) || !uuidPattern.MatchString(session.User.ID) {
		return "", time.Time{}, ErrUnauthenticated
	}
	requested, err := normalizeLibraryIDs(requestedLibraryIDs)
	if err != nil {
		return "", time.Time{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("begin map filter issue: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	now := repository.now().UTC()
	var valid bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.sessions AS s
			JOIN carlina.users AS u ON u.user_id = s.user_id
			WHERE s.session_id = $1::uuid AND s.user_id = $2::uuid
			  AND s.revoked_at IS NULL AND s.auth_revision = u.auth_revision
			  AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
			  AND u.state = 'active'
		)`, session.ID, session.User.ID, now).Scan(&valid); err != nil {
		return "", time.Time{}, fmt.Errorf("validate map filter session: %w", err)
	}
	if !valid {
		return "", time.Time{}, ErrUnauthenticated
	}
	memberships, err := queryMemberships(ctx, transaction, session.User.ID)
	if err != nil {
		return "", time.Time{}, err
	}
	authorized := make(map[string]struct{}, len(memberships))
	for _, membership := range memberships {
		authorized[membership.LibraryID] = struct{}{}
	}
	selected := requested
	if len(selected) == 0 {
		selected = make([]string, 0, len(memberships))
		for _, membership := range memberships {
			selected = append(selected, membership.LibraryID)
		}
	}
	if len(selected) > 1000 {
		return "", time.Time{}, fmt.Errorf("%w: select at most 1000 libraries for one map filter", ErrInvalidInput)
	}
	for _, libraryID := range selected {
		if _, ok := authorized[libraryID]; !ok {
			return "", time.Time{}, ErrForbidden
		}
	}
	if len(selected) == 0 {
		return "", time.Time{}, ErrForbidden
	}
	document, digest, _, _, err := canonicalMapFilterDocument(selected, selector)
	if err != nil {
		return "", time.Time{}, ErrInvalidInput
	}
	token, tokenHash, err := newOpaqueSecret()
	if err != nil {
		return "", time.Time{}, err
	}
	expiresAt := now.Add(repository.policy.MapFilterTTL)
	if expiresAt.After(session.AbsoluteExpiresAt) {
		expiresAt = session.AbsoluteExpiresAt
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.map_filter_tokens
			(token_hash, user_id, session_id, filter_document, filter_digest, created_at, expires_at)
		VALUES ($1, $2::uuid, $3::uuid, $4::jsonb, $5, $6, $7)`, tokenHash, session.User.ID,
		session.ID, document, digest, now, expiresAt); err != nil {
		return "", time.Time{}, fmt.Errorf("store map filter: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", time.Time{}, fmt.Errorf("commit map filter: %w", err)
	}
	return token, expiresAt, nil
}

// ResolveMapAccess implements places.AccessResolver and recomputes current
// memberships on every use, making revocation and precision changes immediate.
func (repository *Repository) ResolveMapAccess(ctx context.Context, token string) (places.Scope, error) {
	return repository.resolveMapAccess(ctx, token, "", "")
}

// ResolveResultMapAccess proves that the short-lived map filter belongs to
// the exact authenticated user and browser session that is creating a Places
// result. It deliberately reuses the ordinary map membership projection so
// membership revocation and location-precision changes remain immediate.
func (repository *Repository) ResolveResultMapAccess(ctx context.Context, token, userID, sessionID string) (places.Scope, error) {
	if !uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(userID))) ||
		!uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(sessionID))) {
		return places.Scope{}, places.ErrUnauthenticated
	}
	return repository.resolveMapAccess(ctx, token, userID, sessionID)
}

// ResolveResultMapAccessInTransaction is the publication-time counterpart of
// ResolveResultMapAccess. Places result creation invokes it inside its
// serializable transaction so a token/session/membership observation cannot be
// carried over a concurrent revoke or selector-authority change.
func (repository *Repository) ResolveResultMapAccessInTransaction(ctx context.Context, tx pgx.Tx, token, userID, sessionID string) (places.Scope, error) {
	if tx == nil || !uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(userID))) || !uuidPattern.MatchString(strings.ToLower(strings.TrimSpace(sessionID))) {
		return places.Scope{}, places.ErrUnauthenticated
	}
	return repository.resolveMapAccessWith(ctx, tx, token, userID, sessionID)
}

func (repository *Repository) resolveMapAccess(ctx context.Context, token, expectedUserID, expectedSessionID string) (places.Scope, error) {
	return repository.resolveMapAccessWith(ctx, repository.pool, token, expectedUserID, expectedSessionID)
}

type mapAccessQuerier interface {
	membershipQuerier
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (repository *Repository) resolveMapAccessWith(ctx context.Context, querier mapAccessQuerier, token, expectedUserID, expectedSessionID string) (places.Scope, error) {
	if !validOpaqueSecret(token) {
		return places.Scope{}, places.ErrUnauthenticated
	}
	now := repository.now().UTC()
	var userID string
	var documentBytes []byte
	var filterDigest string
	var authRevision int64
	query := `
		SELECT f.user_id::text, f.filter_document, f.filter_digest, u.auth_revision
		FROM carlina.map_filter_tokens AS f
		JOIN carlina.sessions AS s ON s.session_id = f.session_id AND s.user_id = f.user_id
		JOIN carlina.users AS u ON u.user_id = f.user_id
		WHERE f.token_hash = $1 AND f.revoked_at IS NULL AND f.expires_at > $2
		  AND s.revoked_at IS NULL AND s.idle_expires_at > $2 AND s.absolute_expires_at > $2
		  AND s.auth_revision = u.auth_revision AND u.state = 'active'`
	args := []any{hashSecret(token), now}
	if expectedUserID != "" {
		query += " AND f.user_id = $3::uuid AND f.session_id = $4::uuid"
		args = append(args, strings.ToLower(strings.TrimSpace(expectedUserID)), strings.ToLower(strings.TrimSpace(expectedSessionID)))
	}
	err := querier.QueryRow(ctx, query, args...).
		Scan(&userID, &documentBytes, &filterDigest, &authRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return places.Scope{}, places.ErrUnauthenticated
	}
	if err != nil {
		return places.Scope{}, fmt.Errorf("resolve map filter: %w", err)
	}
	libraryIDs, storedSelector, err := decodeStoredMapFilterDocument(documentBytes)
	if err != nil {
		return places.Scope{}, places.ErrUnauthenticated
	}
	_, semanticDigest, requested, selector, err := canonicalMapFilterDocument(libraryIDs, storedSelector)
	if err != nil || !mapFilterDigestMatches(filterDigest, semanticDigest) {
		return places.Scope{}, places.ErrUnauthenticated
	}
	selectorDigest := selector.Digest()
	if selectorDigest == "" {
		return places.Scope{}, places.ErrUnauthenticated
	}
	memberships, err := queryMemberships(ctx, querier, userID)
	if err != nil {
		return places.Scope{}, err
	}
	requestedSet := make(map[string]struct{}, len(requested))
	for _, libraryID := range requested {
		requestedSet[libraryID] = struct{}{}
	}
	access := make([]places.LibraryAccess, 0, len(requested))
	cacheMaterial := strings.Builder{}
	cacheMaterial.WriteString(filterDigest)
	cacheMaterial.WriteString(":" + selectorDigest)
	fmt.Fprintf(&cacheMaterial, ":%d", authRevision)
	for _, membership := range memberships {
		if _, ok := requestedSet[membership.LibraryID]; !ok {
			continue
		}
		if membership.LocationPrecision != places.PrecisionHidden {
			access = append(access, places.LibraryAccess{
				LibraryID: membership.LibraryID, Precision: membership.LocationPrecision,
			})
		}
		fmt.Fprintf(&cacheMaterial, ":%s:%s:%d", membership.LibraryID, membership.LocationPrecision, membership.Revision)
	}
	if len(access) == 0 {
		return places.Scope{}, places.ErrForbidden
	}
	epochDigest, err := currentMapCatalogEpochDigest(ctx, querier, userID, requested, selector.Descriptor().Features&(catalogpredicate.HasText|catalogpredicate.HasAnalysisTags) != 0)
	if err != nil {
		return places.Scope{}, err
	}
	cacheMaterial.WriteString(":" + epochDigest)
	cacheDigest := sha256.Sum256([]byte(cacheMaterial.String()))
	return places.Scope{
		CacheKey: hex.EncodeToString(cacheDigest[:]), UserID: userID, Selector: selector, SelectorDigest: selectorDigest,
		Libraries: access, CoarseGeohashLength: 5,
	}, nil
}

// currentMapCatalogEpochDigest is deliberately an over-fencing, category-free
// current projection. A map feature identity must rotate whenever any live
// catalogue authority that could affect its selector changes; retaining all
// selected-library generations is safer than trying to infer a narrower cache
// key from private predicate values in identity. Timeline still performs its
// own exact, feature-sensitive cursor authority binding in the page snapshot.
// Analysis generations enter text/model-tag selectors, preserving ordinary keys.
func currentMapCatalogEpochDigest(ctx context.Context, querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, userID string, libraryIDs []string, textActive bool) (string, error) {
	rows, err := querier.Query(ctx, `
		SELECT membership.library_id::text,
			COALESCE(capture_policy.generation, 0), COALESCE(correction.generation, 0), COALESCE(backfill.cursor_epoch, 0),
			COALESCE(taxonomy.generation, 0), COALESCE(tags.generation, 0),
			COALESCE(private_preference.generation, 0), COALESCE(library_preference.generation, 0),
			COALESCE(album.generation, 0), COALESCE(place.cursor_epoch, 0), COALESCE(analysis.generation, 0)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user ON gallery_user.user_id=membership.user_id AND gallery_user.state='active'
		LEFT JOIN carlina.capture_timezone_policy_states AS capture_policy ON capture_policy.library_id=membership.library_id
		LEFT JOIN carlina.capture_date_correction_library_states AS correction ON correction.library_id=membership.library_id
		LEFT JOIN carlina.capture_date_candidate_backfill_library_states AS backfill ON backfill.library_id=membership.library_id
		LEFT JOIN carlina.taxonomy_states AS taxonomy ON taxonomy.library_id=membership.library_id
		LEFT JOIN carlina.catalog_tag_projection_library_states AS tags ON tags.library_id=membership.library_id
		LEFT JOIN carlina.catalog_preference_projection_user_states AS private_preference
		  ON private_preference.library_id=membership.library_id AND private_preference.user_id=membership.user_id
		LEFT JOIN carlina.catalog_library_preference_projection_states AS library_preference ON library_preference.library_id=membership.library_id
		LEFT JOIN carlina.album_library_projection_states AS album ON album.library_id=membership.library_id
		LEFT JOIN carlina.places_result_library_states AS place ON place.library_id=membership.library_id
		LEFT JOIN carlina.library_analysis_projection_epochs AS analysis ON analysis.library_id=membership.library_id
		WHERE membership.user_id=$1::uuid AND membership.state='active'
		  AND membership.library_id::text = ANY($2::text[])
		ORDER BY membership.library_id`, userID, libraryIDs)
	if err != nil {
		return "", fmt.Errorf("read map catalogue epochs: %w", err)
	}
	defer rows.Close()
	parts := []string{"map-catalog-authority-v2", capturedate.EffectiveSelectorVersion}
	if textActive {
		parts = append(parts, "catalog-analysis-projection-scope-v1")
	}
	for rows.Next() {
		var libraryID string
		var generations [9]int64
		var analysisGeneration int64
		if err := rows.Scan(&libraryID, &generations[0], &generations[1], &generations[2], &generations[3], &generations[4], &generations[5], &generations[6], &generations[7], &generations[8], &analysisGeneration); err != nil {
			return "", fmt.Errorf("scan map catalogue epochs: %w", err)
		}
		parts = append(parts, libraryID)
		for _, generation := range generations {
			parts = append(parts, fmt.Sprintf("%d", generation))
		}
		if textActive {
			witness := catalogpredicate.TextAuthorityWitness{LibraryID: libraryID, AnalysisGeneration: analysisGeneration, TaxonomyGeneration: generations[3], TagGeneration: generations[4]}
			parts = append(parts, witness.DigestParts()...)
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate map catalogue epochs: %w", err)
	}
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:]), nil
}

type rowScanner interface {
	Scan(...any) error
}

func scanUser(row rowScanner) (User, error) {
	var user User
	var username, email pgtype.Text
	var disabledAt pgtype.Timestamptz
	err := row.Scan(&user.ID, &username, &user.DisplayName, &email, &user.State, &user.SystemRole,
		&user.AuthRevision, &user.CreatedAt, &user.UpdatedAt, &disabledAt)
	if err != nil {
		return User{}, err
	}
	if username.Valid {
		value := username.String
		user.Username = &value
	}
	if email.Valid {
		value := email.String
		user.Email = &value
	}
	if disabledAt.Valid {
		value := disabledAt.Time
		user.DisabledAt = &value
	}
	return user, nil
}

func scanCredentialUser(row rowScanner) (User, string, int, *time.Time, error) {
	var user User
	var username, email pgtype.Text
	var disabledAt, lockedUntil pgtype.Timestamptz
	var passwordHash string
	var failedAttempts int
	err := row.Scan(&user.ID, &username, &user.DisplayName, &email, &user.State, &user.SystemRole,
		&user.AuthRevision, &user.CreatedAt, &user.UpdatedAt, &disabledAt,
		&passwordHash, &failedAttempts, &lockedUntil)
	if err != nil {
		return User{}, "", 0, nil, err
	}
	if username.Valid {
		value := username.String
		user.Username = &value
	}
	if email.Valid {
		value := email.String
		user.Email = &value
	}
	if disabledAt.Valid {
		value := disabledAt.Time
		user.DisabledAt = &value
	}
	var locked *time.Time
	if lockedUntil.Valid {
		value := lockedUntil.Time
		locked = &value
	}
	return user, passwordHash, failedAttempts, locked, nil
}

func scanSession(row rowScanner) (Session, error) {
	var session Session
	var username, email pgtype.Text
	var disabledAt pgtype.Timestamptz
	err := row.Scan(&session.ID, &session.CSRFHash, &session.CreatedAt, &session.LastSeenAt,
		&session.IdleExpiresAt, &session.AbsoluteExpiresAt,
		&session.User.ID, &username, &session.User.DisplayName, &email, &session.User.State,
		&session.User.SystemRole, &session.User.AuthRevision, &session.User.CreatedAt,
		&session.User.UpdatedAt, &disabledAt)
	if err != nil {
		return Session{}, err
	}
	if username.Valid {
		value := username.String
		session.User.Username = &value
	}
	if email.Valid {
		value := email.String
		session.User.Email = &value
	}
	if disabledAt.Valid {
		value := disabledAt.Time
		session.User.DisabledAt = &value
	}
	return session, nil
}

func insertLocalUser(ctx context.Context, transaction pgx.Tx, username, displayName, email, role, passwordHash string) (User, error) {
	row := transaction.QueryRow(ctx, `
		WITH inserted AS (
			INSERT INTO carlina.users (username, display_name, email, system_role)
			VALUES ($1, $2, NULLIF($3, ''), $4)
			RETURNING user_id, username, display_name, email, state, system_role, auth_revision,
				created_at, updated_at, disabled_at
		), credential AS (
			INSERT INTO carlina.local_credentials (user_id, password_hash)
			SELECT user_id, $5 FROM inserted
		)
		SELECT user_id::text, username, display_name, email, state, system_role, auth_revision,
			created_at, updated_at, disabled_at
		FROM inserted`, username, displayName, email, role, passwordHash)
	user, err := scanUser(row)
	if err != nil {
		var postgresError *pgconn.PgError
		if errors.As(err, &postgresError) && postgresError.Code == "23505" {
			return User{}, ErrConflict
		}
		return User{}, fmt.Errorf("create local user: %w", err)
	}
	return user, nil
}

func normalizeUserInput(rawUsername, rawDisplayName, rawEmail string) (string, string, string, error) {
	username := strings.ToLower(strings.TrimSpace(rawUsername))
	displayName := strings.TrimSpace(rawDisplayName)
	email := strings.ToLower(strings.TrimSpace(rawEmail))
	if !usernamePattern.MatchString(username) {
		return "", "", "", fmt.Errorf("%w: username must match %s", ErrInvalidInput, usernamePattern.String())
	}
	if len(displayName) < 1 || len(displayName) > 200 {
		return "", "", "", fmt.Errorf("%w: display name must contain 1 to 200 characters", ErrInvalidInput)
	}
	if email != "" {
		if len(email) < 3 || len(email) > 320 || strings.Count(email, "@") != 1 || strings.ContainsAny(email, " \t\r\n") {
			return "", "", "", fmt.Errorf("%w: email address is invalid", ErrInvalidInput)
		}
		parts := strings.SplitN(email, "@", 2)
		if parts[0] == "" || !strings.Contains(parts[1], ".") || strings.HasPrefix(parts[1], ".") || strings.HasSuffix(parts[1], ".") {
			return "", "", "", fmt.Errorf("%w: email address is invalid", ErrInvalidInput)
		}
	}
	return username, displayName, email, nil
}

type membershipQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func queryMemberships(ctx context.Context, querier membershipQuerier, userID string) ([]Membership, error) {
	rows, err := querier.Query(ctx, `
		SELECT m.library_id::text, l.library_key, l.name, m.role, m.location_precision, m.membership_revision
		FROM carlina.library_memberships AS m
		JOIN carlina.libraries AS l ON l.library_id = m.library_id
		JOIN carlina.users AS u ON u.user_id = m.user_id
		WHERE m.user_id = $1::uuid AND m.state = 'active' AND u.state = 'active'
		ORDER BY l.name, m.library_id`, userID)
	if err != nil {
		return nil, fmt.Errorf("list library memberships: %w", err)
	}
	defer rows.Close()
	memberships := make([]Membership, 0)
	for rows.Next() {
		var membership Membership
		if err := rows.Scan(&membership.LibraryID, &membership.LibraryKey, &membership.LibraryName,
			&membership.Role, &membership.LocationPrecision, &membership.Revision); err != nil {
			return nil, fmt.Errorf("scan library membership: %w", err)
		}
		memberships = append(memberships, membership)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list library memberships: %w", err)
	}
	return memberships, nil
}

type adminQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (repository *Repository) requireAdmin(ctx context.Context, querier adminQuerier, actorUserID string) error {
	if !uuidPattern.MatchString(actorUserID) {
		return ErrForbidden
	}
	var authorized bool
	if err := querier.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.users
			WHERE user_id = $1::uuid AND state = 'active' AND system_role = 'admin'
		)`, actorUserID).Scan(&authorized); err != nil {
		return fmt.Errorf("authorize administrator: %w", err)
	}
	if !authorized {
		return ErrForbidden
	}
	return nil
}

func (repository *Repository) requireAdminLocked(ctx context.Context, transaction pgx.Tx, actorUserID string) error {
	if !uuidPattern.MatchString(actorUserID) {
		return ErrForbidden
	}
	var state, role string
	err := transaction.QueryRow(ctx, `
		SELECT state, system_role
		FROM carlina.users
		WHERE user_id = $1::uuid
		FOR SHARE`, actorUserID).Scan(&state, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("authorize administrator: %w", err)
	}
	if state != "active" || role != SystemRoleAdmin {
		return ErrForbidden
	}
	return nil
}

// lockCanonicalNextcloudSourceBindings takes the first mutable source-domain
// lock for membership and user revocation. Publication locks the canonical
// binding before it share-locks source-owner and membership authority rows;
// source-grant state changes invoke a trigger that updates that binding. This
// order therefore prevents a revocation from holding authority while waiting
// on publication's binding lock. A nil library ID covers every affected grant
// for a disabled user; a non-nil ID narrows membership revocation to one
// library. The ordered row scan keeps multi-grant revocations deterministic.
func lockCanonicalNextcloudSourceBindings(ctx context.Context, transaction pgx.Tx,
	userID string, libraryID *string,
) error {
	var libraryScope any
	if libraryID != nil {
		libraryScope = *libraryID
	}
	rows, err := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		 AND source_grant.source_grant_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = source_grant.connector_account_id
		WHERE connector.user_id = $1::uuid
		  AND source_grant.state IN ('active', 'inaccessible')
		  AND ($2::uuid IS NULL OR source_grant.library_id = $2::uuid)
		  AND binding.kind = 'nextcloud_dav'
		ORDER BY binding.source_binding_id
		FOR UPDATE OF binding
	`, userID, libraryScope)
	if err != nil {
		return fmt.Errorf("lock canonical Nextcloud source bindings for revocation: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var bindingID string
		if err := rows.Scan(&bindingID); err != nil {
			return fmt.Errorf("scan canonical Nextcloud source binding lock: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate canonical Nextcloud source binding locks: %w", err)
	}
	return nil
}

func normalizeLibraryIDs(raw []string) ([]string, error) {
	if len(raw) > 1000 {
		return nil, fmt.Errorf("%w: at most 1000 libraries may be selected", ErrInvalidInput)
	}
	seen := make(map[string]struct{}, len(raw))
	normalized := make([]string, 0, len(raw))
	for _, value := range raw {
		libraryID := strings.ToLower(strings.TrimSpace(value))
		if !uuidPattern.MatchString(libraryID) {
			return nil, fmt.Errorf("%w: invalid library identity", ErrInvalidInput)
		}
		if _, duplicate := seen[libraryID]; duplicate {
			continue
		}
		seen[libraryID] = struct{}{}
		normalized = append(normalized, libraryID)
	}
	sort.Strings(normalized)
	return normalized, nil
}

func insertAudit(ctx context.Context, transaction pgx.Tx, actorUserID, actorSessionID, eventType,
	subjectType, subjectID, outcome, requestID string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode audit details: %w", err)
	}
	_, err = transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events
			(actor_user_id, actor_session_id, event_type, subject_type, subject_id, outcome, request_id, details)
		VALUES (NULLIF($1, '')::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6, NULLIF($7, ''), $8::jsonb)`,
		actorUserID, actorSessionID, eventType, subjectType, subjectID, outcome, requestID, document)
	if err != nil {
		return fmt.Errorf("write identity audit event: %w", err)
	}
	return nil
}
