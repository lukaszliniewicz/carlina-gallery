package access

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrSourceAuthorityLost is the neutral shared sentinel for a current asset
// whose source-backed visibility no longer holds. Domain packages may expose
// this exact value through their established error contracts.
var ErrSourceAuthorityLost = errors.New("asset source authority is no longer live")

type SourceAuthorityQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type sourceRevisionState string

const (
	readySourceRevision             sourceRevisionState = "ready"
	pendingInspectionSourceRevision sourceRevisionState = "pending_metadata"
)

// RequireCurrentAssetSourceAuthority rechecks the shared current-source
// predicate after callers have locked its mutable witnesses.
func RequireCurrentAssetSourceAuthority(ctx context.Context, query SourceAuthorityQueryRower, assetID, libraryID string) error {
	return requireCurrentSourceAuthority(ctx, query, assetID, libraryID, readySourceRevision)
}

// RequireCurrentInspectionSourceAuthority checks the same source visibility
// predicate while the current revision is still awaiting inspection.
func RequireCurrentInspectionSourceAuthority(ctx context.Context, query SourceAuthorityQueryRower, assetID, libraryID string) error {
	return requireCurrentSourceAuthority(ctx, query, assetID, libraryID, pendingInspectionSourceRevision)
}

func requireCurrentSourceAuthority(ctx context.Context, query SourceAuthorityQueryRower, assetID, libraryID string, revisionState sourceRevisionState) error {
	if revisionState != readySourceRevision && revisionState != pendingInspectionSourceRevision {
		return ErrSourceAuthorityLost
	}
	managedAttachmentFence := ""
	if revisionState == pendingInspectionSourceRevision {
		managedAttachmentFence = `
		  AND (
			(asset.source_attachment_generation = 0 AND NOT EXISTS (
				SELECT 1 FROM carlina.source_assets AS attached_source
				WHERE attached_source.asset_id = asset.asset_id
				  AND attached_source.library_id = asset.library_id
			))
			OR (asset.source_attachment_generation > 0 AND EXISTS (
				SELECT 1 FROM carlina.source_assets AS attached_source
				WHERE attached_source.asset_id = asset.asset_id
				  AND attached_source.library_id = asset.library_id
			))
		  )`
	}
	var found bool
	err := query.QueryRow(ctx, `
		SELECT TRUE
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id
		 AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
		  AND asset.state = 'active' AND revision.state = $3
		  AND `+CurrentAssetSourceVisibilitySQL+managedAttachmentFence+`
	`, assetID, libraryID, string(revisionState)).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("check current asset source authority: %w", err)
	}
	return nil
}

