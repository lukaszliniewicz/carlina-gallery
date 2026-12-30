package identity

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Accounts changes passwords and says where somebody is signed in.
type Accounts interface {
	// ChangePassword needs the present password, signs out all other devices, and
	// ends the keys of programs.
	ChangePassword(ctx context.Context, session Session, present, next []byte, requestID string) error
	// SetPassword is for an administrator when somebody has forgotten theirs. It
	// signs that person out everywhere, and ends the keys of their programs.
	SetPassword(ctx context.Context, session Session, userID string, next []byte, requestID string) error
	EnableUser(ctx context.Context, session Session, userID, requestID string) error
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

// guess is how often somebody who is signed in has got the present password wrong,
// and until when they wait for the next try.
type guess struct {
	failed int
	last   time.Time
	until  time.Time
}

// guesses counts wrong passwords by session, apart from those on the sign-in page.
// Otherwise somebody who tries passwords there could keep a person from choosing
// another one.
type guesses struct {
	mutex sync.Mutex
	of    map[string]guess
}

func (guesses *guesses) wait(sessionID string, now time.Time) bool {
	guesses.mutex.Lock()
	defer guesses.mutex.Unlock()
	return now.Before(guesses.of[sessionID].until)
}

func (guesses *guesses) wrong(sessionID string, now time.Time, policy SessionPolicy) {
	guesses.mutex.Lock()
	defer guesses.mutex.Unlock()
	maps.DeleteFunc(guesses.of, func(_ string, old guess) bool { return now.Sub(old.last) > 24*time.Hour })
	if guesses.of == nil {
		guesses.of = map[string]guess{}
	}
	made := guesses.of[sessionID]
	made.failed, made.last = made.failed+1, now
	if until := policy.lockedAfter(made.failed, now); until != nil {
		made.until = *until
	}
	guesses.of[sessionID] = made
}

// lockedAfter says until when nobody can try again after so many wrong passwords.
// After the first few, each further one makes everybody wait longer, up to a limit
// that is short enough so that nobody can lock somebody else out.
func (policy SessionPolicy) lockedAfter(failed int, now time.Time) *time.Time {
	more := failed - policy.LoginFailureLimit
	if more < 0 {
		return nil
	}
	until := now.Add(min(time.Second<<min(more, 30), policy.LoginLockDuration))
	return &until
}

// localCredential is what is needed to check a password. Its row is locked.
type localCredential struct {
	userID         string
	passwordHash   string
	failedAttempts int
	lockedUntil    *time.Time
}

// checkPassword is for the sign-in page. It counts wrong passwords, and commits the
// transaction after one.
func (repository *Repository) checkPassword(ctx context.Context, transaction pgx.Tx, credential localCredential,
	password []byte, requestID string) error {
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
	failed := min(credential.failedAttempts+1, mostFailures)
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.local_credentials SET failed_attempts = $2, locked_until = $3
		WHERE user_id = $1::uuid`, credential.userID, failed, repository.policy.lockedAfter(failed, now)); err != nil {
		return fmt.Errorf("record a wrong password: %w", err)
	}
	return denyPassword(ctx, transaction, credential.userID, "identity.login", requestID)
}

// denyPassword writes down that a password was wrong.
func denyPassword(ctx context.Context, transaction pgx.Tx, userID, event, requestID string) error {
	if err := insertAudit(ctx, transaction, userID, "", event, "user", userID,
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
		var hash string
		err := transaction.QueryRow(ctx, `
			SELECT c.password_hash
			FROM carlina.users AS u
			JOIN carlina.local_credentials AS c ON c.user_id = u.user_id
			WHERE u.user_id = $1::uuid AND u.state = 'active'
			FOR UPDATE OF u, c`, session.User.ID).Scan(&hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnauthenticated
		}
		if err != nil {
			return fmt.Errorf("load the password to change: %w", err)
		}
		if err := repository.holdSession(ctx, transaction, session); err != nil {
			return err
		}
		now := repository.now().UTC()
		if repository.guesses.wait(session.ID, now) {
			return ErrInvalidCredentials
		}
		matched, err := repository.passwords.Verify(present, hash)
		if err != nil {
			return fmt.Errorf("verify stored local credential: %w", err)
		}
		if !matched {
			repository.guesses.wrong(session.ID, now, repository.policy)
			return denyPassword(ctx, transaction, session.User.ID, "identity.password_changed", requestID)
		}
		return repository.replacePassword(ctx, transaction, session.User.ID, next, session, requestID)
	})
}

// holdSession checks that a session is still there, and keeps it so until the end
// of the transaction. Its request may have waited since the gallery let it in. The
// account of the person is locked first, as it is when somebody signs in or out.
func (repository *Repository) holdSession(ctx context.Context, transaction pgx.Tx, session Session) error {
	var live bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id AND u.auth_revision = s.auth_revision
		WHERE s.session_id = NULLIF($1, '')::uuid AND s.user_id = $2::uuid AND u.state = 'active'
		  AND s.revoked_at IS NULL AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
		FOR SHARE OF u, s`, session.ID, session.User.ID, repository.now().UTC()).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("check the session: %w", err)
	}
	return nil
}

// requireAdminSession is for what an administrator does in the browser.
func (repository *Repository) requireAdminSession(ctx context.Context, transaction pgx.Tx, session Session) error {
	if err := repository.requireAdminLocked(ctx, transaction, session.User.ID); err != nil {
		return err
	}
	return repository.holdSession(ctx, transaction, session)
}

// requireAdminFor is requireAdminSession for a change of somebody's account. Two
// administrators can do that to each other at the same moment, so it locks both
// accounts, always in the same order.
func (repository *Repository) requireAdminFor(ctx context.Context, transaction pgx.Tx, session Session, userID string) error {
	if _, err := transaction.Exec(ctx, `
		SELECT FROM carlina.users WHERE user_id IN ($1::uuid, $2::uuid) ORDER BY user_id FOR NO KEY UPDATE`, session.User.ID, userID); err != nil {
		return fmt.Errorf("lock both accounts: %w", err)
	}
	return repository.requireAdminSession(ctx, transaction, session)
}

func (repository *Repository) SetPassword(ctx context.Context, session Session, userID string, next []byte, requestID string) error {
	if !uuidPattern.MatchString(session.User.ID) || !uuidPattern.MatchString(userID) {
		return ErrInvalidInput
	}
	if session.User.ID == userID {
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
		if err := repository.requireAdminFor(ctx, transaction, session, userID); err != nil {
			return err
		}
		return repository.replacePassword(ctx, transaction, userID, next, session, requestID)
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
	if _, err := endSessions(ctx, transaction, userID, "", "", by.ID, "password_changed"); err != nil {
		return err
	}
	return insertAudit(ctx, transaction, by.User.ID, by.ID, "identity.password_changed", "user", userID,
		"success", requestID, map[string]any{})
}

// EnableUser lets somebody sign in again. Everything they had is still there.
func (repository *Repository) EnableUser(ctx context.Context, session Session, userID, requestID string) error {
	if !uuidPattern.MatchString(session.User.ID) || !uuidPattern.MatchString(userID) {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.requireAdminFor(ctx, transaction, session, userID); err != nil {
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
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.user_enabled", "user", userID,
			"success", requestID, map[string]any{})
	})
}

func (repository *Repository) Devices(ctx context.Context, session Session) ([]Device, error) {
	rows, _ := repository.pool.Query(ctx, `
		SELECT s.session_id::text, COALESCE(s.client_label, ''), s.created_at, s.last_seen_at, s.session_id = $2::uuid
		FROM carlina.sessions AS s
		JOIN carlina.users AS u ON u.user_id = s.user_id AND u.auth_revision = s.auth_revision
		WHERE s.user_id = $1::uuid AND s.kind = 'browser' AND s.revoked_at IS NULL AND s.idle_expires_at > $3 AND s.absolute_expires_at > $3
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
		// Two devices can sign each other out at the same moment.
		if _, err := transaction.Exec(ctx, `SELECT FROM carlina.users WHERE user_id = $1::uuid FOR UPDATE`, session.User.ID); err != nil {
			return fmt.Errorf("lock the account: %w", err)
		}
		if err := repository.holdSession(ctx, transaction, session); err != nil {
			return err
		}
		ended, err := endSessions(ctx, transaction, session.User.ID, "browser", deviceID, kept, "signed_out_elsewhere")
		if err != nil || ended == 0 {
			return err // a device that is signed out already is what the person wants
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.devices_signed_out", "user", session.User.ID,
			"success", requestID, map[string]any{"sessions": ended})
	})
}

// endSessions ends one session of a person, or all but one, or all, of one kind or
// of both.
func endSessions(ctx context.Context, transaction pgx.Tx, userID, kind, only, except, reason string) (int64, error) {
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.sessions
		SET revoked_at = clock_timestamp(), revocation_reason = $5
		WHERE user_id = $1::uuid AND revoked_at IS NULL AND ($2 = '' OR kind = $2)
		  AND ($3 = '' OR session_id::text = $3) AND session_id::text <> $4`, userID, kind, only, except, reason)
	if err != nil {
		return 0, fmt.Errorf("end sessions: %w", err)
	}
	return result.RowsAffected(), nil
}
