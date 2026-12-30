package photochanges

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// move is to the trash, or back.
type move struct{ restore, yes bool }

func (moving *move) rules() rules { return rules{photos: 50, trash: true} }

func (moving *move) apply(ctx context.Context, batch *batch) error {
	from, opposite, operation, undo := "active", "restore_pending", sourcemutation.Trash, "restore"
	if moving.restore {
		from, opposite, operation, undo = "trashed", "trash_pending", sourcemutation.Restore, "trash"
	}
	replaced, err := batch.replaced(ctx)
	if err != nil {
		return err
	}
	for _, photo := range batch.photos {
		switch {
		case photo.State == "purge_pending":
			batch.refuse(photo.ID, Gone)
			continue
		case photo.State != from && photo.State != opposite:
			batch.unchanged++
			continue
		case photo.Fixed != "":
			batch.refuse(photo.ID, photo.Fixed)
			continue
		case slices.Contains(replaced, photo.ID):
			batch.refuse(photo.ID, ChangedSince)
			continue
		case photo.State == opposite:
			// Somebody has just moved it the other way.
			back, err := batch.moves.TakeBack(ctx, batch.Tx, photo.ID)
			if err != nil {
				return err
			}
			if !back {
				batch.again = append(batch.again, photo.ID)
				continue
			}
		default:
			err := batch.moves.Begin(ctx, batch.Tx, batch.actor, photo.ID, operation)
			if errors.Is(err, sourcemutation.ErrUnsupported) {
				// The file has just changed, and nobody has looked at it yet.
				batch.refuse(photo.ID, Busy)
				continue
			}
			if err != nil {
				return err
			}
			batch.pending = true
		}
		batch.done(photo.ID, map[string]any{undo: true})
	}
	return nil
}

// replaced returns the photo of an upload that is taken back, if its file is not the
// one any more that the program has sent. The new one is the work of somebody else.
func (batch *batch) replaced(ctx context.Context) ([]string, error) {
	if batch.undoing == "" {
		return nil, nil
	}
	rows, _ := batch.Query(ctx, `
		SELECT asset.asset_id::text
		FROM carlina.upload_intents AS sent
		JOIN carlina.assets AS asset ON asset.asset_id = sent.asset_id
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		JOIN carlina.blobs AS file ON file.blob_id = revision.blob_id
		WHERE sent.upload_id = $1::uuid AND file.sha256 <> sent.sha256`, batch.undoing)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("compare a photo with its upload: %w", err)
	}
	return ids, nil
}
