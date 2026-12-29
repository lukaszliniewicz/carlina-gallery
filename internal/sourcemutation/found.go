package sourcemutation

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReturnFoundPhotos takes photos out of the trash whose files a scan finds in the
// folder: somebody has restored them in Nextcloud itself, or a restore took effect
// although it seemed to have failed. The caller stores the files right after this
// in the same transaction, and has locked the source. A listing from before the
// last move was over can still show the file from before it was trashed, so it
// proves nothing.
func ReturnFoundPhotos(ctx context.Context, tx pgx.Tx, grantID string, externalIDs []string, listedAt time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT object.mutation_id::text
		FROM carlina.source_objects AS object
		WHERE object.source_grant_id = $1::uuid AND object.external_id = ANY($2::text[])
		  AND object.mutation_state = 'trashed' AND object.mutation_id IS NOT NULL AND object.updated_at < $3
		ORDER BY object.source_object_id
		FOR UPDATE OF object`, grantID, externalIDs, listedAt)
	if err != nil {
		return fmt.Errorf("look for photos that are back: %w", err)
	}
	mutationIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("look for photos that are back: %w", err)
	}
	for _, mutationID := range mutationIDs {
		if err := returnFoundPhoto(ctx, tx, mutationID); err != nil {
			return fmt.Errorf("take a photo out of the trash that is back: %w", err)
		}
	}
	return nil
}

func returnFoundPhoto(ctx context.Context, tx pgx.Tx, mutationID string) error {
	intent, photo, err := lockExecution(ctx, tx, mutationID)
	if err != nil {
		return err
	}
	if photo.state != Trashed || photo.mutationID != mutationID {
		return ErrGeneration
	}
	// The file is missing until the caller stores where it is now.
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects
		SET mutation_state = 'active', mutation_generation = $2, state = 'missing', missing_at = clock_timestamp(),
			trash_emptied_at = NULL
		WHERE mutation_id = $1::uuid`, mutationID, photo.generation+1); err != nil {
		return err
	}
	return setState(ctx, tx, intent.actor(), mutationID, intent.operation, photo, "found", Active, "")
}
