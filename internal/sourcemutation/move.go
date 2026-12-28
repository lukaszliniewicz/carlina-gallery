package sourcemutation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// ApplyTx is Apply in a serializable transaction of the caller, who repeats it as
// a whole.
func (r *Repository) ApplyTx(ctx context.Context, tx pgx.Tx, actor Actor, in Input) error {
	if !validActor(actor, true) || !validInput(in) {
		return ErrInvalidInput
	}
	_, err := r.applyInTx(ctx, tx, actor, in, digestInput(in))
	return err
}

// TakeBack ends the move of a photo that no worker has begun, so that the photo
// is again where it was. It returns false if a worker has begun, or could have.
// The caller has checked that the person may move the photo.
func (r *Repository) TakeBack(ctx context.Context, tx pgx.Tx, assetID string) (bool, error) {
	var mutationID, target string
	if err := tx.QueryRow(ctx, `
		SELECT move.mutation_id::text, move.target_kind
		FROM carlina.assets AS asset JOIN carlina.source_mutation_intents AS move ON move.mutation_id = asset.lifecycle_mutation_id
		WHERE asset.asset_id = $1::uuid`, assetID).Scan(&mutationID, &target); err != nil {
		return false, fmt.Errorf("find the move of a photo: %w", err)
	}
	inNextcloud := target == "nextcloud_dav"
	if inNextcloud {
		if err := lockNextcloudTerminalBinding(ctx, tx, mutationID); err != nil {
			return false, err
		}
		if err := lockNextcloudTerminalSourceObject(ctx, tx, mutationID); err != nil {
			return false, err
		}
	}
	intent, photo, err := lockExecution(ctx, tx, mutationID)
	if err != nil {
		return false, err
	}
	if photo.generation != intent.generation || photo.mutationID != intent.mutationID || !pendingFor(intent.operation, photo.state) {
		return false, nil
	}
	if inNextcloud {
		var sent string
		if err := tx.QueryRow(ctx, `
			SELECT state FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id = $1::uuid FOR UPDATE`, mutationID).Scan(&sent); err != nil {
			return false, fmt.Errorf("read whether Nextcloud was asked: %w", err)
		}
		if sent != "not_sent" {
			return false, nil
		}
	}
	var jobID string
	var state jobs.State
	if err := tx.QueryRow(ctx, `
		SELECT job_id::text, state FROM carlina.jobs WHERE idempotency_key = 'source.mutation.' || $1 FOR UPDATE`, mutationID).Scan(&jobID, &state); err != nil {
		return false, fmt.Errorf("read the job of a move: %w", err)
	}
	if state != jobs.StateQueued && state != jobs.StateWaiting {
		return false, nil
	}
	if _, err := r.jobs.RequestCancellationTx(ctx, tx, jobID); err != nil {
		return false, err
	}
	if !inNextcloud {
		return true, r.finishLifecycle(ctx, tx, intent, photo, false, "source.cancelled")
	}
	if err := (&Processor{repository: r}).finishNextcloudRollback(ctx, tx, intent, photo, "source.cancelled"); err != nil {
		return false, err
	}
	return true, releaseNextcloudCredentialHold(ctx, tx, mutationID)
}
