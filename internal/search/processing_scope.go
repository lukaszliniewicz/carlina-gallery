package search

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type embeddingSourceScope struct {
	ID, PolicyID         string
	Authority, Selection int64
	Processing           source.ProcessingSelectionSnapshot
}

// These checks describe live enrollment, never a folder selection decision.
const embeddingLiveBindingSQL = `binding.state='active' AND binding.authority_revision>0
 AND binding.selection_generation>0 AND binding.active_policy_id IS NOT NULL
 AND ((binding.kind='local_readonly' AND binding.runtime_available AND EXISTS (
 SELECT 1 FROM carlina.users creator JOIN carlina.library_memberships member ON member.user_id=creator.user_id
 WHERE creator.user_id=binding.created_by AND creator.state='active' AND member.library_id=binding.library_id
 AND member.state='active' AND member.role IN ('owner','manager','contributor')))
 OR (binding.kind='nextcloud_dav' AND EXISTS (
 SELECT 1 FROM carlina.source_grants grant_row JOIN carlina.connector_accounts connector ON connector.connector_account_id=grant_row.connector_account_id
 JOIN carlina.users owner ON owner.user_id=connector.user_id
 JOIN carlina.library_memberships member ON member.user_id=owner.user_id AND member.library_id=grant_row.library_id
 WHERE grant_row.source_grant_id=binding.nextcloud_source_grant_id AND grant_row.library_id=binding.library_id
 AND grant_row.state='active' AND connector.state='active' AND owner.state='active' AND member.state='active'
 AND EXISTS(SELECT 1 FROM carlina.connector_credentials credential WHERE credential.connector_account_id=connector.connector_account_id
 AND credential.secret_kind='app_password' AND credential.state='active'))))`

func approveEmbeddingBindingTx(ctx context.Context, tx pgx.Tx, userID, libraryID, bindingID string) error {
	var approved bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM carlina.source_bindings binding JOIN carlina.library_memberships member
 ON member.library_id=binding.library_id AND member.user_id=$1::uuid AND member.state='active'
 JOIN carlina.users actor ON actor.user_id=member.user_id AND actor.state='active'
 WHERE binding.source_binding_id=$3::uuid AND binding.library_id=$2::uuid AND `+embeddingLiveBindingSQL+`
 AND member.role IN ('owner','manager') AND (
 (binding.kind='local_readonly' AND member.role='owner') OR
 (binding.kind='nextcloud_dav' AND EXISTS(SELECT 1 FROM carlina.source_grants grant_row
 JOIN carlina.connector_accounts connector ON connector.connector_account_id=grant_row.connector_account_id
 WHERE grant_row.source_grant_id=binding.nextcloud_source_grant_id AND connector.user_id=$1::uuid))))`, userID, libraryID, bindingID).Scan(&approved)
	if err != nil {
		return fmt.Errorf("check embedding disclosure authority: %w", err)
	}
	if !approved {
		return ErrForbidden
	}
	return nil
}

func captureEmbeddingSourcesTx(ctx context.Context, tx pgx.Tx, request CreateRunRequest, requiresDisclosure bool) ([]embeddingSourceScope, error) {
	if requiresDisclosure && (!request.ApproveExternalProcessing || (len(request.SourceBindingIDs) == 0 && !request.AllowManaged)) {
		return nil, ErrForbidden
	}
	if requiresDisclosure {
		var manager bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.users actor JOIN carlina.library_memberships member ON member.user_id=actor.user_id
  WHERE actor.user_id=$1::uuid AND actor.state='active' AND member.library_id=$2::uuid AND member.state='active' AND member.role IN ('owner','manager'))`, request.CreatedBy, request.LibraryID).Scan(&manager); err != nil {
			return nil, err
		}
		if !manager {
			return nil, ErrForbidden
		}
	}
	ids := request.SourceBindingIDs
	if ids == nil && !requiresDisclosure {
		rows, err := tx.Query(ctx, `SELECT binding.source_binding_id::text FROM carlina.source_bindings binding WHERE binding.library_id=$1::uuid AND `+embeddingLiveBindingSQL+` ORDER BY binding.source_binding_id LIMIT 257`, request.LibraryID)
		if err != nil {
			return nil, fmt.Errorf("list embedding enrollment: %w", err)
		}
		ids = make([]string, 0)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(ids) > 256 {
			return nil, ErrInvalidInput
		}
	}
	scopes := make([]embeddingSourceScope, 0, len(ids))
	for _, id := range ids {
		scope := embeddingSourceScope{ID: id}
		err := tx.QueryRow(ctx, `SELECT active_policy_id::text,authority_revision,selection_generation FROM carlina.source_bindings binding
   WHERE binding.source_binding_id=$1::uuid AND binding.library_id=$2::uuid AND `+embeddingLiveBindingSQL+` FOR SHARE OF binding`, id, request.LibraryID).Scan(&scope.PolicyID, &scope.Authority, &scope.Selection)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrForbidden
		}
		if err != nil {
			return nil, fmt.Errorf("lock embedding enrollment: %w", err)
		}
		scopes = append(scopes, scope)
	}
	// All binding locks precede any source/principal locks.
	for i := range scopes {
		if requiresDisclosure {
			if err := approveEmbeddingBindingTx(ctx, tx, request.CreatedBy, request.LibraryID, scopes[i].ID); err != nil {
				return nil, err
			}
		}
		snapshot, err := source.ReadProcessingSelectionTx(ctx, tx, scopes[i].ID, source.ProcessingEmbedding)
		if errors.Is(err, source.ErrConflict) {
			return nil, ErrForbidden
		}
		if err != nil {
			return nil, err
		}
		scopes[i].Processing = snapshot
	}
	return scopes, nil
}

