package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Scope is something that a person lets a program do. It never gives more than the
// person has.
type Scope string

const (
	ScopeView       Scope = "view"
	ScopePictures   Scope = "pictures"
	ScopeOriginals  Scope = "originals"
	ScopeOrganise   Scope = "organise"
	ScopeCorrect    Scope = "correct"
	ScopeFiles      Scope = "files"
	ScopeTagList    Scope = "taglist"
	ScopeDescribe   Scope = "describe"
	ScopeQueue      Scope = "queue"
	ScopeImportRead Scope = "import.read"
	ScopeImport     Scope = "import"
	ScopeAdminRead  Scope = "admin.read"
	ScopeAdmin      Scope = "admin"
)

// Scopes are all of them.
var Scopes = []Scope{
	ScopeView, ScopePictures, ScopeOriginals, ScopeOrganise, ScopeCorrect, ScopeFiles, ScopeTagList,
	ScopeDescribe, ScopeQueue, ScopeImportRead, ScopeImport, ScopeAdminRead, ScopeAdmin,
}

const (
	// KeyPrefix begins every key, so that people and scanners for secrets
	// recognise one.
	KeyPrefix = "cg_"

	usualKeyDays   = 90
	maximumKeyDays = 365
)

// Programs lets programs work with the gallery in the name of a person.
type Programs interface {
	Programs(ctx context.Context, session Session) ([]Program, error)
	// ConnectProgram returns the key as well, which nobody can see again. Without
	// a number of days it works for 90.
	ConnectProgram(ctx context.Context, session Session, name string, scopes []Scope, days int, requestID string) (Program, string, error)
	DisconnectProgram(ctx context.Context, session Session, id, requestID string) error
	// AllowPrograms says whether a person may connect programs. If not, the keys
	// that they have end.
	AllowPrograms(ctx context.Context, session Session, userID string, allowed bool, requestID string) error
	// ResolveKey is ResolveSession for a program, which says what it is.
	ResolveKey(ctx context.Context, key, client string) (Session, error)
}

// Program is something that works with the gallery in the name of a person.
type Program struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Scopes []Scope `json:"scopes"`
	// Client is what the program said about itself the last time.
	Client  string     `json:"client,omitempty"`
	Used    *time.Time `json:"used,omitempty"`
	Created time.Time  `json:"created"`
	Ends    time.Time  `json:"ends"`
}

func (repository *Repository) Programs(ctx context.Context, session Session) ([]Program, error) {
	rows, _ := repository.pool.Query(ctx, `
		SELECT s.session_id::text, p.name, p.scopes, COALESCE(s.client_label, ''), NULLIF(s.last_seen_at, s.created_at),
			s.created_at, LEAST(s.absolute_expires_at, s.revoked_at)
		FROM carlina.programs AS p JOIN carlina.sessions AS s USING (session_id)
		WHERE s.user_id = $1::uuid AND s.revocation_reason IS DISTINCT FROM 'disconnected'
		ORDER BY s.created_at DESC, s.session_id`, session.User.ID)
	programs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Program])
	if err != nil {
		return nil, fmt.Errorf("list the programs of a person: %w", err)
	}
	return programs, nil
}

