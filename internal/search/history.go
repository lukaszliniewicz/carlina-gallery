package search

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func deleteUnreferencedFactsTx(ctx context.Context, tx pgx.Tx, libraryID string, limit int) error {
	_, err := tx.Exec(ctx, `DELETE FROM carlina.embedding_facts f WHERE f.fact_id IN(
 SELECT candidate.fact_id FROM carlina.embedding_facts candidate
 WHERE candidate.library_id=$1::uuid
 AND NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings member WHERE member.fact_id=candidate.fact_id)
 ORDER BY candidate.fact_id LIMIT $2)`, libraryID, limit)
	return err
}

// The existing idle reconciliation hook also drains retired metadata, even if
// maintenance is disabled. Each tick has fixed library/run/row bounds.
func (repository *Repository) cleanupEmbeddingHistory(ctx context.Context, limit int) error {
	rows, err := repository.pool.Query(ctx, `WITH backlog AS (
 SELECT run.library_id FROM carlina.embedding_runs run WHERE run.state='purged' AND (
 run.root_job_id IS NOT NULL OR EXISTS(SELECT 1 FROM carlina.embedding_run_items item WHERE item.run_id=run.run_id)
 OR EXISTS(SELECT 1 FROM carlina.jobs job WHERE job.queue='embedding' AND job.kind IN('embedding.asset','embedding.run_build','embedding.purge') AND job.payload->>'run_id'=run.run_id::text))
 UNION SELECT library_id FROM carlina.embedding_runs WHERE state='purged' AND maintenance_generation IS NOT NULL GROUP BY library_id HAVING count(*)>50
 UNION SELECT fact.library_id FROM carlina.embedding_facts fact WHERE NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings member WHERE member.fact_id=fact.fact_id))
 SELECT library_id::text FROM backlog ORDER BY library_id LIMIT $1`, limit)
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := repository.cleanupEmbeddingLibrary(ctx, id); err != nil {
			return fmt.Errorf("cleanup retired embedding history: %w", err)
		}
	}
	return nil
}

func (repository *Repository) cleanupEmbeddingLibrary(ctx context.Context, libraryID string) error {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := lockCPUMaintenanceLibraryTx(ctx, tx, libraryID); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT run_id::text FROM carlina.embedding_runs run WHERE library_id=$1::uuid AND state='purged'
 AND (EXISTS(SELECT 1 FROM carlina.embedding_run_items item WHERE item.run_id=run.run_id)
 OR EXISTS(SELECT 1 FROM carlina.jobs job WHERE job.queue='embedding' AND job.kind IN('embedding.asset','embedding.run_build','embedding.purge') AND job.payload->>'run_id'=run.run_id::text)
 OR EXISTS(SELECT 1 FROM carlina.embedding_facts fact WHERE fact.origin_run_id=run.run_id AND NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings member WHERE member.fact_id=fact.fact_id)))
 ORDER BY generation LIMIT 10 FOR UPDATE`, libraryID)
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := cleanupEmbeddingRunTx(ctx, tx, libraryID, id, 1000); err != nil {
			return err
		}
	}
	if err := deleteUnreferencedFactsTx(ctx, tx, libraryID, 1000); err != nil {
		return err
	}
	// Scope TTL is preserved; remove expired parents before pruning headers so
	// both immutable scope child tables follow their ordinary parent cascades.
	if _, err := tx.Exec(ctx, `DELETE FROM carlina.search_result_scopes scope WHERE scope.result_id IN(
 SELECT scope.result_id FROM carlina.search_result_scopes scope JOIN carlina.search_result_scope_bindings binding ON binding.result_id=scope.result_id
 JOIN carlina.embedding_runs run ON run.run_id=binding.run_id WHERE run.library_id=$1::uuid AND run.state='purged'
 AND scope.expires_at<=clock_timestamp() ORDER BY scope.result_id LIMIT 100)`, libraryID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `WITH ranked AS (
 SELECT run_id,row_number() OVER(ORDER BY generation DESC) ordinal FROM carlina.embedding_runs
 WHERE library_id=$1::uuid AND maintenance_generation IS NOT NULL AND state='purged')
 DELETE FROM carlina.embedding_runs run USING ranked WHERE run.run_id=ranked.run_id AND ranked.ordinal>50
 AND run.run_id IN(SELECT candidate.run_id FROM carlina.embedding_runs candidate
 JOIN ranked eligible ON eligible.run_id=candidate.run_id AND eligible.ordinal>50
 WHERE candidate.library_id=$1::uuid
 AND candidate.generation<(SELECT max(generation) FROM carlina.embedding_runs WHERE library_id=$1::uuid)
 AND NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings m WHERE m.run_id=candidate.run_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.embedding_run_items i WHERE i.run_id=candidate.run_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.queue='embedding' AND j.payload->>'run_id'=candidate.run_id::text)
 AND NOT EXISTS(SELECT 1 FROM carlina.library_embedding_bindings b WHERE b.run_id=candidate.run_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.embedding_cpu_maintenance intent WHERE intent.current_run_id=candidate.run_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.search_result_scope_bindings b JOIN carlina.search_result_scopes s ON s.result_id=b.result_id WHERE b.run_id=candidate.run_id)
 ORDER BY candidate.generation LIMIT 10)`, libraryID)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func cleanupEmbeddingRunTx(ctx context.Context, tx pgx.Tx, libraryID, runID string, limit int) error {
	var membership bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.asset_embeddings WHERE run_id=$1::uuid)`, runID).Scan(&membership); err != nil {
		return err
	}
	if membership {
		return nil
	}
	// A live lease is never modified. Cancellation plus expiry is the sole
	// exception for abandoned running work in an already-purged generation.
	_, err := tx.Exec(ctx, `WITH expired AS MATERIALIZED(
 SELECT job_id,lease_token FROM carlina.jobs WHERE queue='embedding' AND kind IN('embedding.asset','embedding.run_build','embedding.purge')
 AND payload->>'run_id'=$1 AND state='running' AND cancel_requested_at IS NOT NULL
 AND lease_expires_at<=clock_timestamp() ORDER BY job_id LIMIT $2 FOR UPDATE),
 terminal AS(UPDATE carlina.jobs job SET state='cancelled',lease_owner=NULL,lease_token=NULL,lease_expires_at=NULL,
 finished_at=clock_timestamp(),updated_at=clock_timestamp() FROM expired WHERE job.job_id=expired.job_id
 AND job.state='running' AND job.lease_token=expired.lease_token AND job.lease_expires_at<=clock_timestamp()
 AND job.cancel_requested_at IS NOT NULL RETURNING job.job_id,expired.lease_token)
 UPDATE carlina.job_attempts attempt SET status='cancelled',finished_at=clock_timestamp(),last_heartbeat_at=clock_timestamp()
 FROM terminal WHERE attempt.job_id=terminal.job_id AND attempt.lease_token=terminal.lease_token AND attempt.status='running'`, runID, limit)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM carlina.embedding_run_items item WHERE item.ctid IN(
 SELECT i.ctid FROM carlina.embedding_run_items i LEFT JOIN carlina.jobs job ON job.job_id=i.job_id
 WHERE i.run_id=$1::uuid AND (i.job_id IS NULL OR job.state IN('succeeded','cancelled','dead')) ORDER BY i.asset_id LIMIT $2)`, runID, limit)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.embedding_runs run SET root_job_id=NULL WHERE run_id=$1::uuid AND state='purged'
 AND EXISTS(SELECT 1 FROM carlina.jobs job WHERE job.job_id=run.root_job_id AND job.queue='embedding'
 AND job.kind='embedding.run_build' AND job.payload->>'run_id'=run.run_id::text AND job.state IN('succeeded','cancelled','dead'))`, runID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM carlina.jobs job WHERE job.job_id IN(SELECT candidate.job_id FROM carlina.jobs candidate
 WHERE candidate.queue='embedding' AND candidate.kind IN('embedding.asset','embedding.run_build','embedding.purge')
 AND candidate.payload->>'run_id'=$1 AND candidate.state IN('succeeded','cancelled','dead')
 AND NOT EXISTS(SELECT 1 FROM carlina.embedding_run_items item WHERE item.job_id=candidate.job_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.embedding_runs run WHERE run.root_job_id=candidate.job_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings member WHERE member.publication_job_id=candidate.job_id)
 ORDER BY candidate.job_id LIMIT $2)`, runID, limit)
	if err != nil {
		return err
	}
	return deleteUnreferencedFactsTx(ctx, tx, libraryID, limit)
}
