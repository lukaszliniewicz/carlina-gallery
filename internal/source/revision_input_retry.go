package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// retrySourceRevisionInput is an explicit, currently authorized preparation
// replay. It leaves immutable source/revision facts intact and starts a fresh
// physical acquisition only after a dead or cancelled producer. A succeeded
// producer whose bytes were reclaimed remains healthy; media demand reacquires
// those bytes lazily. The caller already owns the source-binding/object/library/asset fences.
func (repository *Repository) retrySourceRevisionInput(ctx context.Context, transaction pgx.Tx,
	materialization Materialization) error {
	if materialization.State != "cached" {
		return nil
	}
	var storeID string
	err := transaction.QueryRow(ctx, `
		SELECT blob.store_id::text
		FROM carlina.asset_revisions revision
		JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		WHERE revision.revision_id=$1::uuid AND revision.library_id=$2::uuid AND blob.purpose='source'
	`, materialization.RevisionID, materialization.LibraryID).Scan(&storeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Managed originals and prior immutable retained-cache facts.
	}
	if err != nil {
		return fmt.Errorf("resolve source input retry store: %w", err)
	}
	// Reclamation locks budget before its FK delete updates the acquisition
	// head. Keep that same order; never hold the head while waiting on budget.
	var budgetLocked bool
	err = transaction.QueryRow(ctx, `SELECT TRUE FROM carlina.source_input_budgets
		WHERE store_id=$1::uuid FOR UPDATE`, storeID).Scan(&budgetLocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w: its stored copy cannot be requested again", ErrConflict, errSourceObjectNotMaterializable)
	}
	if err != nil {
		return fmt.Errorf("lock source input retry budget: %w", err)
	}
	var generation int64
	var jobState, inputState string
	err = transaction.QueryRow(ctx, `
		SELECT head.acquisition_generation, job.state, COALESCE(reservation.state, '')
		FROM carlina.source_revision_inputs head
		JOIN carlina.jobs job ON job.job_id=head.acquisition_job_id
		LEFT JOIN carlina.source_input_reservations reservation ON reservation.input_id=head.input_id
		WHERE head.revision_id=$1::uuid AND head.materialization_id=$2::uuid AND head.library_id=$3::uuid
		FOR UPDATE OF head
	`, materialization.RevisionID, materialization.ID, materialization.LibraryID).Scan(&generation, &jobState, &inputState)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w: its stored copy cannot be requested again", ErrConflict, errSourceObjectNotMaterializable)
	}
	if err != nil {
		return fmt.Errorf("lock source input retry head: %w", err)
	}
	if inputState == "ready" || jobState == "succeeded" || jobState == "queued" ||
		jobState == "running" || jobState == "waiting" {
		return nil
	}
	if jobState != "dead" && jobState != "cancelled" {
		return fmt.Errorf("%w: %w: its stored copy cannot be requested again", ErrConflict, errSourceObjectNotMaterializable)
	}
	payload, err := json.Marshal(map[string]string{"revision_id": materialization.RevisionID})
	if err != nil {
		return fmt.Errorf("encode source input retry: %w", err)
	}
	queued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.input", Payload: payload, Priority: 70, MaxAttempts: 5,
		IdempotencyKey: fmt.Sprintf("source.input:%s:%d", materialization.RevisionID, generation+1),
	})
	if err != nil {
		return fmt.Errorf("enqueue source input retry: %w", err)
	}
	_, err = transaction.Exec(ctx, `
		UPDATE carlina.source_revision_inputs
		SET acquisition_job_id=$2::uuid, acquisition_generation=acquisition_generation+1, input_id=NULL
		WHERE revision_id=$1::uuid
	`, materialization.RevisionID, queued.Job.ID)
	if err != nil {
		return fmt.Errorf("advance source input retry head: %w", err)
	}
	return nil
}