func (repository *Repository) ConnectProgram(ctx context.Context, session Session, name string, scopes []Scope,
	days int, requestID string) (Program, string, error) {
	if days == 0 {
		days = usualKeyDays
	}
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 100 || days < 1 || days > maximumKeyDays {
		return Program{}, "", fmt.Errorf("%w: a program has a name of at most 100 characters, and a key for at most %d days", ErrInvalidInput, maximumKeyDays)
	}
	for _, scope := range scopes {
		if !slices.Contains(Scopes, scope) || session.User.SystemRole != SystemRoleAdmin && (scope == ScopeAdmin || scope == ScopeAdminRead) {
			return Program{}, "", fmt.Errorf("%w: you cannot allow %.40q", ErrInvalidInput, scope)
		}
	}
	if len(scopes) == 0 {
		return Program{}, "", fmt.Errorf("%w: say what the program may do", ErrInvalidInput)
	}
	secret, _, err := newOpaqueSecret()
	if err != nil {
		return Program{}, "", err
	}
	// Whoever changes something names the session with this hash. A program does not
	// need the secret, because no browser sends its key without being asked.
	_, csrfHash, err := newOpaqueSecret()
	if err != nil {
		return Program{}, "", err
	}
	key := KeyPrefix + secret
	now := repository.now().UTC().Truncate(time.Microsecond) // as the database keeps it
	program := Program{Name: name, Created: now, Ends: now.AddDate(0, 0, days)}
	// In the order of the list, each of them once.
	for _, scope := range Scopes {
		if slices.Contains(scopes, scope) {
			program.Scopes = append(program.Scopes, scope)
		}
	}
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		user, err := loadUserForSession(ctx, transaction, session.ID, session.User.ID, now)
		if err != nil {
			return err
		}
		if !user.Programs {
			return ErrForbidden
		}
		// A key does not end earlier because nobody uses it.
		if err := transaction.QueryRow(ctx, `
			WITH session AS (
				INSERT INTO carlina.sessions (kind, user_id, token_hash, csrf_hash, auth_revision, created_at, last_seen_at,
					rotated_at, idle_expires_at, absolute_expires_at)
				VALUES ('program', $1::uuid, $2, $3, $4, $5, $5, $5, $6, $6)
				RETURNING session_id
			)
			INSERT INTO carlina.programs (session_id, name, scopes) SELECT session_id, $7, $8 FROM session
			RETURNING session_id::text`, user.ID, hashSecret(key), csrfHash, user.AuthRevision, now, program.Ends, name, program.Scopes).
			Scan(&program.ID); err != nil {
			return fmt.Errorf("connect a program: %w", err)
		}
		return insertAudit(ctx, transaction, user.ID, session.ID, "identity.program_connected", "session", program.ID,
			"success", requestID, map[string]any{"scopes": program.Scopes, "days": days})
	})
	if err != nil {
		return Program{}, "", err
	}
	return program, key, nil
}

func (repository *Repository) DisconnectProgram(ctx context.Context, session Session, id, requestID string) error {
	if !uuidPattern.MatchString(id) {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if _, err := loadUserForSession(ctx, transaction, session.ID, session.User.ID, repository.now().UTC()); err != nil {
			return err
		}
		// One that has ended already goes from the list.
		result, err := transaction.Exec(ctx, `
			UPDATE carlina.sessions
			SET revoked_at = COALESCE(revoked_at, clock_timestamp()), revocation_reason = 'disconnected'
			WHERE session_id = $1::uuid AND user_id = $2::uuid AND kind = 'program'
			  AND revocation_reason IS DISTINCT FROM 'disconnected'`, id, session.User.ID)
		if err != nil {
			return fmt.Errorf("disconnect a program: %w", err)
		}
		if result.RowsAffected() == 0 {
			return nil // it is gone, as the person wants
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.program_disconnected", "session", id,
			"success", requestID, map[string]any{})
	})
}

func (repository *Repository) AllowPrograms(ctx context.Context, session Session, userID string, allowed bool, requestID string) error {
	if !uuidPattern.MatchString(session.User.ID) || !uuidPattern.MatchString(userID) {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.requireAdminFor(ctx, transaction, session, userID); err != nil {
			return err
		}
		var mayStill bool
		err := transaction.QueryRow(ctx, `
			UPDATE carlina.users AS u SET programs = $2, updated_at = clock_timestamp() WHERE user_id = $1::uuid
			RETURNING `+mayConnectPrograms, userID, allowed).Scan(&mayStill)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return fmt.Errorf("say who may connect programs: %w", err)
		}
		if !mayStill {
			if _, err := endSessions(ctx, transaction, userID, "program", "", "", "programs_not_allowed"); err != nil {
				return err
			}
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.programs_allowed", "user", userID,
			"success", requestID, map[string]any{"allowed": allowed})
	})
}

func (repository *Repository) ResolveKey(ctx context.Context, key, client string) (Session, error) {
	secret, found := strings.CutPrefix(key, KeyPrefix)
	if !found || !validOpaqueSecret(secret) {
		return Session{}, ErrUnauthenticated
	}
	now := repository.now().UTC()
	session, err := repository.resolve(ctx, "program", key, now)
	if err != nil {
		return Session{}, err
	}
	if session.LastSeenAt.After(session.CreatedAt) && now.Sub(session.LastSeenAt) < sessionTouchInterval {
		return session, nil
	}
	session.LastSeenAt = now
	if _, err := repository.pool.Exec(ctx, `
		UPDATE carlina.sessions SET last_seen_at = $2, client_label = COALESCE(NULLIF($3, ''), client_label)
		WHERE session_id = $1::uuid`, session.ID, now, normalizeClientLabel(client)); err != nil {
		return Session{}, fmt.Errorf("remember the last use of a key: %w", err)
	}
	return session, nil
}
