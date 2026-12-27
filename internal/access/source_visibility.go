// Package access contains SQL fragments that are shared by read-side access
// paths without importing a domain repository.
package access

// CurrentAssetSourceVisibilitySQL authorizes the outer asset row against the
// current source of truth. The containing query must expose the outer aliases
// "asset" (carlina.assets) and "current_revision_blob" (the blob referenced by
// asset.current_revision_id). It is deliberately an EXISTS/NOT EXISTS
// predicate: joining the source graph in the outer query would multiply rows
// when credentials or membership history grows.
//
// An asset with a source_assets identity is source-backed and must retain a
// fully live source object and a cached materialization of the exact current
// source version, including its immutable revision filename/modified witness,
// as well as grant, connector, owner, owner membership,
// app-password credential, active DAV binding, and an include decision from
// the binding's current policy. An asset without that identity is managed-local,
// except that a current cache blob is never allowed to fall back to
// managed-local if its source identity was cascaded away.
const CurrentAssetSourceVisibilitySQL = `
	(
		(
		EXISTS (
			SELECT 1
			FROM carlina.source_assets AS source_asset
			JOIN carlina.source_objects AS source_object
			  ON source_object.source_object_id = source_asset.source_object_id
			 AND source_object.source_grant_id = source_asset.source_grant_id
			 AND source_object.connector_account_id = source_asset.connector_account_id
			 AND source_object.library_id = source_asset.library_id
			JOIN carlina.source_materializations AS source_materialization
			  ON source_materialization.source_object_id = source_object.source_object_id
			 AND source_materialization.source_binding_id = source_asset.source_binding_id
			 AND source_materialization.asset_id = source_asset.asset_id
			 AND source_materialization.library_id = source_asset.library_id
			JOIN carlina.asset_revisions AS source_revision
			  ON source_revision.revision_id = source_materialization.revision_id
			 AND source_revision.asset_id = source_asset.asset_id
			 AND source_revision.library_id = source_asset.library_id
			JOIN carlina.source_grants AS source_grant
			  ON source_grant.source_grant_id = source_asset.source_grant_id
			 AND source_grant.connector_account_id = source_asset.connector_account_id
			 AND source_grant.library_id = source_asset.library_id
			JOIN carlina.source_bindings AS source_binding
			  ON source_binding.nextcloud_source_grant_id = source_grant.source_grant_id
			 AND source_binding.source_binding_id = source_grant.source_grant_id
			 AND source_binding.kind = 'nextcloud_dav'
			JOIN carlina.source_selection_policies AS source_selection_policy
			  ON source_selection_policy.policy_id = source_binding.active_policy_id
			 AND source_selection_policy.source_binding_id = source_binding.source_binding_id
			JOIN carlina.source_selection_decisions AS source_selection_decision
			  ON source_selection_decision.source_object_id = source_object.source_object_id
			 AND source_selection_decision.policy_id = source_selection_policy.policy_id
			 AND source_selection_decision.source_binding_id = source_binding.source_binding_id
			JOIN carlina.connector_accounts AS connector_account
			  ON connector_account.connector_account_id = source_asset.connector_account_id
			JOIN carlina.users AS source_owner
			  ON source_owner.user_id = connector_account.user_id
			JOIN carlina.library_memberships AS source_owner_membership
			  ON source_owner_membership.library_id = source_asset.library_id
			 AND source_owner_membership.user_id = connector_account.user_id
			WHERE source_asset.asset_id = asset.asset_id
			  AND source_asset.library_id = asset.library_id
			  AND source_materialization.state = 'cached'
			  AND source_materialization.revision_id = asset.current_revision_id
			  AND source_materialization.source_etag = source_object.etag
			  AND source_materialization.source_byte_length = source_object.content_length
			  AND source_materialization.source_media_type = source_object.media_type
			  AND source_revision.source_filename = source_object.name
			  AND source_revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at
			  AND source_object.state = 'active' AND source_object.mutation_state = 'active'
			  AND NOT source_object.is_collection
			  AND source_grant.state = 'active'
			  AND source_binding.state = 'active'
			  AND source_selection_decision.action = 'include'
			  AND connector_account.state = 'active'
			  AND source_owner.state = 'active'
			  AND source_owner_membership.state = 'active'
			  AND EXISTS (
				SELECT 1
				FROM carlina.connector_credentials AS source_credential
				WHERE source_credential.connector_account_id = connector_account.connector_account_id
				  AND source_credential.secret_kind = 'app_password'
				  AND source_credential.state = 'active'
			  )
		)
		OR EXISTS (
			SELECT 1
			FROM carlina.source_assets AS source_asset
			JOIN carlina.source_objects AS source_object
			  ON source_object.source_object_id = source_asset.source_object_id
			 AND source_object.source_binding_id = source_asset.source_binding_id
			 AND source_object.library_id = source_asset.library_id
			JOIN carlina.source_materializations AS source_materialization
			  ON source_materialization.source_object_id = source_object.source_object_id
			 AND source_materialization.source_binding_id = source_asset.source_binding_id
			 AND source_materialization.asset_id = source_asset.asset_id
			 AND source_materialization.library_id = source_asset.library_id
			JOIN carlina.asset_revisions AS source_revision
			  ON source_revision.revision_id = source_materialization.revision_id
			 AND source_revision.asset_id = source_asset.asset_id
			 AND source_revision.library_id = source_asset.library_id
			JOIN carlina.source_bindings AS source_binding
			  ON source_binding.source_binding_id = source_asset.source_binding_id
			 AND source_binding.library_id = source_asset.library_id
			 AND source_binding.kind = 'local_readonly'
			JOIN carlina.source_selection_policies AS source_selection_policy
			  ON source_selection_policy.policy_id = source_binding.active_policy_id
			 AND source_selection_policy.source_binding_id = source_binding.source_binding_id
			JOIN carlina.source_selection_decisions AS source_selection_decision
			  ON source_selection_decision.source_object_id = source_object.source_object_id
			 AND source_selection_decision.policy_id = source_selection_policy.policy_id
			 AND source_selection_decision.source_binding_id = source_binding.source_binding_id
			JOIN carlina.users AS source_creator ON source_creator.user_id = source_binding.created_by
			JOIN carlina.library_memberships AS source_creator_membership
			  ON source_creator_membership.library_id = source_binding.library_id
			 AND source_creator_membership.user_id = source_binding.created_by
			WHERE source_asset.asset_id = asset.asset_id
			  AND source_asset.library_id = asset.library_id
			  AND source_materialization.state = 'cached'
			  AND source_materialization.revision_id = asset.current_revision_id
			  AND source_materialization.source_etag = source_object.etag
			  AND source_materialization.source_byte_length = source_object.content_length
			  AND source_materialization.source_media_type = source_object.media_type
			  AND source_revision.source_filename = source_object.name
			  AND source_revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at
			  AND source_object.state = 'active' AND source_object.mutation_state = 'active'
			  AND NOT source_object.is_collection
			  AND source_binding.state = 'active'
			  AND source_binding.runtime_available
			  AND source_selection_decision.action = 'include'
			  AND source_creator.state = 'active'
			  AND source_creator_membership.state = 'active'
			  AND source_creator_membership.role IN ('owner', 'manager', 'contributor')
		)
		)
		OR (
			NOT EXISTS (
				SELECT 1
				FROM carlina.source_assets AS managed_local_source_asset
				WHERE managed_local_source_asset.asset_id = asset.asset_id
				  AND managed_local_source_asset.library_id = asset.library_id
			)
			AND current_revision_blob.purpose = 'original'
		)
	)
`
