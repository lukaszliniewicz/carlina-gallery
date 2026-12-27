package search

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// lockSearchLibraryTx lets one transaction at a time change the runs, the
// vectors and the upkeep of a library.
func lockSearchLibraryTx(ctx context.Context, transaction pgx.Tx, libraryID string) error {
	return lockLibraryTx(ctx, transaction, libraryID, true)
}

// lockLibraryTx only ever shares the library itself, also for a caller that
// changes the search of the library alone. Who publishes a preview has locked its
// source and needs the library next, while search takes them the other way round.
func lockLibraryTx(ctx context.Context, transaction pgx.Tx, libraryID string, alone bool) error {
	if _, err := transaction.Exec(ctx, `SELECT FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
		return fmt.Errorf("lock installation for search: %w", err)
	}
	if alone {
		if _, err := transaction.Exec(ctx, `
			SELECT pg_advisory_xact_lock(hashtextextended('carlina.search:' || $1, 0))`, libraryID); err != nil {
			return fmt.Errorf("lock search of a library: %w", err)
		}
	}
	command, err := transaction.Exec(ctx, `
		SELECT FROM carlina.libraries WHERE library_id = $1::uuid FOR SHARE`, libraryID)
	if err != nil {
		return fmt.Errorf("lock library for search: %w", err)
	}
	if command.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// workRun is a run that is being built, with what decides whether its work may
// go on.
type workRun struct {
	managedRun
	ProviderConfigDigest string
	ProviderState        string
	SpaceState           string
}

// usable reports whether the provider can be asked for vectors now.
func (run workRun) usable() bool {
	return run.ProviderState == "active" && run.SpaceState == "active"
}

// retired reports whether the provider or the model is no longer connected.
func (run workRun) retired() bool {
	return run.ProviderState == "disabled" || run.SpaceState == "retired"
}

// lockWorkTx locks everything that decides about the work of a run, in the
// order that all of search keeps: installation, library, upkeep, sources,
// provider, run. Jobs and photos come after that. publishes says that the
// caller publishes or takes over vectors.
//
// It returns ErrRunFenced when the run is over. A run that may not go on ends
// here: the transaction is then committed, and the error is ErrRunFenced or
// jobs.ErrCancellationRequested.
func (repository *Repository) lockWorkTx(ctx context.Context, transaction pgx.Tx, payload RunPayload, publishes bool) (workRun, error) {
	var libraryID string
	if err := transaction.QueryRow(ctx, `
		SELECT library_id::text FROM carlina.embedding_runs WHERE run_id = $1::uuid`, payload.RunID).Scan(&libraryID); err != nil {
		return workRun{}, embeddingWorkFence(err)
	}
	if err := lockLibraryTx(ctx, transaction, libraryID, publishes); err != nil {
		return workRun{}, embeddingWorkFence(err)
	}
	wanted, err := lockCPUMaintenanceRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return workRun{}, embeddingWorkFence(err)
	}
	if err := lockRunSourcesTx(ctx, transaction, payload.RunID); err != nil {
		return workRun{}, err
	}
	var run workRun
	var approved bool
	err = transaction.QueryRow(ctx, `
		SELECT provider.config_digest, provider.state, space.state,
			run.processing_scope_version = 1 AND (NOT provider.requires_disclosure OR run.disclosure_approved)
			AND (NOT (provider.requires_disclosure OR run.disclosure_approved)
				OR run.processing_provider_config_digest = provider.config_digest)
		FROM carlina.embedding_runs AS run
		JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE run.run_id = $1::uuid
		FOR SHARE OF provider, space`, payload.RunID).Scan(
		&run.ProviderConfigDigest, &run.ProviderState, &run.SpaceState, &approved)
	if err != nil {
		return workRun{}, embeddingWorkFence(err)
	}
	if run.managedRun, err = lockManagedRun(ctx, transaction, payload.RunID); err != nil {
		return workRun{}, embeddingWorkFence(err)
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return workRun{}, ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run.managedRun); err != nil {
		return workRun{}, err
	}
	if wanted && approved {
		return run, nil
	}
	if err := endOutdatedRunTx(ctx, transaction, run.ID); err != nil {
		return workRun{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return workRun{}, fmt.Errorf("commit the end of an outdated embedding run: %w", err)
	}
	return workRun{}, jobs.ErrCancellationRequested
}

func embeddingWorkFence(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return ErrRunFenced
	}
	return err
}

// lockEmbeddingWorkRunTx locks a run for a worker that only records how a job
// ended.
func lockEmbeddingWorkRunTx(ctx context.Context, transaction pgx.Tx, runID string) (managedRun, error) {
	run, err := lockManagedRun(ctx, transaction, runID)
	return run, embeddingWorkFence(err)
}

// endOutdatedRunTx fails a run that the upkeep has replaced, or whose photos
// were approved for another provider. Jobs that a worker holds are asked to stop.
func endOutdatedRunTx(ctx context.Context, transaction pgx.Tx, runID string) error {
	const code, message = "embedding.run_outdated", "the run no longer matches the settings of its library"
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'dead', failure_count = LEAST(failure_count + 1, max_attempts),
			last_error_code = $2, last_error_message = $3,
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE queue = 'embedding' AND payload ->> 'run_id' = $1 AND state IN ('queued', 'waiting')
	`, runID, code, message); err != nil {
		return fmt.Errorf("end jobs of an outdated embedding run: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET cancel_requested_at = COALESCE(cancel_requested_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE queue = 'embedding' AND payload ->> 'run_id' = $1 AND state = 'running'
	`, runID); err != nil {
		return fmt.Errorf("stop jobs of an outdated embedding run: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'failed', error_code = $2, error_message = $3,
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND state IN ('pending', 'queued', 'waiting', 'running')
	`, runID, code, message); err != nil {
		return fmt.Errorf("end photos of an outdated embedding run: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET state = 'failed', generation_token = gen_random_uuid(), activate_when_ready = false,
			enumeration_complete = true,
			failed_items = (SELECT count(*) FROM carlina.embedding_run_items WHERE run_id = $1::uuid AND state = 'failed'),
			finished_at = COALESCE(finished_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND state = 'building'
	`, runID); err != nil {
		return fmt.Errorf("fail an outdated embedding run: %w", err)
	}
	return nil
}

// endOutdatedRuns finds outdated runs whose photos all wait, so that no job
// notices it. Every run has a transaction of its own, because a run is locked
// after its provider, and several runs can have the same one.
func (repository *Repository) endOutdatedRuns(ctx context.Context, limit int) (int64, error) {
	rows, err := repository.pool.Query(ctx, `
		SELECT run_id::text, generation_token::text FROM carlina.embedding_runs
		WHERE state = 'building' ORDER BY updated_at, run_id LIMIT $1`, limit)
	if err != nil {
		return 0, fmt.Errorf("list embedding runs: %w", err)
	}
	building, err := pgx.CollectRows(rows, pgx.RowToStructByPos[RunPayload])
	if err != nil {
		return 0, fmt.Errorf("list embedding runs: %w", err)
	}
	var ended int64
	for _, payload := range building {
		transaction, err := repository.pool.Begin(ctx)
		if err != nil {
			return ended, fmt.Errorf("begin embedding run check: %w", err)
		}
		_, err = repository.lockWorkTx(ctx, transaction, payload, false)
		rollback(transaction)
		switch {
		case errors.Is(err, jobs.ErrCancellationRequested):
			ended++
		case err != nil && !errors.Is(err, ErrRunFenced):
			return ended, err
		}
	}
	return ended, nil
}
