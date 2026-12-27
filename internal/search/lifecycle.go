package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

type managedRun struct {
	ID                      string
	LibraryID               string
	SpaceID                 string
	DerivativePolicyID      string
	PolicyBindingID         string
	PolicyBindingGeneration int64
	PolicyDefinitionDigest  string
	GenerationToken         string
	Generation              int64
	CreatedBy               string
	State                   RunState
	TotalItems              int
	SucceededItems          int
	FailedItems             int
	SkippedItems            int
}

func (repository *Repository) CancelRun(ctx context.Context, actorID, runID, requestID string) (Run, error) {
	if !uuidPattern.MatchString(actorID) || !uuidPattern.MatchString(runID) || len(requestID) > 128 {
		return Run{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Run{}, fmt.Errorf("begin embedding cancellation: %w", err)
	}
	defer rollback(transaction)
	if err := lockCPULifecycleTx(ctx, transaction, runID); err != nil {
		return Run{}, err
	}
	run, err := lockManagedRun(ctx, transaction, runID)
	if err != nil {
		return Run{}, err
	}
	if err := authorizeLibraryManagement(ctx, transaction, actorID, run.LibraryID); err != nil {
		return Run{}, err
	}
	switch run.State {
	case RunCancelled:
		// Idempotent terminal replay.
	case RunBuilding:
		cancelledItems, err := cancelRunWork(ctx, transaction, run.ID)
		if err != nil {
			return Run{}, err
		}
		if _, err := transaction.Exec(ctx, `
			DELETE FROM carlina.library_embedding_bindings WHERE run_id = $1::uuid
		`, run.ID); err != nil {
			return Run{}, fmt.Errorf("detach cancelled embedding run: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_runs
			SET state = 'cancelled', generation_token = gen_random_uuid(),
				skipped_items = skipped_items + $2,
				finished_at = COALESCE(finished_at, clock_timestamp()),
				updated_at = clock_timestamp()
			WHERE run_id = $1::uuid
		`, run.ID, cancelledItems); err != nil {
			return Run{}, fmt.Errorf("cancel embedding run: %w", err)
		}
	default:
		return Run{}, ErrConflict
	}
	if err := pauseCPUMaintenanceTx(ctx, transaction, run.LibraryID, "manual_control", run.ID); err != nil {
		return Run{}, err
	}
	if err := insertAudit(ctx, transaction, actorID, run.LibraryID,
		"embedding.run_cancelled", "embedding_run", run.ID, requestID, map[string]any{}); err != nil {
		return Run{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Run{}, fmt.Errorf("commit embedding cancellation: %w", err)
	}
	return repository.GetRun(ctx, actorID, runID)
}

func (repository *Repository) ActivateRun(ctx context.Context, actorID, runID, requestID string) (Run, error) {
	if !uuidPattern.MatchString(actorID) || !uuidPattern.MatchString(runID) || len(requestID) > 128 {
		return Run{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Run{}, fmt.Errorf("begin embedding activation: %w", err)
	}
	defer rollback(transaction)
	if err := lockCPULifecycleTx(ctx, transaction, runID); err != nil {
		return Run{}, err
	}
	run, err := lockManagedRun(ctx, transaction, runID)
	if err != nil {
		return Run{}, err
	}
	if err := authorizeLibraryManagement(ctx, transaction, actorID, run.LibraryID); err != nil {
		return Run{}, err
	}
	if run.State != RunReady && run.State != RunReadyPartial {
		return Run{}, ErrRunNotReady
	}
	if run.TotalItems > 0 && run.SucceededItems == 0 {
		return Run{}, ErrRunNotReady
	}
	var providerState, spaceState string
	if err := transaction.QueryRow(ctx, `
		SELECT provider.state, space.state
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE space.space_id = $1::uuid
	`, run.SpaceID).Scan(&providerState, &spaceState); err != nil {
		return Run{}, fmt.Errorf("check embedding provider activation: %w", err)
	}
	if providerState == "disabled" || spaceState == "retired" {
		return Run{}, ErrConflict
	}
	if providerState != "active" || spaceState != "active" {
		return Run{}, ErrEmbeddingUnavailable
	}
	if err := pauseCPUMaintenanceTx(ctx, transaction, run.LibraryID, "manual_control", ""); err != nil {
		return Run{}, err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_embedding_bindings (
			library_id, run_id, space_id, activated_by, activation_source
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'manual')
		ON CONFLICT (library_id) DO UPDATE
		SET run_id = EXCLUDED.run_id, space_id = EXCLUDED.space_id,
			activated_by = EXCLUDED.activated_by, activation_source = 'manual', activated_at = clock_timestamp()
	`, run.LibraryID, run.ID, run.SpaceID, actorID); err != nil {
		return Run{}, fmt.Errorf("activate embedding run binding: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET activated_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, run.ID); err != nil {
		return Run{}, fmt.Errorf("record embedding run activation: %w", err)
	}
	if err := insertAudit(ctx, transaction, actorID, run.LibraryID,
		"embedding.run_activated", "embedding_run", run.ID, requestID,
		map[string]any{"space_id": run.SpaceID}); err != nil {
		return Run{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Run{}, fmt.Errorf("commit embedding activation: %w", err)
	}
	return repository.GetRun(ctx, actorID, runID)
}

func (repository *Repository) PurgeRun(ctx context.Context, actorID, runID, requestID string) (Run, error) {
	return repository.purgeRun(ctx, actorID, runID, requestID, false)
}

// PurgeInactiveRun removes a retained index only. Its run-row lock serializes
// the current-binding check with manual and automatic activation of that run.
func (repository *Repository) PurgeInactiveRun(ctx context.Context, actorID, runID, requestID string) (Run, error) {
	return repository.purgeRun(ctx, actorID, runID, requestID, true)
}

func (repository *Repository) purgeRun(ctx context.Context, actorID, runID, requestID string, inactiveOnly bool) (Run, error) {
	if !uuidPattern.MatchString(actorID) || !uuidPattern.MatchString(runID) || len(requestID) > 128 {
		return Run{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Run{}, err
	}
	defer rollback(transaction)
	if err := lockCPULifecycleTx(ctx, transaction, runID); err != nil {
		return Run{}, err
	}
	if _, err := repository.purgeRunTx(ctx, transaction, actorID, runID, requestID, inactiveOnly); err != nil {
		return Run{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Run{}, err
	}
	return repository.GetRun(ctx, actorID, runID)
}

func (repository *Repository) purgeRunTx(ctx context.Context, transaction pgx.Tx, actorID, runID, requestID string, inactiveOnly bool) (string, error) {
	run, err := lockManagedRun(ctx, transaction, runID)
	if err != nil {
		return "", err
	}
	if err := authorizeLibraryManagement(ctx, transaction, actorID, run.LibraryID); err != nil {
		return "", err
	}
	if inactiveOnly {
		var active bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM carlina.library_embedding_bindings WHERE run_id=$1::uuid)`, run.ID).Scan(&active); err != nil {
			return "", fmt.Errorf("check retained embedding index: %w", err)
		}
		if active {
			return "", ErrConflict
		}
	}
	if !inactiveOnly {
		var active bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.library_embedding_bindings WHERE run_id=$1::uuid)`, run.ID).Scan(&active); err != nil {
			return "", err
		}
		if active {
			if err := pauseCPUMaintenanceTx(ctx, transaction, run.LibraryID, "manual_control", ""); err != nil {
				return "", err
			}
		}
	}
	if run.State == RunPurged {
		return run.ID, nil
	}
	if run.State == RunPurging {
		var workExists bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.jobs
				WHERE queue = 'embedding' AND kind = 'embedding.purge'
				  AND payload->>'run_id' = $1
				  AND payload->>'generation_token' = $2
				  AND state IN ('queued', 'running')
			)
		`, run.ID, run.GenerationToken).Scan(&workExists); err != nil {
			return "", fmt.Errorf("check live embedding purge work: %w", err)
		}
		if workExists {
			return run.ID, nil
		}
	}
	cancelledItems, err := cancelRunWork(ctx, transaction, run.ID)
	if err != nil {
		return "", err
	}
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.library_embedding_bindings WHERE run_id = $1::uuid
	`, run.ID); err != nil {
		return "", fmt.Errorf("detach purged embedding run: %w", err)
	}
	var purgeToken string
	if err := transaction.QueryRow(ctx, `
		UPDATE carlina.embedding_runs
		SET state = 'purging', generation_token = gen_random_uuid(),
			skipped_items = skipped_items + $2,
			purge_requested_at = COALESCE(purge_requested_at, clock_timestamp()),
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
		RETURNING generation_token::text
	`, run.ID, cancelledItems).Scan(&purgeToken); err != nil {
		return "", fmt.Errorf("mark embedding run for purge: %w", err)
	}
	payload, _ := json.Marshal(RunPayload{RunID: run.ID, GenerationToken: purgeToken})
	if _, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: Queue, Kind: JobKindPurgeRun, Payload: payload, Priority: 20,
		IdempotencyKey: "embedding.purge:" + run.ID + ":" + purgeToken + ":start",
		MaxAttempts:    20,
	}); err != nil {
		return "", fmt.Errorf("enqueue embedding purge: %w", err)
	}
	if err := insertAudit(ctx, transaction, actorID, run.LibraryID,
		"embedding.run_purge_requested", "embedding_run", run.ID, requestID,
		map[string]any{}); err != nil {
		return "", err
	}
	return run.ID, nil
}

func lockManagedRun(ctx context.Context, transaction pgx.Tx, runID string) (managedRun, error) {
	var run managedRun
	err := transaction.QueryRow(ctx, `
		SELECT run_id::text, library_id::text, space_id::text,
			derivative_policy_id::text, COALESCE(derivative_policy_binding_id::text,''),
			COALESCE(derivative_policy_binding_generation,0),
			COALESCE(derivative_policy_definition_digest,''), generation_token::text, generation, created_by::text,
			state, total_items, succeeded_items,
			failed_items, skipped_items
		FROM carlina.embedding_runs
		WHERE run_id = $1::uuid
		FOR UPDATE
	`, runID).Scan(&run.ID, &run.LibraryID, &run.SpaceID, &run.DerivativePolicyID,
		&run.PolicyBindingID, &run.PolicyBindingGeneration, &run.PolicyDefinitionDigest,
		&run.GenerationToken, &run.Generation, &run.CreatedBy,
		&run.State, &run.TotalItems,
		&run.SucceededItems, &run.FailedItems,
		&run.SkippedItems)
	if errors.Is(err, pgx.ErrNoRows) {
		return managedRun{}, ErrNotFound
	}
	if err != nil {
		return managedRun{}, fmt.Errorf("lock managed embedding run: %w", err)
	}
	return run, nil
}

// enforceRunCreatorAuthorizationTx is the worker-time authorization fence for
// a building run. Revocation is terminal: it cancels jobs before items using
// the established queue lock order, fences the generation, commits that
// cancellation, and returns ErrRunFenced to make the current worker
// acknowledge its cancellation. This is a system reaction, not a user action,
// so it deliberately creates no user-authored audit event.
func enforceRunCreatorAuthorizationTx(ctx context.Context, transaction pgx.Tx,
	run managedRun,
) error {
	var authorized bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.users AS actor
			LEFT JOIN carlina.library_memberships AS membership
			  ON membership.library_id = $2::uuid
			 AND membership.user_id = actor.user_id AND membership.state = 'active'
			WHERE actor.user_id = $1::uuid AND actor.state = 'active'
			  AND (actor.system_role = 'admin' OR membership.role IN ('owner', 'manager'))
		)
	`, run.CreatedBy, run.LibraryID).Scan(&authorized); err != nil {
		return fmt.Errorf("reauthorize embedding run creator: %w", err)
	}
	if authorized {
		return nil
	}
	if run.State != RunBuilding {
		return ErrRunFenced
	}
	cancelledItems, err := cancelRunWork(ctx, transaction, run.ID)
	if err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.library_embedding_bindings WHERE run_id = $1::uuid
	`, run.ID); err != nil {
		return fmt.Errorf("detach unauthorized embedding run: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET state = 'cancelled', generation_token = gen_random_uuid(),
			activate_when_ready = false, enumeration_complete = true,
			skipped_items = skipped_items + $3,
			finished_at = COALESCE(finished_at, clock_timestamp()),
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND generation_token = $2::uuid AND state = 'building'
	`, run.ID, run.GenerationToken, cancelledItems)
	if err != nil {
		return fmt.Errorf("cancel unauthorized embedding run: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrRunFenced
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit unauthorized embedding run cancellation: %w", err)
	}
	return ErrRunFenced
}

func cancelRunWork(ctx context.Context, transaction pgx.Tx, runID string) (int64, error) {
	// Every dependency wake path locks the durable job before its run item.
	// Preserve that order during cancellation to avoid a job<->item deadlock.
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = CASE WHEN state IN ('queued', 'waiting') THEN 'cancelled' ELSE state END,
			cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()),
			finished_at = CASE WHEN state IN ('queued', 'waiting') THEN clock_timestamp() ELSE finished_at END,
			updated_at = clock_timestamp()
		WHERE queue = 'embedding'
		  AND payload->>'run_id' = $1
		  AND state IN ('queued', 'waiting', 'running')
	`, runID); err != nil {
		return 0, fmt.Errorf("cancel embedding durable jobs: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'cancelled', finished_at = clock_timestamp(),
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND state IN ('pending', 'queued', 'waiting', 'running')
	`, runID)
	if err != nil {
		return 0, fmt.Errorf("cancel embedding run items: %w", err)
	}
	return command.RowsAffected(), nil
}
