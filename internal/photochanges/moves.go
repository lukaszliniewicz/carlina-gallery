package photochanges

import (
	"context"
	"errors"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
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
			reason, err := batch.begin(ctx, photo, operation)
			if err != nil {
				return err
			}
			if reason != "" {
				batch.refuse(photo.ID, reason)
				continue
			}
			batch.pending = true
		}
		batch.done(photo.ID, map[string]any{undo: true})
	}
	return nil
}

// begin returns why a photo is not moved.
func (batch *batch) begin(ctx context.Context, photo photolist.Seen, operation sourcemutation.Operation) (reason string, err error) {
	err = batch.moves.ApplyTx(ctx, batch.Tx, batch.actor, sourcemutation.Input{
		AssetID: photo.ID, ExpectedRevisionID: photo.Version, ExpectedGeneration: photo.Generation, Operation: operation, IdempotencyKey: batch.key,
	})
	switch {
	case errors.Is(err, sourcemutation.ErrNotFound):
		return Gone, nil
	case errors.Is(err, sourcemutation.ErrAccessDenied):
		return NotAllowed, nil
	case errors.Is(err, sourcemutation.ErrUnsupported), errors.Is(err, sourcemutation.ErrGeneration), errors.Is(err, sourcemutation.ErrRevision):
		// The file has just changed, and nobody has looked at it yet.
		return Busy, nil
	}
	return "", err
}
