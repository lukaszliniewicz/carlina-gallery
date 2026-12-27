package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Accounts changes passwords and says where somebody is signed in.
type Accounts interface {
	// ChangePassword needs the present password, and signs out all other devices.
	ChangePassword(ctx context.Context, session Session, present, next []byte, requestID string) error
	// SetPassword is for an administrator when somebody has forgotten theirs. It
	// signs that person out everywhere.
	SetPassword(ctx context.Context, actorUserID, userID string, next []byte, requestID string) error
	EnableUser(ctx context.Context, actorUserID, userID, requestID string) error
	Devices(ctx context.Context, session Session) ([]Device, error)
	// SignOut ends one session of the same person, or all others without an ID.
	SignOut(ctx context.Context, session Session, deviceID, requestID string) error
}

// Device is a browser in which somebody is signed in.
type Device struct {
	ID string `json:"id"`
	// Browser is what the browser said about itself when the person signed in.
	Browser  string    `json:"browser"`
	SignedIn time.Time `json:"signed_in"`
	LastSeen time.Time `json:"last_seen"`
	Current  bool      `json:"current"`
}

// localCredential is what is needed to check a password. Its row is locked.
type localCredential struct {
	userID         string
	passwordHash   string
	failedAttempts int
	lockedUntil    *time.Time
}

// checkPassword counts wrong passwords, and commits the transaction after one.
// After the first few, each further one makes everybody wait longer, up to a
// limit that is short enough so that nobody can lock somebody else out.
func (repository *Repository) checkPassword(ctx context.Context, transaction pgx.Tx, credential localCredential,
	password []byte, event, requestID string) error {
	matched, err := repository.passwords.Verify(password, credential.passwordHash)
	if err != nil {
		return fmt.Errorf("verify stored local credential: %w", err)
	}
	now := repository.now().UTC()
	if credential.lockedUntil != nil && now.Before(*credential.lockedUntil) {
		return ErrInvalidCredentials
	}
	if matched {
		return nil
	}
	failed := min(credential.failedAttempts+1, 100)
	var lockedUntil *time.Time
	if more := failed - repository.policy.LoginFailureLimit; more >= 0 {
		until := now.Add(min(time.Second<<min(more, 30), repository.policy.LoginLockDuration))
		lockedUntil = &until
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.local_credentials SET failed_attempts = $2, locked_until = $3
		WHERE user_id = $1::uuid`, credential.userID, failed, lockedUntil); err != nil {
		return fmt.Errorf("record a wrong password: %w", err)
	}
	if err := insertAudit(ctx, transaction, credential.userID, "", event, "user", credential.userID,
		"denied", requestID, map[string]any{"method": "local"}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit a wrong password: %w", err)
	}
	return ErrInvalidCredentials
}

func (repository *Repository) ChangePassword(ctx context.Context, session Session, present, next []byte, requestID string) error {
	if err := ValidatePassword(next); err != nil {
		return err
	}
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		credential := localCredential{userID: session.User.ID}
		err := transaction.QueryRow(ctx, `
			SELECT c.password_hash, c.failed_attempts, c.locked_until
			FROM carlina.users AS u
			JOIN carlina.local_credentials AS c ON c.user_id = u.user_id
			WHERE u.user_id = $1::uuid AND u.state = 'active'
			FOR UPDATE OF u, c`, session.User.ID).Scan(&credential.passwordHash, &credential.failedAttempts, &credential.lockedUntil)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnauthenticated
		}
		if err != nil {
			return fmt.Errorf("load the password to change: %w", err)
		}
		if err := repository.checkPassword(ctx, transaction, credential, present, "identity.password_changed", requestID); err != nil {
			return err
		}
		return repository.replacePassword(ctx, transaction, session.User.ID, next, session, requestID)
	})
}

func (repository *Repository) SetPassword(ctx context.Context, actorUserID, userID string, next []byte, requestID string) error {
	if !uuidPattern.MatchString(actorUserID) || !uuidPattern.MatchString(userID) {
		return ErrInvalidInput
	}
	if actorUserID == userID {
		return fmt.Errorf("%w: your own password needs the present one", ErrForbidden)
	}
	if err := ValidatePassword(next); err != nil {
		return err
	}
	release, err := repository.acquirePasswordSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.requireAdminLocked(ctx, transaction, actorUserID); err != nil {
			return err
		}
		return repository.replacePassword(ctx, transaction, userID, next, Session{User: User{ID: actorUserID}}, requestID)
	})
}

// ResetPassword is for the command line, when no administrator can sign in.
func (repository *Repository) ResetPassword(ctx context.Context, username string, next []byte, requestID string) error {
	if err := ValidatePassword(next); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		var userID string
		err := transaction.QueryRow(ctx, `
			SELECT user_id::text FROM carlina.users WHERE username = $1 AND state = 'active'`,
			strings.ToLower(strings.TrimSpace(username))).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: there is no active account with this username", ErrInvalidInput)
		}
		if err != nil {
			return fmt.Errorf("find the account: %w", err)
		}
		return repository.replacePassword(ctx, transaction, userID, next, Session{}, requestID)
	})
}

// replacePassword ends all sessions of the person but the one that asks for it.
func (repository *Repository) replacePassword(ctx context.Context, transaction pgx.Tx, userID string, next []byte,
	by Session, requestID string) error {
	hash, err := repository.passwords.Hash(next)
	if err != nil {
		return err
	}
	// The user comes first, as it does when somebody signs in.
	if _, err := transaction.Exec(ctx, `SELECT FROM carlina.users WHERE user_id = $1::uuid FOR UPDATE`, userID); err != nil {
		return fmt.Errorf("lock the account: %w", err)
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.local_credentials
		SET password_hash = $2, failed_attempts = 0, locked_until = NULL, password_changed_at = clock_timestamp()
		WHERE user_id = $1::uuid`, userID, hash)
	if err != nil {
		return fmt.Errorf("save the new password: %w", err)
	}
	if result.RowsAffected() == 0 {
		return ErrConflict
	}
	if _, err := endSessions(ctx, transaction, userID, "", by.ID, "password_changed"); err != nil {
		return err
	}
	return insertAudit(ctx, transaction, by.User.ID, by.ID, "identity.password_changed", "user", userID,
		"success", requestID, map[string]any{})
}

