package source

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

const (
	minimumReconcileInterval = time.Minute
	maximumReconcileInterval = 7 * 24 * time.Hour
	maximumScheduleBatch     = 1000
)

type reconcileCandidate struct {
	BindingID         string
	AuthorityRevision int64
	Generation        int64
}

func (repository *Repository) scheduleReconciliations(ctx context.Context, interval time.Duration,
	limit int) (ReconcileScheduleResult, error) {
	if interval < minimumReconcileInterval || interval > maximumReconcileInterval ||
		interval%time.Second != 0 || limit < 1 || limit > maximumScheduleBatch {
		return ReconcileScheduleResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ReconcileScheduleResult{}, fmt.Errorf("begin source reconciliation scheduling: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	var now time.Time
	if err := transaction.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return ReconcileScheduleResult{}, fmt.Errorf("read source scheduler database clock: %w", err)
	}
	now = now.UTC()
	// A scan that was planned under a longer interval comes forward.
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings SET next_reconcile_at = $1
		WHERE source_binding_id IN (
			SELECT source_binding_id FROM carlina.source_bindings
			WHERE next_reconcile_at > $1 AND state IN ('active', 'inaccessible')
			FOR UPDATE SKIP LOCKED
		)`, now.Add(interval)); err != nil {
		return ReconcileScheduleResult{}, fmt.Errorf("bring planned source reconciliations forward: %w", err)
	}
	rows, err := transaction.Query(ctx, `
		SELECT binding.source_binding_id::text, binding.authority_revision, binding.reconcile_generation
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.users AS u ON u.user_id = binding.created_by
		JOIN carlina.library_memberships AS m
		  ON m.library_id = binding.library_id AND m.user_id = binding.created_by
		LEFT JOIN carlina.source_grants AS g ON g.source_grant_id = binding.nextcloud_source_grant_id
		LEFT JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		LEFT JOIN carlina.jobs AS current_job ON current_job.job_id = binding.reconcile_job_id
		WHERE (binding.state = 'active' OR (binding.kind = 'nextcloud_dav' AND binding.state = 'inaccessible')) AND u.state = 'active'
		  AND m.state = 'active' AND m.role IN ('owner', 'manager', 'contributor')
		  AND binding.next_reconcile_at <= $1
		  AND (current_job.job_id IS NULL OR current_job.state IN ('succeeded', 'dead', 'cancelled'))
		  AND ((binding.kind = 'local_readonly' AND binding.runtime_available) OR (
			binding.kind = 'nextcloud_dav' AND g.state IN ('active', 'inaccessible') AND c.provider = 'nextcloud'
			AND c.state = 'active' AND c.server_url = `+nextcloudsettings.SavedAddressSQL+`
			AND c.user_id = binding.created_by
			AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS credential
				WHERE credential.connector_account_id = c.connector_account_id
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			)
		  ))
		ORDER BY binding.next_reconcile_at, binding.source_binding_id
		FOR UPDATE OF binding SKIP LOCKED
		LIMIT $2`, now, limit)
	if err != nil {
		return ReconcileScheduleResult{}, fmt.Errorf("select due source reconciliations: %w", err)
	}
	candidates := make([]reconcileCandidate, 0, limit)
	for rows.Next() {
		var candidate reconcileCandidate
		if err := rows.Scan(&candidate.BindingID, &candidate.AuthorityRevision, &candidate.Generation); err != nil {
			rows.Close()
			return ReconcileScheduleResult{}, fmt.Errorf("scan due source reconciliation: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ReconcileScheduleResult{}, fmt.Errorf("read due source reconciliations: %w", err)
	}
	rows.Close()

	result := ReconcileScheduleResult{Eligible: len(candidates)}
	for _, candidate := range candidates {
		generation := candidate.Generation + 1
		payload, err := json.Marshal(ScheduledReconcile{
			SourceBindingID: candidate.BindingID, AuthorityRevision: candidate.AuthorityRevision,
			Generation: generation, IntervalSeconds: int64(interval / time.Second),
		})
		if err != nil {
			return ReconcileScheduleResult{}, fmt.Errorf("encode source reconciliation job: %w", err)
		}
		enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: "source", Kind: "source.reconcile", Payload: payload, Priority: 10,
			IdempotencyKey: scheduledReconcileIdempotencyKey(candidate.BindingID, generation),
			MaxAttempts:    100,
		})
		if err != nil {
			return ReconcileScheduleResult{}, fmt.Errorf("enqueue source reconciliation: %w", err)
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings
			SET reconcile_generation = $2, reconcile_job_id = $3::uuid, next_reconcile_at = $4
			WHERE source_binding_id = $1::uuid AND authority_revision = $5
			  AND reconcile_generation = $6 AND state IN ('active', 'inaccessible')`,
			candidate.BindingID, generation, enqueued.Job.ID, now.Add(interval),
			candidate.AuthorityRevision, candidate.Generation)
		if err != nil {
			return ReconcileScheduleResult{}, fmt.Errorf("advance source reconciliation schedule: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ReconcileScheduleResult{}, ErrConflict
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_grants AS source_grant
			SET reconcile_generation = binding.reconcile_generation,
				reconcile_job_id = binding.reconcile_job_id,
				next_reconcile_at = binding.next_reconcile_at
			FROM carlina.source_bindings AS binding
			WHERE binding.source_binding_id = $1::uuid
			  AND source_grant.source_grant_id = binding.nextcloud_source_grant_id
		`, candidate.BindingID); err != nil {
			return ReconcileScheduleResult{}, fmt.Errorf("synchronize DAV source reconciliation schedule: %w", err)
		}
		if enqueued.Created {
			result.Created++
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return ReconcileScheduleResult{}, fmt.Errorf("commit source reconciliation scheduling: %w", err)
	}
	return result, nil
}

func scheduledReconcileIdempotencyKey(grantID string, generation int64) string {
	return fmt.Sprintf("source.reconcile:%s:%d", grantID, generation)
}
