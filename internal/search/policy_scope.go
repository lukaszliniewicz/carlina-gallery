package search

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// schema54ExecutablePolicyView is the durable feature fence for embedding
// work. Schema 55 turns that fence into a usable authority only for runs that
// persist the exact immutable activation tuple.
const schema54ExecutablePolicyView = "carlina.library_derivative_policy_executable_current"

type embeddingPolicyScope struct {
	BindingID        string
	Generation       int64
	PolicyID         string
	DefinitionDigest string
}

func schema54ActivationInstalled(ctx context.Context, transaction pgx.Tx) (bool, error) {
	var installed bool
	if err := transaction.QueryRow(ctx,
		`SELECT to_regclass($1) IS NOT NULL`, schema54ExecutablePolicyView).Scan(&installed); err != nil {
		return false, fmt.Errorf("detect schema54 derivative policy activation: %w", err)
	}
	return installed, nil
}

func schema55EmbeddingScopeInstalled(ctx context.Context, transaction pgx.Tx) (bool, error) {
	var installed bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_attribute
			WHERE attrelid='carlina.embedding_runs'::regclass
			  AND attname='derivative_policy_binding_id' AND NOT attisdropped
		)
	`).Scan(&installed); err != nil {
		return false, fmt.Errorf("detect schema55 embedding policy scope: %w", err)
	}
	return installed, nil
}

// lockNewEmbeddingScopeTx reads the current tuple and then invokes the
// database authority function, whose intentional lock order is installation →
// library → policy state/binding. Provider, run, job and item rows must only
// be locked after this helper returns.
func lockNewEmbeddingScopeTx(ctx context.Context, transaction pgx.Tx, libraryID string) (embeddingPolicyScope, error) {
	var scope embeddingPolicyScope
	err := transaction.QueryRow(ctx, `
		SELECT binding_id::text, generation, policy_id::text, policy_definition_digest
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id=$1::uuid
	`, libraryID).Scan(&scope.BindingID, &scope.Generation, &scope.PolicyID, &scope.DefinitionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return embeddingPolicyScope{}, ErrConflict
	}
	if err != nil {
		return embeddingPolicyScope{}, fmt.Errorf("read executable embedding policy scope: %w", err)
	}
	if err := requireEmbeddingScopeTx(ctx, transaction, libraryID, scope); err != nil {
		return embeddingPolicyScope{}, err
	}
	return scope, nil
}

func requireEmbeddingScopeTx(ctx context.Context, transaction pgx.Tx, libraryID string, scope embeddingPolicyScope) error {
	if !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(scope.BindingID) ||
		scope.Generation < 1 || !uuidPattern.MatchString(scope.PolicyID) ||
		!digestPattern.MatchString(scope.DefinitionDigest) {
		return ErrRunFenced
	}
	// The PostgreSQL helper deliberately raises 23514 when the scope loses the
	// current head race. Contain that expected authority failure in a savepoint
	// so the caller can still lock and terminalize the now-stale run instead of
	// leaving its transaction aborted and retrying it forever.
	if _, err := transaction.Exec(ctx, `SAVEPOINT carlina_embedding_scope_fence`); err != nil {
		return fmt.Errorf("start embedding policy scope fence: %w", err)
	}
	_, err := transaction.Exec(ctx, `
		SELECT carlina.require_executable_derivative_policy_binding(
			$1::uuid,$2::uuid,$3,$4::uuid,$5::character(64))
	`, libraryID, scope.BindingID, scope.Generation, scope.PolicyID, scope.DefinitionDigest)
	if err != nil {
		if _, rollbackErr := transaction.Exec(ctx, `ROLLBACK TO SAVEPOINT carlina_embedding_scope_fence`); rollbackErr != nil {
			return fmt.Errorf("recover embedding policy scope fence: %w", rollbackErr)
		}
		var postgresError *pgconn.PgError
		if errors.As(err, &postgresError) && postgresError.Code == "23514" {
			return ErrRunFenced
		}
		return fmt.Errorf("require exact executable embedding policy scope: %w", err)
	}
	if _, err := transaction.Exec(ctx, `RELEASE SAVEPOINT carlina_embedding_scope_fence`); err != nil {
		return fmt.Errorf("release embedding policy scope fence: %w", err)
	}
	return nil
}

// prelockEmbeddingRunScopeTx deliberately performs the scope read and exact
// authority lock before a caller locks provider, run, job or item state. A
// NULL tuple is historical work: schema 54/55 maintenance terminalizes it
// rather than guessing a successor binding.
func prelockEmbeddingRunScopeTx(ctx context.Context, transaction pgx.Tx, runID string) (bool, error) {
	installed54, err := schema54ActivationInstalled(ctx, transaction)
	if err != nil || !installed54 {
		return !installed54, err
	}
	installed55, err := schema55EmbeddingScopeInstalled(ctx, transaction)
	if err != nil {
		return false, err
	}
	if !installed55 {
		return false, nil
	}
	var libraryID string
	var scope embeddingPolicyScope
	var bindingID, definitionDigest *string
	var generation *int64
	err = transaction.QueryRow(ctx, `
		SELECT library_id::text, derivative_policy_binding_id::text,
			derivative_policy_binding_generation, derivative_policy_id::text,
			derivative_policy_definition_digest
		FROM carlina.embedding_runs WHERE run_id=$1::uuid
	`, runID).Scan(&libraryID, &bindingID, &generation, &scope.PolicyID, &definitionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, fmt.Errorf("pre-read embedding run policy scope: %w", err)
	}
	if bindingID == nil || generation == nil || definitionDigest == nil {
		return false, nil
	}
	scope.BindingID, scope.Generation, scope.DefinitionDigest = *bindingID, *generation, *definitionDigest
	if err := requireEmbeddingScopeTx(ctx, transaction, libraryID, scope); errors.Is(err, ErrRunFenced) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	current, err := lockCPUMaintenanceRunTx(ctx, transaction, runID)
	if err != nil || !current {
		return false, err
	}
	return prelockEmbeddingProcessingTx(ctx, transaction, runID)
}

// fenceUnscopedRunTx terminalizes all durable work for one historical,
// unscoped building embedding run. The root/asset jobs that are not leased
// become dead; leased jobs receive cancellation and acknowledge it through the
// normal worker lease fence. No work is retargeted.
func (repository *Repository) fenceUnscopedRunTx(ctx context.Context, transaction pgx.Tx, run managedRun) error {
	if run.State != RunBuilding {
		return nil
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state=CASE WHEN state IN ('queued','waiting') THEN 'dead' ELSE state END,
			failure_count=CASE WHEN state IN ('queued','waiting') THEN LEAST(failure_count+1,max_attempts) ELSE failure_count END,
			last_error_code=CASE WHEN state IN ('queued','waiting') THEN 'embedding.policy_scope_stale' ELSE last_error_code END,
			last_error_message=CASE WHEN state IN ('queued','waiting') THEN 'embedding work has no exact executable derivative-policy binding' ELSE last_error_message END,
			cancel_requested_at=CASE WHEN state='running' THEN COALESCE(cancel_requested_at,clock_timestamp()) ELSE cancel_requested_at END,
			lease_owner=CASE WHEN state IN ('queued','waiting') THEN NULL ELSE lease_owner END,
			lease_token=CASE WHEN state IN ('queued','waiting') THEN NULL ELSE lease_token END,
			lease_expires_at=CASE WHEN state IN ('queued','waiting') THEN NULL ELSE lease_expires_at END,
			finished_at=CASE WHEN state IN ('queued','waiting') THEN clock_timestamp() ELSE finished_at END,
			updated_at=clock_timestamp()
		WHERE queue='embedding' AND payload->>'run_id'=$1
		  AND state IN ('queued','waiting','running')
	`, run.ID); err != nil {
		return fmt.Errorf("fence unscoped embedding jobs: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state='failed', error_code='embedding.policy_scope_stale',
			error_message='embedding work has no exact executable derivative-policy binding',
			finished_at=clock_timestamp(), updated_at=clock_timestamp()
		WHERE run_id=$1::uuid AND state IN ('pending','queued','waiting','running')
	`, run.ID); err != nil {
		return fmt.Errorf("fence unscoped embedding items: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET state='failed', generation_token=gen_random_uuid(), activate_when_ready=false,
			enumeration_complete=true,
			failed_items=(SELECT count(*) FROM carlina.embedding_run_items WHERE run_id=$1::uuid AND state='failed'),
			finished_at=COALESCE(finished_at,clock_timestamp()), updated_at=clock_timestamp()
		WHERE run_id=$1::uuid AND state='building'
	`, run.ID); err != nil {
		return fmt.Errorf("fail unscoped embedding run: %w", err)
	}
	return nil
}

func (repository *Repository) fenceUnscopedRunsTx(ctx context.Context, transaction pgx.Tx, limit int) (int64, error) {
	rows, err := transaction.Query(ctx, `
		SELECT run_id::text FROM carlina.embedding_runs
		WHERE state='building'
		ORDER BY updated_at,run_id LIMIT $1
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("lock unscoped embedding runs: %w", err)
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	var fenced int64
	for _, id := range ids {
		scoped, err := prelockEmbeddingRunScopeTx(ctx, transaction, id)
		if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		run, err := lockManagedRun(ctx, transaction, id)
		if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !scoped && run.State == RunBuilding {
			if err := repository.fenceUnscopedRunTx(ctx, transaction, run); err != nil {
				return 0, err
			}
			fenced++
		}
	}
	return fenced, nil
}

func embeddingScopeCancellation(ctx context.Context, transaction pgx.Tx, repository *Repository, run managedRun) error {
	if err := repository.fenceUnscopedRunTx(ctx, transaction, run); err != nil {
		return err
	}
	return jobs.ErrCancellationRequested
}
