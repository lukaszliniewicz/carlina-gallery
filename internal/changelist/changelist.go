// Package changelist shows what programs have changed: the log that package changelog
// writes, with photos and names as somebody may see them.
package changelist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

const (
	pageSize = 50
	keepDays = 90
)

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
func (repository *Repository) Page(ctx context.Context, actor changelog.Actor, before string) (Page, error) {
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
		if change.About != changelog.Photos {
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
func (repository *Repository) Find(ctx context.Context, actor changelog.Actor, id string) (changelog.Entry, error) {
	if !isID(id) {
		return changelog.Entry{}, photolist.ErrNotFound
	}
	entry := changelog.Entry{ID: id}
	err := repository.pool.QueryRow(ctx, `SELECT about FROM carlina.change_log AS entry WHERE `+ofActor+` AND change_id = $3::uuid`,
		actor.UserID, actor.ProgramID, id).Scan(&entry.About)
	if errors.Is(err, pgx.ErrNoRows) {
		return changelog.Entry{}, photolist.ErrNotFound
	}
	if err != nil {
		return changelog.Entry{}, fmt.Errorf("find a change in the log: %w", err)
	}
	rows, _ := repository.pool.Query(ctx, `
		SELECT step, photos::text[], left_as, change FROM carlina.change_log_undo WHERE change_id = $1::uuid ORDER BY step`, id)
	if entry.Undo, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (step changelog.Step, err error) {
		err = row.Scan(&entry.LastStep, &step.Photos, &step.LeftAs, &step.Change)
		return step, err
	}); err != nil {
		return changelog.Entry{}, fmt.Errorf("read how to take a change back: %w", err)
	}
	if len(entry.Undo) == 0 {
		return changelog.Entry{}, changelog.ErrChangedSince
	}
	return entry, nil
}

// Done says that a change from Find has been taken back.
func (repository *Repository) Done(ctx context.Context, entry changelog.Entry) error {
	return changelog.Done(ctx, repository.pool, entry)
}

// Forget deletes entries after 90 days.
func (repository *Repository) Forget(ctx context.Context) error {
	if _, err := repository.pool.Exec(ctx, `DELETE FROM carlina.change_log WHERE at < now() - make_interval(days => $1)`, keepDays); err != nil {
		return fmt.Errorf("delete old entries of the log: %w", err)
	}
	return nil
}

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }
