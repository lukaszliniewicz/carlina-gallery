package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Publication callers take their library barrier before the job and the
// visibility epoch before any mutation that can dirty source-stage evidence.
// Missing libraries retain the caller's existing orphan/job-only settlement.
func lockProjectionPublicationLibraryTx(ctx context.Context, tx pgx.Tx, libraryID string) (bool, error) {
	var current bool
	err := tx.QueryRow(ctx, `SELECT TRUE FROM carlina.libraries AS library
		WHERE library.library_id=$1::uuid FOR KEY SHARE OF library`, libraryID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock projection publication library: %w", err)
	}
	return current, nil
}

func lockProjectionPublicationEpochTx(ctx context.Context, tx pgx.Tx, libraryID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id,generation)
		VALUES($1::uuid,0) ON CONFLICT(library_id) DO NOTHING`, libraryID); err != nil {
		return fmt.Errorf("ensure projection publication visibility epoch: %w", err)
	}
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs
		WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&generation); err != nil {
		return fmt.Errorf("lock projection publication visibility epoch: %w", err)
	}
	return nil
}

func lockInspectionPublicationLibrariesTx(ctx context.Context, tx pgx.Tx, jobID string) ([]string, error) {
	if !uuidPattern.MatchString(jobID) {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT library_id::text FROM carlina.asset_revisions
		WHERE inspection_job_id=$1::uuid ORDER BY library_id::text`, jobID)
	if err != nil {
		return nil, fmt.Errorf("discover inspection publication libraries: %w", err)
	}
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read inspection publication libraries: %w", err)
	}
	locked := make([]string, 0, len(libraries))
	for _, libraryID := range libraries {
		current, err := lockProjectionPublicationLibraryTx(ctx, tx, libraryID)
		if err != nil {
			return nil, err
		}
		if current {
			locked = append(locked, libraryID)
		}
	}
	return locked, nil
}
