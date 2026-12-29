package photochanges

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// favourite is the mark of this person.
type favourite struct{ on bool }

// rating is what this person thinks. Nil takes it away.
type rating struct{ stars *int16 }

type marks struct {
	favourite bool
	stars     *int16
}

func (mark *favourite) rules() rules { return rules{photos: 1000} }

func (mark *rating) rules() rules { return rules{photos: 1000} }

func (mark *favourite) apply(ctx context.Context, batch *batch) error {
	return batch.changeMarks(ctx, func(now marks) (marks, map[string]any) {
		return marks{mark.on, now.stars}, map[string]any{"favourite": now.favourite}
	})
}

func (mark *rating) apply(ctx context.Context, batch *batch) error {
	return batch.changeMarks(ctx, func(now marks) (marks, map[string]any) {
		return marks{now.favourite, mark.stars}, map[string]any{"rating": now.stars}
	})
}

// changeMarks asks for each photo what is to become of its marks, and what takes
// that back. Each change has an entry in a history, and the state follows the last one.
func (batch *batch) changeMarks(ctx context.Context, set func(marks) (marks, map[string]any)) error {
	rows, _ := batch.Query(ctx, `
		SELECT asset_id::text, COALESCE(favorite, FALSE), rating FROM carlina.asset_preference_states
		WHERE asset_id = ANY(@photos::uuid[]) AND scope_user_id = @person::uuid`, batch.named(pgx.NamedArgs{"photos": batch.ids()}))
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
		INSERT INTO carlina.asset_preference_states (scope_user_id, asset_id, library_id)
		SELECT @person::uuid, asset_id, library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[])
		ON CONFLICT DO NOTHING`, `
		INSERT INTO carlina.asset_preference_revisions (scope_user_id, asset_id, library_id, observed_revision_id, generation,
			favorite, rating, supersedes_revision_id, ` + entryColumns + `)
		SELECT @person::uuid, asset.asset_id, asset.library_id, asset.current_revision_id, state.generation + 1,
			wanted.favourite, wanted.stars, state.head_asset_preference_revision_id, ` + entryValues + `
		FROM unnest(@photos::uuid[], @favourites::boolean[], @stars::smallint[]) AS wanted (asset_id, favourite, stars)
		JOIN carlina.assets AS asset ON asset.asset_id = wanted.asset_id
		JOIN carlina.asset_preference_states AS state ON state.asset_id = wanted.asset_id AND state.scope_user_id = @person::uuid`, `
		UPDATE carlina.asset_preference_states AS state SET generation = entry.generation, head_asset_preference_revision_id = entry.asset_preference_revision_id,
			favorite = entry.favorite, rating = entry.rating, updated_at = clock_timestamp()
		FROM carlina.asset_preference_revisions AS entry
		WHERE state.asset_id = ANY(@photos::uuid[]) AND state.scope_user_id = @person::uuid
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
