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

// setState gives a photo its next state, with an entry in its history and a line in
// the audit log. The state of its file has to be right before.
func setState(ctx context.Context, tx pgx.Tx, actor Actor, mutationID string, operation Operation, photo asset, transition string, to LifecycleState, failure string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.asset_lifecycle_events (asset_id, library_id, mutation_id, generation, operation, transition, from_state, to_state, observed_revision_id, failure_code)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9::uuid, NULLIF($10, ''))`,
		photo.assetID, photo.libraryID, mutationID, photo.generation+1, operation, transition, photo.state, to, photo.revisionID, failure); err != nil {
		return fmt.Errorf("write the history of a move: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.audit_events (actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id, outcome, request_id, details)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'source_mutation.' || $4::text, 'source_mutation', $5, 'success', $6,
			jsonb_build_object('operation', $4::text, 'transition', $7::text, 'generation', $8::bigint))`,
		actor.UserID, actor.SessionID, photo.libraryID, operation, mutationID, actor.RequestID, transition, photo.generation+1); err != nil {
		return fmt.Errorf("write a move to the audit log: %w", err)
	}
	changed, err := tx.Exec(ctx, `
		UPDATE carlina.assets SET state = $3, lifecycle_generation = lifecycle_generation + 1, lifecycle_mutation_id = $4::uuid,
			trashed_at = CASE WHEN $3 <> 'active' THEN COALESCE(trashed_at, clock_timestamp()) END, updated_at = clock_timestamp()
		WHERE asset_id = $1::uuid AND lifecycle_generation = $2 AND state = $5`, photo.assetID, photo.generation, to, mutationID, photo.state)
	if err != nil {
		return fmt.Errorf("set the state of a photo: %w", err)
	}
	if changed.RowsAffected() != 1 {
		return ErrGeneration
	}
	if err := photos.Refresh(ctx, tx, []string{photo.assetID}); err != nil {
		return err
	}
	// The database asks for this number whenever something comes into the trash or
	// leaves it, also for good.
	counted, err := tx.Exec(ctx, `
		UPDATE carlina.trash_library_projection_states SET generation = generation + 1 WHERE library_id = $1::uuid`, photo.libraryID)
	if err != nil {
		return fmt.Errorf("count a change of the trash: %w", err)
	}
	if counted.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