func insertEmbeddingSourcesTx(ctx context.Context, tx pgx.Tx, runID, libraryID string, scopes []embeddingSourceScope) error {
	for _, scope := range scopes {
		var policy any
		if scope.Processing.PolicyID != "" {
			policy = scope.Processing.PolicyID
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.embedding_run_source_scopes(run_id,library_id,source_binding_id,authority_revision,
   selection_policy_id,selection_generation,processing_generation,processing_policy_id)
   VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5::uuid,$6,$7,$8::uuid)`, runID, libraryID, scope.ID, scope.Authority, scope.PolicyID, scope.Selection, scope.Processing.Generation, policy); err != nil {
			return fmt.Errorf("persist embedding enrollment: %w", err)
		}
	}
	return nil
}

// The caller has locked the derivative scope. Acquire all enrolled bindings in
// deterministic order before provider/run/item/job/asset locks. Stale source
// generations remain item-level neutral exclusions, not provider failures.
func prelockEmbeddingProcessingTx(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT binding.source_binding_id FROM carlina.embedding_run_source_scopes scope
 JOIN carlina.source_bindings binding ON binding.source_binding_id=scope.source_binding_id AND binding.library_id=scope.library_id
 WHERE scope.run_id=$1::uuid ORDER BY binding.source_binding_id FOR SHARE OF binding`, runID)
	if err != nil {
		return false, fmt.Errorf("prelock embedding source scopes: %w", err)
	}
	for rows.Next() {
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	var current bool
	err = tx.QueryRow(ctx, `SELECT run.processing_scope_version=1 AND (NOT (run.disclosure_approved OR provider.requires_disclosure) OR run.processing_provider_config_digest=provider.config_digest)
 AND (NOT provider.requires_disclosure OR run.disclosure_approved)
 FROM carlina.embedding_runs run JOIN carlina.embedding_spaces space ON space.space_id=run.space_id
 JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id WHERE run.run_id=$1::uuid`, runID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	return current, err
}

func processingItemEligibleTx(ctx context.Context, tx pgx.Tx, runID, assetID, libraryID, revisionID string, requireEligible bool) (bool, error) {
	var bindingID, policyID, userID string
	var generation int64
	var requiresDisclosure, eligible bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(item.processing_source_binding_id::text,''),COALESCE(scope.processing_policy_id::text,''),
 COALESCE(scope.processing_generation,0),run.created_by::text,(provider.requires_disclosure OR run.disclosure_approved),item.processing_eligible
 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id AND run.library_id=item.library_id
 JOIN carlina.embedding_spaces space ON space.space_id=run.space_id JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 JOIN carlina.assets asset ON asset.asset_id=item.asset_id AND asset.library_id=item.library_id
 LEFT JOIN carlina.embedding_run_source_scopes scope ON scope.run_id=item.run_id AND scope.source_binding_id=item.processing_source_binding_id
 LEFT JOIN carlina.source_bindings binding ON binding.source_binding_id=scope.source_binding_id AND binding.library_id=scope.library_id
 WHERE item.run_id=$1::uuid AND item.asset_id=$2::uuid AND item.library_id=$3::uuid AND item.revision_id=$4::uuid
 AND run.processing_scope_version=1 AND (NOT (run.disclosure_approved OR provider.requires_disclosure) OR run.processing_provider_config_digest=provider.config_digest)
 AND (NOT provider.requires_disclosure OR run.disclosure_approved)
 AND (NOT (run.disclosure_approved OR provider.requires_disclosure) OR EXISTS (
 SELECT 1 FROM carlina.users actor JOIN carlina.library_memberships manager ON manager.user_id=actor.user_id
 WHERE actor.user_id=run.created_by AND actor.state='active' AND manager.library_id=run.library_id
 AND manager.state='active' AND manager.role IN ('owner','manager')))
 AND asset.current_revision_id=item.revision_id AND asset.state='active'
 AND asset.source_attachment_generation=item.source_attachment_generation
 AND ((item.processing_source_binding_id IS NULL AND run.allow_managed AND item.source_attachment_generation=0
 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=item.asset_id AND attached.library_id=item.library_id))
 OR (scope.source_binding_id IS NOT NULL AND binding.state='active' AND binding.authority_revision=scope.authority_revision
 AND binding.selection_generation=scope.selection_generation AND binding.active_policy_id=scope.selection_policy_id
 AND EXISTS(SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=item.asset_id AND attached.library_id=item.library_id
 AND attached.source_binding_id=item.processing_source_binding_id))) FOR SHARE OF asset`, runID, assetID, libraryID, revisionID).Scan(&bindingID, &policyID, &generation, &userID, &requiresDisclosure, &eligible)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check embedding item processing tuple: %w", err)
	}
	if requireEligible && !eligible {
		return false, nil
	}
	if bindingID == "" {
		return true, nil
	}
	if requiresDisclosure {
		if err := approveEmbeddingBindingTx(ctx, tx, userID, libraryID, bindingID); errors.Is(err, ErrForbidden) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return source.ProcessingAssetEligibleTx(ctx, tx, assetID, libraryID, source.ProcessingSelectionSnapshot{SourceBindingID: bindingID, Purpose: source.ProcessingEmbedding, Generation: generation, PolicyID: policyID})
}
