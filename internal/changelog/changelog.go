// Package changelog remembers what programs change in the name of a person, what people
// themselves do with files, and what takes it back.
//
// Whoever changes something for a program writes the entry in the same transaction,
// so there is no change without one. Package changelist reads them.
package changelog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
)

var (
	// ErrEnded is the answer to a program whose key has ended in the meantime.
	ErrEnded = errors.New("the key of the program has ended")

	// ErrChangedSince says that nothing of a change can be taken back.
	ErrChangedSince = errors.New("nothing of this can be taken back, because it has been changed or taken back since")
)

// samples is how many photos an entry shows.
const samples = 3

// Actor is who changes something.
type Actor struct {
	UserID string
	// SessionID is the session of a person in a browser. For a program it is empty.
	SessionID string
	// ProgramID is the program that does it for them, or nothing for a person in a browser.
	ProgramID string
}

// Kinds of things that an entry is about. A Folder is one more.
const (
	Photos      = "photos"
	Album       = "album"
	Person      = "person"
	Tag         = "tag"
	Description = "description"
	Setting     = "setting"
)

// Entry is a change with its way back.
type Entry struct {
	ID    string
	About string
	// Change is what the page shows.
	Change any
	// Photos are those that have changed.
	Photos []string
	Undo   []Step
	// LastStep is that of an entry from the log. More can come while the program goes on.
	LastStep int64
}

// Step takes a part of a change back.
type Step struct {
	// Number is that of a step from the log.
	Number int64
	Photos []string
	// LeftAs has a Hash of what the program has made of each photo, or is empty if
	// that does not matter.
	LeftAs []int64
	Change json.RawMessage
}

// Hash stands for what something is like.
func Hash(value any) int64 {
	text, _ := json.Marshal(value) // whoever calls this has numbers, texts and lists of them
	sum := sha256.Sum256(text)
	return int64(binary.BigEndian.Uint64(sum[:8])) //nolint:gosec // any number is as good
}

// Hold makes sure that a person stays signed in, or that the key of their program works,
// until the end of the transaction. It comes before all other locks.
func Hold(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	if actor.ProgramID == "" {
		return access.RequireSession(ctx, transaction, actor.UserID, actor.SessionID)
	}
	var live bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.sessions AS session JOIN carlina.users AS person ON person.user_id = session.user_id
		WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid AND session.kind = 'program' AND session.revoked_at IS NULL
		  AND session.auth_revision = person.auth_revision AND person.state = 'active' AND session.absolute_expires_at > clock_timestamp()
		FOR SHARE OF person, session`, actor.ProgramID, actor.UserID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEnded
	}
	return err
}

// Write adds an entry, or more photos to the one with the same ID.
func Write(ctx context.Context, transaction pgx.Tx, actor Actor, entry Entry) error {
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.change_log AS entry (change_id, session_id, user_id, about, change, photos, sample)
		VALUES (COALESCE(NULLIF($1, '')::uuid, gen_random_uuid()), NULLIF($2, '')::uuid, $3::uuid, $4, $5, $6, $7::uuid[])
		ON CONFLICT (change_id) DO UPDATE SET photos = entry.photos + excluded.photos, sample = (entry.sample || excluded.sample)[1:$8]
		RETURNING change_id::text`,
		entry.ID, actor.ProgramID, actor.UserID, entry.About, entry.Change, len(entry.Photos),
		append([]string{}, entry.Photos[:min(len(entry.Photos), samples)]...), samples).Scan(&entry.ID); err != nil {
		return fmt.Errorf("log a change: %w", err)
	}
	if _, err := transaction.CopyFrom(ctx, pgx.Identifier{"carlina", "change_log_undo"}, []string{"change_id", "photos", "left_as", "change"},
		pgx.CopyFromSlice(len(entry.Undo), func(index int) ([]any, error) {
			step := entry.Undo[index]
			return []any{entry.ID, step.Photos, step.LeftAs, step.Change}, nil
		})); err != nil {
		return fmt.Errorf("log how to take a change back: %w", err)
	}
	return nil
}

// Note writes down what a program has "created", "changed", "deleted" or "ignored" where
// there is no way back. For the session of a browser it does nothing.
func Note(ctx context.Context, transaction pgx.Tx, userID, sessionID, about, what, name string) error {
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.change_log (session_id, user_id, about, change, photos, sample)
		SELECT session_id, $2::uuid, $3, jsonb_build_object('what', $4::text, 'name', $5::text), 0, '{}' FROM carlina.programs WHERE session_id = $1::uuid`,
		sessionID, userID, about, what, name); err != nil {
		return fmt.Errorf("log a change: %w", err)
	}
	return nil
}

// TakenBack says that photos of a step are as they were before, in the transaction that
// does that. If another request has been faster, it returns ErrChangedSince: a person may
// have chosen the same as the program since then, and nothing is taken back twice.
func TakenBack(ctx context.Context, transaction pgx.Tx, id string, step int64, photos []string) error {
	taken, err := transaction.Exec(ctx, `
		UPDATE carlina.change_log_undo AS part SET (photos, left_as) = (
			SELECT COALESCE(array_agg(given.photo ORDER BY given.position), '{}'),
				array_agg(given.left_as ORDER BY given.position) FILTER (WHERE given.left_as IS NOT NULL)
			FROM unnest(part.photos, part.left_as) WITH ORDINALITY AS given (photo, left_as, position)
			WHERE given.photo <> ALL ($3::uuid[]))
		WHERE part.change_id = $1::uuid AND part.step = $2
		  AND (SELECT count(*) FROM unnest(part.photos) AS photo WHERE photo = ANY ($3::uuid[])) = cardinality($3::uuid[])`, id, step, photos)
	if err != nil {
		return fmt.Errorf("log that photos were taken back: %w", err)
	}
	if taken.RowsAffected() == 0 {
		return ErrChangedSince
	}
	return nil
}

// DoneOnce is Done in the transaction that takes a change back. If another request has
// been faster, it returns ErrChangedSince.
func DoneOnce(ctx context.Context, transaction pgx.Tx, entry Entry) error {
	var waiting bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.change_log_undo WHERE change_id = $1::uuid AND step <= $2)`, entry.ID, entry.LastStep).Scan(&waiting); err != nil {
		return fmt.Errorf("look whether a change was taken back: %w", err)
	}
	if !waiting {
		return ErrChangedSince
	}
	return Done(ctx, transaction, entry)
}

// Done says that a change from the log has been taken back.
func Done(ctx context.Context, database interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}, entry Entry) error {
	if _, err := database.Exec(ctx, `
		WITH steps AS (DELETE FROM carlina.change_log_undo WHERE change_id = $1::uuid AND step <= $2)
		UPDATE carlina.change_log SET undone_at = clock_timestamp() WHERE change_id = $1::uuid`, entry.ID, entry.LastStep); err != nil {
		return fmt.Errorf("log that a change was taken back: %w", err)
	}
	return nil
}

// SetRefused completes an entry with the number of photos that were refused.
func SetRefused(ctx context.Context, pool *pgxpool.Pool, id string, number int) error {
	_, err := pool.Exec(ctx, `UPDATE carlina.change_log SET refused = $2 WHERE change_id = $1::uuid`, id, number)
	return err
}
