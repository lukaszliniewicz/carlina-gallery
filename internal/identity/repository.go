package identity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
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
	guesses                 guesses
	credentialCipher        *CredentialCipher
	managedOriginalStoreKey string
	previewStoreKey         string
}

type RepositoryOptions struct {
	CredentialCipher *CredentialCipher
	// ManagedOriginalStoreKey and PreviewStoreKey are trusted process
	// configuration for the fixed initial Photos library. They are never
	// browser inputs or API response fields.
	ManagedOriginalStoreKey string
	PreviewStoreKey         string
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
		passwordSlots: make(chan struct{}, policy.PasswordConcurrency), credentialCipher: options.CredentialCipher,
		managedOriginalStoreKey: strings.TrimSpace(options.ManagedOriginalStoreKey),
		previewStoreKey:         strings.TrimSpace(options.PreviewStoreKey),
	}, nil
}

// mostFailures is where the count of wrong passwords stops. The limit from which
// people wait is at most half of that, so that each wait can be longer than the last.
const mostFailures = 100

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
	if policy.LoginFailureLimit < 2 || policy.LoginFailureLimit > mostFailures/2 {
		return fmt.Errorf("login failure limit must be between 2 and %d", mostFailures/2)
	}
	if policy.LoginLockDuration < time.Minute || policy.LoginLockDuration > 24*time.Hour {
		return fmt.Errorf("login lock duration must be between one minute and 24 hours")
	}
	return nil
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
	clientLabel = normalizeClientLabel(clientLabel)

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

	if user.State != "active" {
		_, _ = repository.passwords.Verify(password, repository.dummyHash)
		return IssuedSession{}, ErrInvalidCredentials
	}
	if err := repository.checkPassword(ctx, transaction, localCredential{
		userID: user.ID, passwordHash: passwordHash, failedAttempts: failedAttempts, lockedUntil: lockedUntil,
	}, password, requestID); err != nil {
		return IssuedSession{}, err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.local_credentials SET failed_attempts = 0, locked_until = NULL
		WHERE user_id = $1::uuid`, user.ID); err != nil {
		return IssuedSession{}, fmt.Errorf("reset authentication failures: %w", err)
	}
	issued, err := repository.insertSession(ctx, transaction, user, clientLabel, repository.now().UTC())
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
		  AND c.user_id = $1::uuid AND g.state = 'active'`, targetUserID, now); err != nil {
		return fmt.Errorf("revoke disabled user source grants: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects AS o
		SET state = 'missing', missing_at = $2, updated_at = $2
		FROM carlina.connector_accounts AS c
		WHERE o.connector_account_id = c.connector_account_id
		  AND c.user_id = $1::uuid AND o.state = 'active'`, targetUserID, now); err != nil {
		return fmt.Errorf("hide disabled user source objects: %w", err)
	}
	if err := refreshNextcloudPhotos(ctx, transaction, targetUserID, ""); err != nil {
		return err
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
		  AND source_grant.state = 'active'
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
