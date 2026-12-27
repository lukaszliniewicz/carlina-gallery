-- Switching an account off keeps the person from signing in and nothing else, so
-- the photos of their folders stay visible.
CREATE OR REPLACE FUNCTION carlina.asset_source_permitted(photo uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT FROM carlina.source_assets AS source_asset
        JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
        JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
        JOIN carlina.source_selection_decisions AS decision
          ON decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
        JOIN carlina.library_memberships AS membership
          ON membership.library_id = source.library_id AND membership.user_id = source.created_by
        WHERE source_asset.asset_id = photo
          AND file.state = 'active' AND file.mutation_state = 'active'
          AND source.state <> 'revoked' AND decision.action = 'include'
          AND membership.state = 'active'
          AND (source.kind = 'nextcloud_dav' OR membership.role IN ('owner', 'manager', 'contributor'))
    ) OR EXISTS (
        SELECT FROM carlina.assets AS asset
        JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
        WHERE asset.asset_id = photo AND original.purpose = 'original'
          AND NOT EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = photo)
    )
$$;
