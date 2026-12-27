package photochanges

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// favourite is the mark of this person, or that of the library.
type favourite struct{ library, on bool }

// rating is what this person thinks. Nil takes it away.
type rating struct{ stars *int16 }

type marks struct {
	favourite bool
	stars     *int16
}

func (mark *favourite) rules() rules {
	if mark.library {
		return rules{photos: 1000, who: contributors, arrived: true}
	}
	return rules{photos: 1000}
}

func (mark *rating) rules() rules { return rules{photos: 1000} }

func (mark *favourite) apply(ctx context.Context, batch *batch) error {
	if mark.library {
		return batch.changeMarks(ctx, libraryMarks, mark.set)
	}
	return batch.changeMarks(ctx, ownMarks, mark.set)
}

func (mark *favourite) set(now marks) (marks, map[string]any) {
	name := "favourite"
	if mark.library {
		name = "library_favourite"
	}
	return marks{mark.on, now.stars}, map[string]any{name: now.favourite}
}

func (mark *rating) apply(ctx context.Context, batch *batch) error {
	return batch.changeMarks(ctx, ownMarks, func(now marks) (marks, map[string]any) {
		return marks{now.favourite, mark.stars}, map[string]any{"rating": now.stars}
	})
}

// markTables are the names of the tables for one of the two kinds of marks. Each
// change of a mark has an entry in a history, and the state follows the last one.
type markTables struct {
	states, entries, entryID, head string
	// Own marks have the person in a column.
	person, personValue, ofPerson string
}

var (
	ownMarks = markTables{
		states: "carlina.asset_preference_states", entries: "carlina.asset_preference_revisions",
		entryID: "asset_preference_revision_id", head: "head_asset_preference_revision_id",
		person: "scope_user_id, ", personValue: "@person::uuid, ", ofPerson: " AND state.scope_user_id = @person::uuid",
	}
	libraryMarks = markTables{
		states: "carlina.library_asset_preference_states", entries: "carlina.library_asset_preference_revisions",
		entryID: "library_asset_preference_revision_id", head: "head_library_asset_preference_revision_id",
	}
)

// changeMarks asks for each photo what is to become of its marks, and what takes
// that back.
func (batch *batch) changeMarks(ctx context.Context, tables markTables, set func(marks) (marks, map[string]any)) error {
	rows, _ := batch.Query(ctx, `
		SELECT asset_id::text, COALESCE(favorite, FALSE), rating FROM `+tables.states+` AS state
		WHERE asset_id = ANY(@photos::uuid[])`+tables.ofPerson, batch.named(pgx.NamedArgs{"photos": batch.ids()}))
	now := map[string]marks{}
	var id string
	var mark marks
	if _, err := pgx.ForEachRow(rows, []any{&id, &mark.favourite, &mark.stars}, func() error {
		now[id] = mark
		return nil
	}); err != nil {
		return err
	}
	var ids []string
	var favourites []bool
	var stars []*int16
	for _, photo := range batch.photos {
		before := now[photo.ID]
		after, undo := set(before)
		if after.favourite == before.favourite && equal(after.stars, before.stars) {
			batch.unchanged++
			continue
		}
		if _, left := set(after); !batch.leave(photo.ID, undo, left) {
			continue
		}
		ids, favourites, stars = append(ids, photo.ID), append(favourites, after.favourite), append(stars, after.stars)
		batch.done(photo.ID, undo)
	}
	if len(ids) == 0 {
		return nil
	}
	arguments := batch.named(pgx.NamedArgs{"photos": ids, "favourites": favourites, "stars": stars})
	for _, statement := range []string{`
		INSERT INTO ` + tables.states + ` (` + tables.person + `asset_id, library_id)
		SELECT ` + tables.personValue + `asset_id, library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[])
		ON CONFLICT DO NOTHING`, `
		INSERT INTO ` + tables.entries + ` (` + tables.person + `asset_id, library_id, observed_revision_id, generation,
			favorite, rating, supersedes_revision_id, ` + entryColumns + `)
		SELECT ` + tables.personValue + `asset.asset_id, asset.library_id, asset.current_revision_id, state.generation + 1,
			wanted.favourite, wanted.stars, state.` + tables.head + `, ` + entryValues + `
		FROM unnest(@photos::uuid[], @favourites::boolean[], @stars::smallint[]) AS wanted (asset_id, favourite, stars)
		JOIN carlina.assets AS asset ON asset.asset_id = wanted.asset_id
		JOIN ` + tables.states + ` AS state ON state.asset_id = wanted.asset_id` + tables.ofPerson, `
		UPDATE ` + tables.states + ` AS state SET generation = entry.generation, ` + tables.head + ` = entry.` + tables.entryID + `,
			favorite = entry.favorite, rating = entry.rating, updated_at = clock_timestamp()
		FROM ` + tables.entries + ` AS entry
		WHERE state.asset_id = ANY(@photos::uuid[])` + tables.ofPerson + `
		  AND entry.asset_id = state.asset_id AND entry.created_by_user_id = @person::uuid AND entry.generation = state.generation + 1`,
	} {
		if _, err := batch.Exec(ctx, statement, arguments); err != nil {
			return err
		}
	}
	return nil
}

func equal[T comparable](one, other *T) bool {
	return one == other || one != nil && other != nil && *one == *other
}