// LockDerivativeSourceBinding preserves the canonical source-binding before
// asset order. A managed-local result locks the asset exclusively so a source
// attachment cannot race the no-source decision.
func LockDerivativeSourceBinding(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) (string, error) {
	var bindingKind string
	err := transaction.QueryRow(ctx, `
		SELECT binding.kind
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_asset.source_binding_id
		 AND binding.library_id = source_asset.library_id
		WHERE source_asset.asset_id = $1::uuid AND source_asset.library_id = $2::uuid
		FOR UPDATE OF binding
	`, assetID, libraryID).Scan(&bindingKind)
	if errors.Is(err, pgx.ErrNoRows) {
		var managed bool
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.assets AS asset
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.source_attachment_generation = 0
			  AND NOT EXISTS (
				SELECT 1 FROM carlina.source_assets AS source_asset
				WHERE source_asset.asset_id = asset.asset_id
				  AND source_asset.library_id = asset.library_id
			  )
			FOR UPDATE OF asset
		`, assetID, libraryID).Scan(&managed)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrSourceAuthorityLost
		}
		if err != nil {
			return "", fmt.Errorf("lock managed source authority: %w", err)
		}
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("identify source authority: %w", err)
	}
	return bindingKind, nil
}

// LockInspectionSourceBinding locks a present binding before an inspection
// publisher takes its library lock. An asset with no attached source returns
// an empty kind without taking the asset lock, preserving library-before-asset
// order for managed originals.
func LockInspectionSourceBinding(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) (string, error) {
	var bindingKind string
	err := transaction.QueryRow(ctx, `
		SELECT binding.kind
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_asset.source_binding_id
		 AND binding.library_id = source_asset.library_id
		WHERE source_asset.asset_id = $1::uuid AND source_asset.library_id = $2::uuid
		FOR UPDATE OF binding
	`, assetID, libraryID).Scan(&bindingKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("identify inspection source binding: %w", err)
	}
	return bindingKind, nil
}

// LockCurrentAssetSourceAuthority locks each mutable witness used by the
// source-visibility predicate. Binding (or the managed asset) must already be
// locked through LockDerivativeSourceBinding or LockAssetSourceBinding.
func LockCurrentAssetSourceAuthority(ctx context.Context, transaction pgx.Tx, assetID, libraryID, bindingKind string) error {
	return lockCurrentSourceAuthority(ctx, transaction, assetID, libraryID, bindingKind, readySourceRevision)
}

// LockCurrentInspectionSourceAuthority locks source-visibility witnesses for
// an inspection's pending current revision. The binding lock must already be
// held through LockInspectionSourceBinding.
func LockCurrentInspectionSourceAuthority(ctx context.Context, transaction pgx.Tx, assetID, libraryID, bindingKind string) error {
	return lockCurrentSourceAuthority(ctx, transaction, assetID, libraryID, bindingKind, pendingInspectionSourceRevision)
}

func lockCurrentSourceAuthority(ctx context.Context, transaction pgx.Tx, assetID, libraryID, bindingKind string, revisionState sourceRevisionState) error {
	if revisionState != readySourceRevision && revisionState != pendingInspectionSourceRevision {
		return ErrSourceAuthorityLost
	}
	inspectionAttachmentFence := ""
	if revisionState == pendingInspectionSourceRevision {
		inspectionAttachmentFence = " AND asset.source_attachment_generation > 0"
	}
	var locked bool
	var err error
	switch bindingKind {
	case "":
		if revisionState == readySourceRevision {
			return nil
		}
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id
			 AND revision.asset_id = asset.asset_id
			 AND revision.library_id = asset.library_id
			JOIN carlina.blobs AS current_revision_blob
			  ON current_revision_blob.blob_id = revision.blob_id
			 AND current_revision_blob.library_id = revision.library_id
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.state = 'active' AND revision.state = $3
			  AND asset.source_attachment_generation = 0
			  AND current_revision_blob.state = 'available'
			  AND current_revision_blob.purpose = 'original'
			  AND NOT EXISTS (
				SELECT 1 FROM carlina.source_assets AS source_asset
				WHERE source_asset.asset_id = asset.asset_id
				  AND source_asset.library_id = asset.library_id
			  )
			FOR SHARE OF asset
		`, assetID, libraryID, string(revisionState)).Scan(&locked)
	case "nextcloud_dav":
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
			JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = asset.asset_id AND source_asset.library_id = asset.library_id
			JOIN carlina.source_objects AS source_object ON source_object.source_object_id = source_asset.source_object_id AND source_object.source_grant_id = source_asset.source_grant_id AND source_object.connector_account_id = source_asset.connector_account_id AND source_object.library_id = source_asset.library_id
			JOIN carlina.source_materializations AS source_materialization ON source_materialization.source_object_id = source_object.source_object_id AND source_materialization.source_binding_id = source_asset.source_binding_id AND source_materialization.asset_id = source_asset.asset_id AND source_materialization.library_id = source_asset.library_id
			JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id = source_asset.source_grant_id AND source_grant.connector_account_id = source_asset.connector_account_id AND source_grant.library_id = source_asset.library_id
			JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = source_asset.source_binding_id AND source_binding.nextcloud_source_grant_id = source_grant.source_grant_id AND source_binding.source_binding_id = source_grant.source_grant_id AND source_binding.kind = 'nextcloud_dav'
			JOIN carlina.source_selection_policies AS source_policy ON source_policy.policy_id = source_binding.active_policy_id AND source_policy.source_binding_id = source_binding.source_binding_id
			JOIN carlina.source_selection_decisions AS source_decision ON source_decision.source_object_id = source_object.source_object_id AND source_decision.policy_id = source_policy.policy_id AND source_decision.source_binding_id = source_binding.source_binding_id
			JOIN carlina.connector_accounts AS connector_account ON connector_account.connector_account_id = source_asset.connector_account_id
			JOIN carlina.users AS source_owner ON source_owner.user_id = connector_account.user_id
			JOIN carlina.library_memberships AS source_membership ON source_membership.library_id = source_asset.library_id AND source_membership.user_id = connector_account.user_id
			JOIN carlina.connector_credentials AS source_credential ON source_credential.connector_account_id = connector_account.connector_account_id AND source_credential.secret_kind = 'app_password'
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.state = 'active' AND revision.state = $3
			  AND source_materialization.state = 'cached' AND source_materialization.revision_id = asset.current_revision_id
			  AND source_materialization.source_etag = source_object.etag AND source_materialization.source_byte_length = source_object.content_length AND source_materialization.source_media_type = source_object.media_type
			  AND revision.source_filename = source_object.name AND revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at
			  AND source_object.state = 'active' AND source_object.mutation_state = 'active' AND NOT source_object.is_collection
			  AND source_grant.state = 'active' AND source_binding.state = 'active' AND source_decision.action = 'include'
			  AND connector_account.state = 'active' AND source_owner.state = 'active' AND source_membership.state = 'active' AND source_credential.state = 'active'
			`+inspectionAttachmentFence+`
			FOR SHARE OF source_asset, source_object, source_materialization, source_grant, source_binding, source_policy, source_decision, connector_account, source_owner, source_membership, source_credential
		`, assetID, libraryID, string(revisionState)).Scan(&locked)
	case "local_readonly":
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
			JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = asset.asset_id AND source_asset.library_id = asset.library_id
			JOIN carlina.source_objects AS source_object ON source_object.source_object_id = source_asset.source_object_id AND source_object.source_binding_id = source_asset.source_binding_id AND source_object.library_id = source_asset.library_id
			JOIN carlina.source_materializations AS source_materialization ON source_materialization.source_object_id = source_object.source_object_id AND source_materialization.source_binding_id = source_asset.source_binding_id AND source_materialization.asset_id = source_asset.asset_id AND source_materialization.library_id = source_asset.library_id
			JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = source_asset.source_binding_id AND source_binding.library_id = source_asset.library_id AND source_binding.kind = 'local_readonly'
			JOIN carlina.source_selection_policies AS source_policy ON source_policy.policy_id = source_binding.active_policy_id AND source_policy.source_binding_id = source_binding.source_binding_id
			JOIN carlina.source_selection_decisions AS source_decision ON source_decision.source_object_id = source_object.source_object_id AND source_decision.policy_id = source_policy.policy_id AND source_decision.source_binding_id = source_binding.source_binding_id
			JOIN carlina.users AS source_creator ON source_creator.user_id = source_binding.created_by
			JOIN carlina.library_memberships AS source_membership ON source_membership.library_id = source_binding.library_id AND source_membership.user_id = source_binding.created_by
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.state = 'active' AND revision.state = $3
			  AND source_materialization.state = 'cached' AND source_materialization.revision_id = asset.current_revision_id
			  AND source_materialization.source_etag = source_object.etag AND source_materialization.source_byte_length = source_object.content_length AND source_materialization.source_media_type = source_object.media_type
			  AND revision.source_filename = source_object.name AND revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at
			  AND source_object.state = 'active' AND source_object.mutation_state = 'active' AND NOT source_object.is_collection
			  AND source_binding.state = 'active' AND source_binding.runtime_available AND source_decision.action = 'include' AND source_creator.state = 'active'
			  AND source_membership.state = 'active' AND source_membership.role IN ('owner', 'manager', 'contributor')
			`+inspectionAttachmentFence+`
			FOR SHARE OF source_asset, source_object, source_materialization, source_binding, source_policy, source_decision, source_creator, source_membership
		`, assetID, libraryID, string(revisionState)).Scan(&locked)
	default:
		return ErrSourceAuthorityLost
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("lock source authority: %w", err)
	}
	if !locked {
		return ErrSourceAuthorityLost
	}
	return nil
}
