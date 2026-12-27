-- Whoever restores many photos can give them stars and hearts at once. Until now
-- the history of these marks took nothing for a photo whose restore was waiting.
CREATE OR REPLACE FUNCTION carlina.validate_asset_preference_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE prior carlina.asset_preference_revisions%ROWTYPE;
DECLARE restored carlina.asset_preference_revisions%ROWTYPE;
DECLARE publication_asset_id uuid;
BEGIN
    -- A mark is for the version of the photo that can be seen now. A photo on its
    -- way back from the trash can be seen like any other.
    SELECT asset.asset_id INTO publication_asset_id
        FROM carlina.assets asset
        JOIN carlina.asset_revisions revision
          ON revision.asset_id = asset.asset_id
         AND revision.library_id = asset.library_id
         AND revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs blob
          ON blob.blob_id = revision.blob_id AND blob.library_id = revision.library_id
        WHERE asset.asset_id = NEW.asset_id AND asset.library_id = NEW.library_id
          AND asset.state IN ('active', 'restore_pending')
          AND asset.current_revision_id = NEW.observed_revision_id
          AND revision.state = 'ready'
          AND blob.state = 'available' AND blob.purpose IN ('original','cache', 'source')
        FOR SHARE OF asset, revision, blob;
    IF publication_asset_id IS NULL THEN
        RAISE EXCEPTION 'asset preference publication must observe the exact current ready deliverable revision' USING ERRCODE = '23514';
    END IF;
    IF NEW.generation = 1 THEN
        IF NEW.supersedes_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first asset preference revision cannot supersede history' USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT * INTO prior FROM carlina.asset_preference_revisions
         WHERE asset_preference_revision_id = NEW.supersedes_revision_id
           AND asset_id = NEW.asset_id AND library_id = NEW.library_id
           AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id;
        IF prior.asset_preference_revision_id IS NULL OR prior.generation <> NEW.generation - 1 THEN
            RAISE EXCEPTION 'asset preference predecessor must be adjacent' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.operation = 'restore' THEN
        SELECT * INTO restored FROM carlina.asset_preference_revisions
         WHERE asset_preference_revision_id = NEW.restores_revision_id
           AND asset_id = NEW.asset_id AND library_id = NEW.library_id
           AND scope_kind = NEW.scope_kind AND scope_user_id = NEW.scope_user_id;
        IF restored.asset_preference_revision_id IS NULL OR restored.generation >= NEW.generation
           OR restored.favorite IS DISTINCT FROM NEW.favorite OR restored.rating IS DISTINCT FROM NEW.rating THEN
            RAISE EXCEPTION 'asset preference restore must exactly clone older owned history' USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.asset_preference_states state
         WHERE state.asset_id=NEW.asset_id AND state.library_id=NEW.library_id
           AND state.scope_kind=NEW.scope_kind AND state.scope_user_id=NEW.scope_user_id
           AND state.generation >= NEW.generation
    ) THEN
        RAISE EXCEPTION 'asset preference revision must be published through its state head' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
