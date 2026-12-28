package photochanges

import (
	"context"
	"errors"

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
