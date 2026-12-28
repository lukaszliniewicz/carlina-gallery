// Package changelog remembers what programs change in the name of a person, and what
// takes it back.
//
// Whoever changes something for a program writes the entry in the same transaction,
// so there is no change without one.
package changelog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

var (
	// ErrEnded is the answer to a program whose key has ended in the meantime.
	ErrEnded = errors.New("the key of the program has ended")

	// ErrChangedSince says that nothing of a change can be taken back.
	ErrChangedSince = errors.New("nothing of this can be taken back, because it has been changed or taken back since")
)

const (
	pageSize = 50
	samples  = 3
	keepDays = 90
)

// Actor is who changes something.
type Actor struct {
	UserID string
	// ProgramID is the program that does it for them, or nothing for a browser.
	ProgramID string
}

// Kinds of things that an entry is about.
const (
	Photos      = "photos"
	Album       = "album"
	Tag         = "tag"
	Description = "description"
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
	// lastStep is that of an entry from Find. More can come while the program goes on.
	lastStep int64
}

// Step takes a part of a change back.
type Step struct {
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

// Hold makes sure that the key of a program works until the end of the transaction.
func Hold(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	var live bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.sessions AS session JOIN carlina.users AS person ON person.user_id = session.user_id
		WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid AND session.kind = 'program' AND session.revoked_at IS NULL
		  AND session.auth_revision = person.auth_revision AND person.state = 'active' AND session.absolute_expires_at > clock_timestamp()
		FOR SHARE`, actor.ProgramID, actor.UserID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrEnded
	}
	return err
}

// Write adds an entry, or more photos to the one with the same ID.
func Write(ctx context.Context, transaction pgx.Tx, actor Actor, entry Entry) error {
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.change_log AS entry (change_id, session_id, user_id, about, change, photos, sample)
		VALUES (COALESCE(NULLIF($1, '')::uuid, gen_random_uuid()), $2::uuid, $3::uuid, $4, $5, $6, $7::uuid[])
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

// Done says that a change from Find has been taken back.
func Done(ctx context.Context, database interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}, entry Entry) error {
	if _, err := database.Exec(ctx, `
		WITH steps AS (DELETE FROM carlina.change_log_undo WHERE change_id = $1::uuid AND step <= $2)
		UPDATE carlina.change_log SET undone_at = clock_timestamp() WHERE change_id = $1::uuid`, entry.ID, entry.lastStep); err != nil {
		return fmt.Errorf("log that a change was taken back: %w", err)
	}
	return nil
}

// Change is an entry as the page and programs see it.
type Change struct {
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
	Program Program   `json:"program"`
	Photos  int       `json:"photos"`
	Refused int       `json:"refused"`
	// Sample has up to three of the photos, if the person still sees them. For a
	// program it is empty, because its key may not be for looking at photos.
	Sample []photolist.Photo `json:"sample"`
	// Undo is "possible", "done" or "impossible".
	Undo   string          `json:"undo"`
	About  string          `json:"about"`
	Change json.RawMessage `json:"change"`
	// Names are those of the albums and tags in a change of photos, by their IDs.
	Names map[string]string `json:"names"`
}

type Program struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Page struct {
	Changes []Change `json:"changes"`
	// Next is the entry after which the next page begins, if there is one.
	Next string `json:"next,omitempty"`
}

type Repository struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Repository { return &Repository{pool} }

// ofActor are the entries that somebody gets to see: a person those of all their
// programs, and a program its own.
const ofActor = `entry.user_id = $1::uuid AND ($2 = '' OR entry.session_id = NULLIF($2, '')::uuid)`

// Page returns entries, the latest first. before is the last one of the page before.
func (repository *Repository) Page(ctx context.Context, actor Actor, before string) (Page, error) {
	if before != "" && !isID(before) {
		return Page{}, photolist.InputError("this is not the ID of a change")
	}
	page := Page{Changes: []Change{}}
	// EXISTS instead of LIMIT 1 would make the planner read the steps of all entries.
	err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		rows, _ := transaction.Query(ctx, `
			SELECT entry.change_id::text, entry.at, program.session_id::text, program.name, entry.photos, entry.refused,
				CASE WHEN $2 = '' THEN entry.sample::text[] ELSE '{}' END,
				CASE WHEN (SELECT step FROM carlina.change_log_undo WHERE change_id = entry.change_id LIMIT 1) IS NOT NULL THEN 'possible'
					WHEN entry.undone_at IS NOT NULL THEN 'done' ELSE 'impossible' END, entry.about, entry.change
			FROM carlina.change_log AS entry JOIN carlina.programs AS program USING (session_id)
			WHERE `+ofActor+` AND ($3 = '' OR (entry.at, entry.change_id) < (
				SELECT at, change_id FROM carlina.change_log WHERE change_id = NULLIF($3, '')::uuid AND user_id = $1::uuid))
			ORDER BY entry.at DESC, entry.change_id DESC LIMIT $4`, actor.UserID, actor.ProgramID, before, pageSize+1)
		var wanted []string
		changes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (change Change, err error) {
			var sample []string
			err = row.Scan(&change.ID, &change.At, &change.Program.ID, &change.Program.Name, &change.Photos, &change.Refused, &sample,
				&change.Undo, &change.About, &change.Change)
			change.At, change.Names, change.Sample = change.At.UTC(), map[string]string{}, []photolist.Photo{}
			for _, id := range sample {
				wanted, change.Sample = append(wanted, id), append(change.Sample, photolist.Photo{ID: id})
			}
			return change, err
		})
		if err != nil {
			return fmt.Errorf("read what programs have changed: %w", err)
		}
		if len(changes) > pageSize {
			changes = changes[:pageSize]
			page.Next = changes[pageSize-1].ID
		}
		page.Changes = append(page.Changes, changes...)
		if err := addNames(ctx, transaction, actor.UserID, page.Changes); err != nil {
			return err
		}
		return addSamples(ctx, transaction, actor.UserID, page.Changes, wanted)
	})
	return page, err
}

// addSamples fills in the photos that the person still sees, and leaves out the others.
func addSamples(ctx context.Context, transaction pgx.Tx, userID string, changes []Change, ids []string) error {
	photos, err := photolist.Load(ctx, transaction, userID, ids)
	if err != nil {
		return err
	}
	seen := map[string]photolist.Photo{}
	for _, photo := range photos {
		seen[photo.ID] = photo
	}
	for index := range changes {
		shown := []photolist.Photo{}
		for _, sample := range changes[index].Sample {
			if photo, found := seen[sample.ID]; found {
				shown = append(shown, photo)
			}
		}
		changes[index].Sample = shown
	}
	return nil
}

// addNames looks up albums and tags. One that the person cannot change any more has
// no name here, because that could say something about photos they do not see.
func addNames(ctx context.Context, transaction pgx.Tx, userID string, changes []Change) error {
	named := map[string][]int{}
	for index, change := range changes {
		if change.About != Photos {
			continue
		}
		var given struct {
			AddTags    []string `json:"add_tags"`
			RemoveTags []string `json:"remove_tags"`
			AddTo      string   `json:"add_to_album"`
			RemoveFrom string   `json:"remove_from_album"`
		}
		if err := json.Unmarshal(change.Change, &given); err != nil {
			return fmt.Errorf("read a change in the log: %w", err)
		}
		for _, id := range append(append(given.AddTags, given.RemoveTags...), given.AddTo, given.RemoveFrom) {
			if isID(id) {
				named[id] = append(named[id], index)
			}
		}
	}
	if len(named) == 0 {
		return nil
	}
	ids := make([]string, 0, len(named))
	for id := range named {
		ids = append(ids, id)
	}
	rows, _ := transaction.Query(ctx, `
		SELECT wanted.id, COALESCE(album.name, tag.name)
		FROM unnest($2::text[]) AS wanted (id)
		LEFT JOIN carlina.albums AS album ON album.album_id = wanted.id::uuid
		LEFT JOIN `+phototags.NamesSQL+` AS tag ON tag.tag_id = wanted.id::uuid
		JOIN carlina.library_memberships AS membership ON membership.library_id = COALESCE(album.library_id, tag.library_id)
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND CASE WHEN album.album_id IS NULL THEN membership.role <> 'viewer' ELSE `+photolist.VisibleAlbumSQL+` AND `+photolist.MayChangeAlbumSQL+` END`,
		userID, ids)
	var id, name string
	if _, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error {
		for _, index := range named[id] {
			changes[index].Names[id] = name
		}
		return nil
	}); err != nil {
		return fmt.Errorf("read the names in a change: %w", err)
	}
	return nil
}

// Find returns an entry with the steps that take it back.
func (repository *Repository) Find(ctx context.Context, actor Actor, id string) (Entry, error) {
	if !isID(id) {
		return Entry{}, photolist.ErrNotFound
	}
	entry := Entry{ID: id}
	err := repository.pool.QueryRow(ctx, `SELECT about FROM carlina.change_log AS entry WHERE `+ofActor+` AND change_id = $3::uuid`,
		actor.UserID, actor.ProgramID, id).Scan(&entry.About)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, photolist.ErrNotFound
	}
	if err != nil {
		return Entry{}, fmt.Errorf("find a change in the log: %w", err)
	}
	rows, _ := repository.pool.Query(ctx, `
		SELECT step, photos::text[], left_as, change FROM carlina.change_log_undo WHERE change_id = $1::uuid ORDER BY step`, id)
	if entry.Undo, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (step Step, err error) {
		err = row.Scan(&entry.lastStep, &step.Photos, &step.LeftAs, &step.Change)
		return step, err
	}); err != nil {
		return Entry{}, fmt.Errorf("read how to take a change back: %w", err)
	}
	if len(entry.Undo) == 0 {
		return Entry{}, ErrChangedSince
	}
	return entry, nil
}

// SetRefused completes an entry with the number of photos that were refused.
func SetRefused(ctx context.Context, pool *pgxpool.Pool, id string, number int) error {
	_, err := pool.Exec(ctx, `UPDATE carlina.change_log SET refused = $2 WHERE change_id = $1::uuid`, id, number)
	return err
}

// Forget deletes entries after 90 days.
func (repository *Repository) Forget(ctx context.Context) error {
	if _, err := repository.pool.Exec(ctx, `DELETE FROM carlina.change_log WHERE at < now() - make_interval(days => $1)`, keepDays); err != nil {
		return fmt.Errorf("delete old entries of the log: %w", err)
	}
	return nil
}

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }
