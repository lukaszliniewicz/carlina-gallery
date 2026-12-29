-- The lists of the old page noticed changes by a counter for each library or
-- person. Nobody reads these counters any more.
DROP TRIGGER libraries_catalog_library_preference_projection_seed ON carlina.libraries;
DROP TRIGGER libraries_catalog_tag_projection_seed ON carlina.libraries;
DROP TRIGGER library_asset_preference_revisions_publication_authority ON carlina.library_asset_preference_revisions;
DROP TRIGGER library_asset_preference_states_epoch_link ON carlina.library_asset_preference_states;
DROP TRIGGER asset_preference_states_projection_epoch_link ON carlina.asset_preference_states;
DROP TRIGGER user_tag_states_catalog_tag_projection_epoch_link ON carlina.user_tag_states;
DROP TABLE carlina.catalog_library_preference_projection_states, carlina.catalog_preference_projection_user_states,
    carlina.catalog_tag_projection_library_states, carlina.capture_date_correction_library_states;
DROP FUNCTION carlina.seed_catalog_library_preference_projection_after_library_insert(),
    carlina.seed_catalog_tag_projection_after_library_insert(),
    carlina.stamp_catalog_library_preference_projection_xid(), carlina.stamp_catalog_preference_projection_user_state_xid(),
    carlina.stamp_catalog_tag_projection_library_state_xid(),
    carlina.validate_catalog_library_preference_projection_state(), carlina.validate_catalog_preference_projection_user_state(),
    carlina.validate_catalog_tag_projection_library_state(),
    carlina.reject_catalog_preference_projection_user_state_delete(), carlina.reject_catalog_tag_projection_library_state_delete(),
    carlina.validate_library_asset_preference_publication_authority(), carlina.validate_library_asset_preference_epoch_link(),
    carlina.validate_asset_preference_projection_epoch_link(), carlina.validate_user_tag_projection_epoch_link();

-- The stars of a file counted no more after somebody had only taken back the heart
-- of the library.
CREATE OR REPLACE VIEW carlina.photo_file_ratings AS
SELECT asset.asset_id, asset.library_id, details.rating
FROM carlina.photo_details AS details
JOIN carlina.assets AS asset ON asset.current_revision_id = details.revision_id
WHERE details.rating <> 0 AND NOT EXISTS (
    SELECT FROM carlina.library_asset_preference_revisions AS person
    WHERE person.asset_id = asset.asset_id AND person.rating IS NOT NULL
);

-- One change was one request, which could come twice, and could bring back an
-- earlier entry. Now an undo is a new change. What an entry does follows from what
-- it says. Tags of people never had a confidence, and dates only one rule.
ALTER TABLE carlina.asset_preference_revisions
    DROP COLUMN operation, DROP COLUMN restores_revision_id, DROP COLUMN idempotency_key, DROP COLUMN command_sha256;
ALTER TABLE carlina.library_asset_preference_revisions
    DROP COLUMN operation, DROP COLUMN restores_revision_id, DROP COLUMN idempotency_key, DROP COLUMN command_sha256;
ALTER TABLE carlina.asset_location_authority_revisions
    DROP COLUMN operation, DROP COLUMN restores_authority_revision_id, DROP COLUMN idempotency_key, DROP COLUMN command_sha256;
ALTER TABLE carlina.user_tag_revisions
    DROP COLUMN operation, DROP COLUMN restores_revision_id, DROP COLUMN idempotency_key, DROP COLUMN command_sha256,
    DROP COLUMN source, DROP COLUMN confidence, DROP COLUMN salience;
ALTER TABLE carlina.capture_date_correction_revisions
    DROP COLUMN operation, DROP COLUMN restores_revision_id, DROP COLUMN idempotency_key, DROP COLUMN command_sha256,
    DROP COLUMN authority, DROP COLUMN rule_version,
    ADD CONSTRAINT capture_date_correction_revisions_shape CHECK (
        (offset_minutes IS NULL) = (resolved_at IS NULL) AND (captured_local IS NOT NULL OR offset_minutes IS NULL AND NOT day_only)),
    ADD CONSTRAINT capture_date_correction_revisions_utc_derivation CHECK (
        resolved_at = (captured_local - make_interval(mins => offset_minutes)) AT TIME ZONE 'UTC');

