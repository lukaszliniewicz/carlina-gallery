package sourcemutation

import (
	"context"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type Repository struct {
	pool *pgxpool.Pool
	jobs *jobs.Repository
}

func NewRepository(pool *pgxpool.Pool, jobRepository *jobs.Repository) (*Repository, error) {
	if pool == nil || jobRepository == nil {
		return nil, fmt.Errorf("source mutation repository requires database and jobs")
	}
	return &Repository{pool: pool, jobs: jobRepository}, nil
}

// asset is a photo as it is before the next step of a move.
type asset struct {
	assetID, libraryID, revisionID, mutationID string
	generation                                 int64
	state                                      LifecycleState
}

// setStates gives the photos of some moves their next state, each with an entry in its
// history and a line in the audit log. The caller holds the photos, and the states of
// their files have to be right before.
func setStates(ctx context.Context, tx pgx.Tx, mutationIDs []string, transition string, to LifecycleState, failure string) error {
	const moving = `
		FROM unnest($1::uuid[]) AS wanted (mutation_id) JOIN carlina.source_mutation_intents AS move USING (mutation_id)
		JOIN carlina.assets AS photo ON photo.asset_id = move.asset_id`
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.asset_lifecycle_events (asset_id, library_id, mutation_id, generation, operation, transition, from_state, to_state, observed_revision_id, failure_code)
		SELECT photo.asset_id, photo.library_id, move.mutation_id, photo.lifecycle_generation + 1, move.operation, $2, photo.state, $3, photo.current_revision_id, NULLIF($4, '')`+moving,
		mutationIDs, transition, to, failure); err != nil {
		return fmt.Errorf("write the history of a move: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.audit_events (actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id, outcome, request_id, details)
		SELECT move.created_by_user_id, move.created_by_session_id, photo.library_id, 'source_mutation.' || move.operation, 'source_mutation', move.mutation_id::text,
			'success', move.request_id, jsonb_build_object('operation', move.operation, 'transition', $2::text, 'generation', photo.lifecycle_generation + 1)`+moving,
		mutationIDs, transition); err != nil {
		return fmt.Errorf("write a move to the audit log: %w", err)
	}
	rows, _ := tx.Query(ctx, `
		UPDATE carlina.assets AS photo SET state = $2, lifecycle_generation = photo.lifecycle_generation + 1, lifecycle_mutation_id = move.mutation_id,
			trashed_at = CASE WHEN $2 <> 'active' THEN COALESCE(photo.trashed_at, clock_timestamp()) END, updated_at = clock_timestamp()
		FROM carlina.source_mutation_intents AS move WHERE move.mutation_id = ANY($1::uuid[]) AND photo.asset_id = move.asset_id
		RETURNING photo.asset_id::text`, mutationIDs, to)
	photoIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("set the state of a photo: %w", err)
	}
	if len(photoIDs) != len(mutationIDs) {
		return ErrGeneration
	}
	if err := photos.Refresh(ctx, tx, photoIDs); err != nil {
		return err
	}
	// The database asks for this number whenever something comes into the trash or
	// leaves it, also for good.
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.trash_library_projection_states SET generation = generation + 1
		WHERE library_id IN (SELECT library_id FROM carlina.assets WHERE asset_id = ANY($1::uuid[]))`, photoIDs); err != nil {
		return fmt.Errorf("count a change of the trash: %w", err)
	}
	return nil
}
