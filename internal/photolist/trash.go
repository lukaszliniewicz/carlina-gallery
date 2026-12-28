package photolist

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Moves are what a person has moved to the trash or back.
type Moves struct {
	// Pending is how many files are still on their way.
	Pending int `json:"pending"`
	// Problems are the moves of the last week that failed, the latest first. One
	// goes when somebody moves the photo again.
	Problems []Problem `json:"problems"`
}

type Problem struct {
	Photo Photo `json:"photo"`
	// Tried is "trash" or "restore".
	Tried string `json:"tried"`
	// Reason is "refused" or "busy" by Nextcloud, or "no_trash" if it keeps no deleted
	// files at the moment. For a photo that comes back alone after its folder has gone to
	// the trash there, it can also be "changed", "locked", "no_room", "unreachable" or
	// "password_refused". In a folder on this server it is "changed", "away",
	// "read_only", "not_permitted", "disk_full" or "drive_unsuitable". Anywhere, it is
	// "not_allowed" if the person has lost the right in between, "unknown" if nobody can
	// tell what became of the file, or "failed".
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

const maximumProblems = 100

// Moves answers the person who has moved the photos.
func (repository *Repository) Moves(ctx context.Context, userID string) (Moves, error) {
	moves := Moves{Problems: []Problem{}}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		if err := transaction.QueryRow(ctx, `
			SELECT count(*) FROM carlina.listed_photos AS photo
			`+shownSQL+`
			JOIN carlina.source_mutation_intents AS move ON move.mutation_id = asset.lifecycle_mutation_id
			WHERE asset.state IN ('trash_pending', 'restore_pending') AND move.created_by_user_id = $1::uuid AND `+visibleSQL, userID).Scan(&moves.Pending); err != nil {
			return err
		}
		rows, _ := transaction.Query(ctx, `
			SELECT asset.asset_id::text, move.operation, event.created_at, CASE event.failure_code
				WHEN 'source.authority_lost' THEN 'not_allowed' WHEN 'source.outcome_unknown' THEN 'unknown' WHEN 'source.execution_failed' THEN 'failed'
				ELSE substr(event.failure_code, length('source.') + 1) END
			FROM carlina.source_mutation_intents AS move
			JOIN carlina.listed_photos AS photo ON photo.asset_id = move.asset_id
			`+shownSQL+`
			JOIN carlina.asset_lifecycle_events AS event ON event.mutation_id = move.mutation_id AND event.transition = 'rolled_back'
			WHERE move.created_by_user_id = $1::uuid AND move.created_at > now() - interval '7 days' AND event.failure_code <> 'source.cancelled'
			  AND asset.lifecycle_mutation_id = move.mutation_id AND asset.state = CASE move.operation WHEN 'trash' THEN 'active' ELSE 'trashed' END
			  AND `+visibleSQL+`
			ORDER BY event.created_at DESC, asset.asset_id LIMIT $2`, userID, maximumProblems)
		var ids []string
		problems := map[string]Problem{}
		var id string
		var problem Problem
		if _, err := pgx.ForEachRow(rows, []any{&id, &problem.Tried, &problem.At, &problem.Reason}, func() error {
			problem.At = problem.At.UTC()
			ids, problems[id] = append(ids, id), problem
			return nil
		}); err != nil {
			return err
		}
		photos, err := Load(ctx, transaction, userID, ids)
		for _, photo := range photos {
			problem := problems[photo.ID]
			problem.Photo = photo
			moves.Problems = append(moves.Problems, problem)
		}
		return err
	})
	if err != nil {
		return Moves{}, fmt.Errorf("read what became of moved photos: %w", err)
	}
	return moves, nil
}