// EnableUser lets somebody sign in again. Access to libraries and connected
// accounts ended with the account, and have to be given and made anew.
func (repository *Repository) EnableUser(ctx context.Context, actorUserID, userID, requestID string) error {
	if !uuidPattern.MatchString(actorUserID) || !uuidPattern.MatchString(userID) {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.requireAdminLocked(ctx, transaction, actorUserID); err != nil {
			return err
		}
		result, err := transaction.Exec(ctx, `
			UPDATE carlina.users
			SET state = 'active', auth_revision = auth_revision + 1, updated_at = clock_timestamp(), disabled_at = NULL
			WHERE user_id = $1::uuid AND state = 'disabled'`, userID)
		if err != nil {
			return fmt.Errorf("enable user: %w", err)
		}
		if result.RowsAffected() == 0 {
			return ErrConflict
		}
		return insertAudit(ctx, transaction, actorUserID, "", "identity.user_enabled", "user", userID,
			"success", requestID, map[string]any{})
	})
}

func (repository *Repository) Devices(ctx context.Context, session Session) ([]Device, error) {
	rows, _ := repository.pool.Query(ctx, `
		SELECT s.session_id::text, COALESCE(s.client_label, ''), s.created_at, s.last_seen_at, s.session_id = $2::uuid
		FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id AND u.auth_revision = s.auth_revision
		WHERE s.user_id = $1::uuid AND s.revoked_at IS NULL AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
		ORDER BY s.session_id = $2::uuid DESC, s.last_seen_at DESC, s.session_id`, session.User.ID, session.ID, repository.now().UTC())
	devices, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Device])
	if err != nil {
		return nil, fmt.Errorf("list the devices of a person: %w", err)
	}
	return devices, nil
}

func (repository *Repository) SignOut(ctx context.Context, session Session, deviceID, requestID string) error {
	if deviceID != "" && !uuidPattern.MatchString(deviceID) {
		return ErrInvalidInput
	}
	kept := session.ID
	if deviceID != "" {
		kept = ""
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		ended, err := endSessions(ctx, transaction, session.User.ID, deviceID, kept, "signed_out_elsewhere")
		if err != nil || ended == 0 {
			return err // a device that is signed out already is what the person wants
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.devices_signed_out", "user", session.User.ID,
			"success", requestID, map[string]any{"sessions": ended})
	})
}

// endSessions ends one session of a person, or all but one, or all.
func endSessions(ctx context.Context, transaction pgx.Tx, userID, only, except, reason string) (int64, error) {
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.sessions
		SET revoked_at = clock_timestamp(), revocation_reason = $4
		WHERE user_id = $1::uuid AND revoked_at IS NULL
		  AND ($2 = '' OR session_id::text = $2) AND session_id::text <> $3`, userID, only, except, reason)
	if err != nil {
		return 0, fmt.Errorf("end sessions: %w", err)
	}
	return result.RowsAffected(), nil
}
