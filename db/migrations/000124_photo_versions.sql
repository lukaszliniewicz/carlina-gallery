-- What a file contains and what it is called are two things. The version says
-- which content a file has: its size, its time and its type, and for a file on
-- this server also which file it is. A new name or place does not change it, and
-- neither does a new ETag.
ALTER TABLE carlina.source_objects
    ADD COLUMN version text NOT NULL GENERATED ALWAYS AS (
        COALESCE(content_length::text, '') || ' '
        || COALESCE(EXTRACT(epoch FROM modified_at AT TIME ZONE 'UTC')::text, etag, '') || ' '
        || COALESCE(media_type, '')
        || CASE identity_kind WHEN 'local_statx' THEN ' ' || external_id ELSE '' END
    ) STORED,
    -- The version that the photo in the gallery was made from. NULL if the file
    -- was never imported.
    ADD COLUMN handled_version text;

-- One import per version, instead of one per name, time and ETag.
ALTER TABLE carlina.source_materializations ADD COLUMN source_version text;

UPDATE carlina.source_materializations AS import
SET source_version = import.source_byte_length || ' '
    || COALESCE(EXTRACT(epoch FROM import.source_modified_at AT TIME ZONE 'UTC')::text, import.source_etag) || ' '
    || import.source_media_type
    || CASE file.identity_kind WHEN 'local_statx' THEN ' ' || file.external_id ELSE '' END
FROM carlina.source_objects AS file
WHERE file.source_object_id = import.source_object_id;

-- A photo that shows something else than its file does now stays hidden.
UPDATE carlina.source_objects AS file
SET handled_version = COALESCE((
    SELECT import.source_version FROM carlina.source_materializations AS import
    WHERE import.source_object_id = file.source_object_id AND import.state = 'cached'
      AND import.revision_id = photo.current_revision_id
    ORDER BY import.source_version = file.version DESC LIMIT 1), '')
FROM carlina.source_assets AS source_asset
JOIN carlina.assets AS photo ON photo.asset_id = source_asset.asset_id
WHERE source_asset.source_object_id = file.source_object_id AND photo.current_revision_id IS NOT NULL;

UPDATE carlina.source_materializations AS import
SET source_version = NULL
FROM (
    SELECT materialization_id, row_number() OVER (
        PARTITION BY source_object_id, source_version
        ORDER BY state = 'cached' DESC, created_at DESC, materialization_id DESC) AS place
    FROM carlina.source_materializations
) AS ranked
WHERE ranked.materialization_id = import.materialization_id AND ranked.place > 1;
ALTER TABLE carlina.source_materializations
    DROP CONSTRAINT source_materializations_source_observation_unique,
    ADD CONSTRAINT source_materializations_version_unique UNIQUE (source_object_id, source_version);
DROP INDEX carlina.source_materializations_source_observation_lookup;

CREATE OR REPLACE FUNCTION carlina.validate_source_materialization_mutation_fence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state = 'cached' AND EXISTS (
        SELECT FROM carlina.source_objects AS file
        WHERE file.source_object_id = NEW.source_object_id AND file.mutation_state <> 'active'
    ) THEN
        RAISE EXCEPTION 'source materialization may not publish while object mutation is pending or trashed' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- The state of the source decides from now on, without that of the account.
UPDATE carlina.source_grants AS source
SET state = 'revoked', revoked_at = clock_timestamp(), updated_at = clock_timestamp(), grant_revision = source.grant_revision + 1
FROM carlina.connector_accounts AS account
WHERE account.connector_account_id = source.connector_account_id
  AND account.state = 'revoked' AND source.state <> 'revoked';

-- The same rule as access.CurrentAssetSourceVisibilitySQL, for triggers. It was
-- written out in two of them.
CREATE FUNCTION carlina.asset_source_permitted(photo uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT FROM carlina.source_assets AS source_asset
        JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
        JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
        JOIN carlina.source_selection_decisions AS decision
          ON decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
        JOIN carlina.users AS owner ON owner.user_id = source.created_by
        JOIN carlina.library_memberships AS membership
          ON membership.library_id = source.library_id AND membership.user_id = source.created_by
        WHERE source_asset.asset_id = photo
          AND file.state = 'active' AND file.mutation_state = 'active'
          AND source.state <> 'revoked' AND decision.action = 'include'
          AND owner.state = 'active' AND membership.state = 'active'
          AND (source.kind = 'nextcloud_dav' OR membership.role IN ('owner', 'manager', 'contributor'))
          AND (file.handled_version <> file.version) IS NOT TRUE
    ) OR EXISTS (
        SELECT FROM carlina.assets AS asset
        JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
        WHERE asset.asset_id = photo AND original.purpose = 'original'
          AND NOT EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = photo)
    )
$$;

CREATE OR REPLACE FUNCTION carlina.analysis_current_asset_visible(p_asset uuid, p_library uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT FROM carlina.assets AS asset
        JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
        WHERE asset.asset_id = p_asset AND asset.library_id = p_library
          AND asset.state = 'active' AND revision.state = 'ready'
          AND (asset.source_attachment_generation = 0
            OR EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = p_asset))
    ) AND carlina.asset_source_permitted(p_asset)
$$;

CREATE OR REPLACE FUNCTION carlina.validate_library_asset_preference_revision() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    prior carlina.library_asset_preference_revisions%ROWTYPE;
    restored carlina.library_asset_preference_revisions%ROWTYPE;
BEGIN
    -- Whoever takes the photo away meanwhile has to wait, or has made this fail.
    PERFORM FROM carlina.source_assets AS source_asset
    JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
    JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
    JOIN carlina.source_selection_decisions AS decision
      ON decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
    JOIN carlina.users AS owner ON owner.user_id = source.created_by
    JOIN carlina.library_memberships AS membership
      ON membership.library_id = source.library_id AND membership.user_id = source.created_by
    WHERE source_asset.asset_id = NEW.asset_id
    FOR SHARE OF source_asset, file, source, decision, owner, membership;
    IF NOT carlina.asset_source_permitted(NEW.asset_id) THEN
        RAISE EXCEPTION 'library preference source authority is not live' USING ERRCODE = '23514';
    END IF;
    PERFORM FROM carlina.assets AS asset
    JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
    JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
    WHERE asset.asset_id = NEW.asset_id AND asset.library_id = NEW.library_id AND asset.state = 'active'
      AND asset.current_revision_id = NEW.observed_revision_id
      AND revision.state = 'ready' AND original.state = 'available'
    FOR SHARE OF asset, revision, original;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'library preference publication must observe exact current ready deliverable source-visible revision' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first library preference cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT * INTO prior FROM carlina.library_asset_preference_revisions
        WHERE library_asset_preference_revision_id = NEW.supersedes_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
        IF prior.library_asset_preference_revision_id IS NULL OR prior.generation <> NEW.generation - 1 THEN
            RAISE EXCEPTION 'library preference predecessor must be adjacent' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.operation = 'restore' THEN
        SELECT * INTO restored FROM carlina.library_asset_preference_revisions
        WHERE library_asset_preference_revision_id = NEW.restores_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
        IF restored.library_asset_preference_revision_id IS NULL OR restored.generation >= NEW.generation
            OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN
            RAISE EXCEPTION 'library preference restore must clone older history' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NOT EXISTS (
        SELECT FROM carlina.library_asset_preference_states
        WHERE asset_id = NEW.asset_id AND library_id = NEW.library_id AND generation >= NEW.generation
    ) THEN
        RAISE EXCEPTION 'library preference revision requires state publication' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