CREATE OR REPLACE FUNCTION carlina.validate_asset_preference_revision_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- A mark is for the version of the photo that can be seen now. A photo on its
    -- way back from the trash can be seen like any other.
    PERFORM FROM carlina.assets AS asset
    JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
    JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
    WHERE asset.asset_id = NEW.asset_id AND asset.library_id = NEW.library_id
      AND asset.state IN ('active', 'restore_pending') AND asset.current_revision_id = NEW.observed_revision_id
      AND revision.state = 'ready' AND original.state = 'available' AND original.purpose IN ('original', 'cache', 'source')
    FOR SHARE OF asset, revision, original;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'asset preference publication must observe the exact current ready deliverable revision' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first asset preference revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.asset_preference_revisions
        WHERE asset_preference_revision_id = NEW.supersedes_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id
          AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'asset preference predecessor must be adjacent' USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT FROM carlina.asset_preference_states
        WHERE asset_id = NEW.asset_id AND library_id = NEW.library_id
          AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id AND generation >= NEW.generation
    ) THEN
        RAISE EXCEPTION 'asset preference revision must be published through its state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_library_asset_preference_revision() RETURNS trigger LANGUAGE plpgsql AS $$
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
    ELSIF NOT EXISTS (
        SELECT FROM carlina.library_asset_preference_revisions
        WHERE library_asset_preference_revision_id = NEW.supersedes_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'library preference predecessor must be adjacent' USING ERRCODE = '23514';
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

CREATE OR REPLACE FUNCTION carlina.validate_capture_date_correction_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first capture date correction cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.capture_date_correction_revisions
        WHERE correction_revision_id = NEW.supersedes_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'capture date correction predecessor generation mismatch' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_capture_date_correction_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    head carlina.capture_date_correction_revisions%ROWTYPE;
BEGIN
    IF NEW.head_correction_revision_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT * INTO head FROM carlina.capture_date_correction_revisions
    WHERE correction_revision_id = NEW.head_correction_revision_id AND asset_id = NEW.asset_id AND library_id = NEW.library_id;
    IF head.generation IS DISTINCT FROM NEW.generation THEN
        RAISE EXCEPTION 'capture date correction state head generation mismatch' USING ERRCODE = '23514';
    END IF;
    IF NEW.active_correction_revision_id IS DISTINCT FROM (CASE WHEN head.captured_local IS NOT NULL THEN head.correction_revision_id END) THEN
        RAISE EXCEPTION 'the active capture date correction must be the head, unless that has no date' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_asset_location_authority_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_authority_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first location authority cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.asset_location_authority_revisions
        WHERE authority_revision_id = NEW.supersedes_authority_revision_id
          AND asset_id = NEW.asset_id AND library_id = NEW.library_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'location authority predecessor generation mismatch' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_user_tag_revision_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.taxonomy_states
        WHERE library_id = NEW.library_id AND generation = NEW.taxonomy_generation AND active_taxonomy_version_id = NEW.taxonomy_version_id
    ) THEN
        RAISE EXCEPTION 'user tags must reference the current active taxonomy version' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first user tag revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSIF NOT EXISTS (
        SELECT FROM carlina.user_tag_revisions
        WHERE user_tag_revision_id = NEW.supersedes_revision_id AND generation = NEW.generation - 1
    ) THEN
        RAISE EXCEPTION 'user tag predecessor generation mismatch' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        SELECT FROM carlina.user_tag_revision_members AS member
        WHERE member.user_tag_revision_id = NEW.user_tag_revision_id AND NOT EXISTS (
            SELECT FROM carlina.taxonomy_version_nodes AS node
            WHERE node.taxonomy_version_id = NEW.taxonomy_version_id AND node.node_id = member.node_id)
    ) THEN
        RAISE EXCEPTION 'user tags must be tags of the library' USING ERRCODE = '23514';
    END IF;
    -- Only one of the five groups is of this kind, and its tags are too.
    IF (
        SELECT count(*) FROM carlina.user_tag_revision_members AS member
        JOIN carlina.taxonomy_version_nodes AS node
          ON node.taxonomy_version_id = NEW.taxonomy_version_id AND node.node_id = member.node_id AND node.cardinality = 'single'
        WHERE member.user_tag_revision_id = NEW.user_tag_revision_id
    ) > 1 THEN
        RAISE EXCEPTION 'single-cardinality taxonomy facet accepts one leaf' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
