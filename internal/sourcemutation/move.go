package sourcemutation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// Begin moves a photo to the trash or back, and leaves the rest to a worker. The
// caller has checked that the person may move the photo, holds both in a
// serializable transaction, and repeats that as a whole if somebody was faster.
func (r *Repository) Begin(ctx context.Context, tx pgx.Tx, actor Actor, assetID string, operation Operation) error {
	photo := asset{assetID: assetID}
	var kept, inFolder bool
	var source string
	if err := tx.QueryRow(ctx, `
		SELECT asset.library_id::text, asset.current_revision_id::text, asset.lifecycle_generation, asset.state,
			asset.source_attachment_generation = 0, COALESCE(source.kind, ''),
			-- In Nextcloud a photo has a place in the trash only if it went there with its folder.
			COALESCE(source.may_change AND (source.kind = 'local_readonly' OR file.trash_path IS NOT NULL), FALSE)
		FROM carlina.assets AS asset
		LEFT JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = asset.asset_id
		LEFT JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
		LEFT JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
		WHERE asset.asset_id = $1::uuid`, assetID).Scan(
		&photo.libraryID, &photo.revisionID, &photo.generation, &photo.state, &kept, &source, &inFolder); err != nil {
		return fmt.Errorf("read the photo that is to be moved: %w", err)
	}
	from, pending := Active, TrashPending
	if operation == Restore {
		from, pending = Trashed, RestorePending
	}
	if photo.state != from {
		return ErrGeneration
	}
	var mutationID string
	var err error
	switch {
	case inFolder:
		mutationID, err = beginInFolder(ctx, tx, actor, photo, operation)
	case source == "nextcloud_dav":
		mutationID, err = beginInNextcloud(ctx, tx, actor, photo, operation)
	case kept:
		mutationID, err = insertIntent(ctx, tx, actor, photo, operation, "managed_original")
	default:
		return ErrUnsupported
	}
	if err != nil {
		return err
	}
	if _, err := r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.mutation", Payload: executionPayload{mutationID, photo.generation + 1}.json(),
		Priority: 900, IdempotencyKey: "source.mutation." + mutationID, MaxAttempts: 5,
	}); err != nil {
		return fmt.Errorf("enqueue a move: %w", err)
	}
	return setStates(ctx, tx, []string{mutationID}, "requested", pending, "")
}

func insertIntent(ctx context.Context, tx pgx.Tx, actor Actor, photo asset, operation Operation, target string) (mutationID string, err error) {
	err = tx.QueryRow(ctx, `
		INSERT INTO carlina.source_mutation_intents (asset_id, library_id, observed_revision_id, execution_generation, operation, target_kind,
			created_by_user_id, created_by_session_id, request_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7::uuid, $8::uuid, $9) RETURNING mutation_id::text`,
		photo.assetID, photo.libraryID, photo.revisionID, photo.generation+1, operation, target, actor.UserID, actor.SessionID, actor.RequestID).Scan(&mutationID)
	if err != nil {
		return "", fmt.Errorf("write down a move: %w", err)
	}
	return mutationID, nil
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
	if target == localFolder {
		return r.takeBackFile(ctx, tx, mutationID)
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
	if cancelled, err := r.cancelJob(ctx, tx, mutationID); err != nil || !cancelled {
		return false, err
	}
	if !inNextcloud {
		return true, finishLifecycle(ctx, tx, intent, false, "source.cancelled")
	}
	if err := (&Processor{repository: r}).finishNextcloudRollback(ctx, tx, intent, photo, "source.cancelled"); err != nil {
		return false, err
	}
	return true, releaseNextcloudCredentialHold(ctx, tx, mutationID)
}

// cancelJob returns false if a worker has the job of a move.
func (r *Repository) cancelJob(ctx context.Context, tx pgx.Tx, mutationID string) (bool, error) {
	var jobID string
	var state jobs.State
	if err := tx.QueryRow(ctx, `
		SELECT job_id::text, state FROM carlina.jobs WHERE idempotency_key = 'source.mutation.' || $1 FOR UPDATE`, mutationID).Scan(&jobID, &state); err != nil {
		return false, fmt.Errorf("read the job of a move: %w", err)
	}
	if state != jobs.StateQueued && state != jobs.StateWaiting {
		return false, nil
	}
	_, err := r.jobs.RequestCancellationTx(ctx, tx, jobID)
	return err == nil, err
}
