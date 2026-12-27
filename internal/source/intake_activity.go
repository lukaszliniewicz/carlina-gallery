package source

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// intakeActivityEvidence is intentionally source-private. It is reduced to a
// single IntakeActivity before the read transaction commits.
type intakeActivityEvidence struct {
	Visible                bool
	ReauthorizationNeeded  bool
	ScanState              sql.NullString
	PreparationState       sql.NullString
	ProjectionState        sql.NullString
	Queued, Cached         int64
	Inspecting             int64
	CatalogueReady, Failed int64
}

// getIntakeActivity projects only the current caller's safe aggregate across
// every active library membership. The SQL deliberately reads hidden source
// rows only to choose the closed "limited" result; no source identity or
// hidden state leaves this function.
//
// Precedence is stable and deliberately conservative:
//
//  1. A caller-owned DAV source which needs its credential/connection renewed
//     wins, because it is actionable and known to that caller.
//  2. Any source that the caller may not inspect returns limited. We never
//     claim an aggregate is complete or that no source exists in this case.
//  3. For visible sources, a terminal failure precedes active pipeline facts.
//     Discovery then precedes preparation, because a running scan may still
//     change the selected frontier. Caching/inspection use current clean stage
//     evidence only; partial_ready means some catalogue-ready evidence exists
//     while another visible source is not complete.
//  4. no_source is returned only when the caller has active memberships and
//     there are no active bindings in any of them.
//
// Complete describes source discovery/materialization/inspection evidence, not
// derivative readiness or a promise that every photograph is displayable.
func (repository *Repository) getIntakeActivity(ctx context.Context, session identity.Session) (IntakeActivity, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return IntakeActivity{}, fmt.Errorf("begin source intake activity: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return IntakeActivity{}, err
	}

	rows, err := transaction.Query(ctx, `
		WITH memberships AS (
			SELECT membership.library_id, membership.role
			FROM carlina.library_memberships AS membership
			JOIN carlina.users AS member ON member.user_id = membership.user_id
			WHERE membership.user_id=$1::uuid AND membership.state='active' AND member.state='active'
		), bindings AS (
			SELECT binding.source_binding_id, binding.kind, binding.authority_revision,
				binding.active_policy_id, binding.selection_generation, policy.definition_digest AS selection_digest,
				membership.role,
				source_grant.state AS grant_state, source_grant.grant_revision,
				connector.user_id AS connector_user_id, connector.state AS connector_state,
				binding.runtime_available,
				EXISTS(
					SELECT 1 FROM carlina.connector_credentials AS credential
					WHERE credential.connector_account_id=connector.connector_account_id
					  AND credential.secret_kind='app_password' AND credential.state='active'
				) AS credential_active,
				creator.state AS creator_state, creator_membership.state AS creator_membership_state,
				creator_membership.role AS creator_membership_role
			FROM carlina.source_bindings AS binding
			JOIN memberships AS membership ON membership.library_id=binding.library_id
			JOIN carlina.source_selection_policies AS policy
			  ON policy.policy_id=binding.active_policy_id AND policy.source_binding_id=binding.source_binding_id
			LEFT JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id=binding.nextcloud_source_grant_id
			LEFT JOIN carlina.connector_accounts AS connector ON connector.connector_account_id=source_grant.connector_account_id
			LEFT JOIN carlina.users AS creator ON creator.user_id=binding.created_by
			LEFT JOIN carlina.library_memberships AS creator_membership
			  ON creator_membership.library_id=binding.library_id AND creator_membership.user_id=binding.created_by
			WHERE binding.state='active'
		)
		SELECT
			CASE
				WHEN binding.kind='local_readonly'
					AND binding.runtime_available
					AND binding.role IN ('owner','manager','contributor')
					AND binding.creator_state='active' AND binding.creator_membership_state='active'
					AND binding.creator_membership_role IN ('owner','manager','contributor') THEN TRUE
				WHEN binding.kind='nextcloud_dav'
					AND binding.role IN ('owner','manager','contributor')
					AND binding.grant_state='active' AND binding.grant_revision=binding.authority_revision
					AND binding.connector_user_id=$1::uuid AND binding.connector_state='active'
					AND binding.credential_active THEN TRUE
				ELSE FALSE
			END AS visible,
			(binding.kind='nextcloud_dav' AND binding.role IN ('owner','manager','contributor')
				AND binding.connector_user_id=$1::uuid
				AND NOT (binding.grant_state='active' AND binding.grant_revision=binding.authority_revision
					AND binding.connector_state='active' AND binding.credential_active)) AS reauthorization_needed,
			scan.state, preparation.state, projection.projection_state,
			COALESCE(projection.queued_count,0), COALESCE(projection.cached_count,0),
			COALESCE(projection.inspecting_count,0), COALESCE(projection.catalogue_ready_count,0),
			COALESCE(projection.failed_count,0)
		FROM bindings AS binding
		LEFT JOIN LATERAL (
			SELECT scan_id, state
			FROM carlina.source_scans
			WHERE source_binding_id=binding.source_binding_id
			  AND authority_revision=binding.authority_revision
			  AND selection_policy_id=binding.active_policy_id
			  AND selection_generation=binding.selection_generation
			  AND selection_digest=binding.selection_digest
			ORDER BY created_at DESC, scan_id DESC
			LIMIT 1
		) AS scan ON TRUE
		LEFT JOIN LATERAL (
			SELECT preparation.preparation_id, preparation.state
			FROM carlina.source_preparations AS preparation
			WHERE preparation.source_binding_id=binding.source_binding_id AND preparation.scan_id=scan.scan_id
			ORDER BY preparation.created_at DESC, preparation.preparation_id DESC
			LIMIT 1
		) AS preparation ON TRUE
		LEFT JOIN carlina.source_preparation_stage_projections AS projection
			ON projection.preparation_id=preparation.preparation_id
			AND projection.projection_state<>'stale'
			AND carlina.source_preparation_stage_projection_is_current(preparation.preparation_id)
	`, session.User.ID)
	if err != nil {
		return IntakeActivity{}, fmt.Errorf("read source intake activity: %w", err)
	}
	defer rows.Close()
	evidence := make([]intakeActivityEvidence, 0)
	for rows.Next() {
		var item intakeActivityEvidence
		if err := rows.Scan(&item.Visible, &item.ReauthorizationNeeded, &item.ScanState, &item.PreparationState,
			&item.ProjectionState, &item.Queued, &item.Cached, &item.Inspecting, &item.CatalogueReady, &item.Failed); err != nil {
			return IntakeActivity{}, fmt.Errorf("scan source intake activity: %w", err)
		}
		evidence = append(evidence, item)
	}
	if err := rows.Err(); err != nil {
		return IntakeActivity{}, fmt.Errorf("iterate source intake activity: %w", err)
	}
	result := IntakeActivity{State: aggregateIntakeActivity(evidence)}
	if err := transaction.Commit(ctx); err != nil {
		return IntakeActivity{}, fmt.Errorf("commit source intake activity: %w", err)
	}
	return result, nil
}

func aggregateIntakeActivity(evidence []intakeActivityEvidence) IntakeActivityState {
	if len(evidence) == 0 {
		return IntakeActivityNoSource
	}
	for _, item := range evidence {
		if item.ReauthorizationNeeded {
			return IntakeActivityReauthorizationRequired
		}
	}
	for _, item := range evidence {
		if !item.Visible {
			return IntakeActivityLimited
		}
	}

	partialReady := false
	complete := true
	for _, item := range evidence {
		if item.ScanState.String == "failed" || item.ScanState.String == "cancelled" ||
			item.PreparationState.String == "failed" || item.Failed > 0 {
			return IntakeActivityFailed
		}
	}
	for _, item := range evidence {
		if !item.ScanState.Valid || item.ScanState.String == "running" {
			return IntakeActivityDiscovery
		}
	}
	for _, item := range evidence {
		if item.ScanState.String == "completed" && !item.PreparationState.Valid {
			return IntakeActivityDiscoveredNotStarted
		}
		if item.PreparationState.String == "cancelled" {
			return IntakeActivityDiscoveredNotStarted
		}
	}
	for _, item := range evidence {
		// Cached is cumulative evidence: inspected, catalogue-ready photos retain it.
		if item.ProjectionState.String == "clean" && (item.Queued > 0 || item.Cached > item.CatalogueReady+item.Inspecting) {
			return IntakeActivityCaching
		}
	}
	for _, item := range evidence {
		if item.ProjectionState.String == "clean" && item.Inspecting > 0 {
			return IntakeActivityInspecting
		}
	}
	for _, item := range evidence {
		if item.ProjectionState.String == "clean" && item.CatalogueReady > 0 {
			partialReady = true
		}
		if item.ScanState.String != "completed" || item.PreparationState.String != "enqueued" ||
			item.ProjectionState.String != "clean" || item.Queued > 0 || item.Cached > item.CatalogueReady || item.Inspecting > 0 {
			complete = false
		}
	}
	if partialReady && !complete {
		return IntakeActivityPartialReady
	}
	if complete {
		return IntakeActivityComplete
	}
	// A completed source whose fresh aggregate projection is still catching up
	// is truthfully active, but has no safe stage partition yet.
	return IntakeActivityInspecting
}
