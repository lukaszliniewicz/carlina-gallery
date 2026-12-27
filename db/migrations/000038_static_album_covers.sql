-- Schema 38: append-only static-album cover selection.
--
-- Covers name a logical, currently included asset. They are complete command
-- snapshots, not mutable decoration; browser views hydrate a currently
-- authorized media projection separately and never disclose this raw identity.

ALTER TABLE carlina.album_revisions ADD COLUMN cover_asset_id uuid;
ALTER TABLE carlina.album_revisions ADD COLUMN cover_observed_revision_id uuid;
ALTER TABLE carlina.album_states ADD COLUMN cover_asset_id uuid;

ALTER TABLE carlina.album_revisions DROP CONSTRAINT album_revisions_operation_value;
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_operation_value CHECK (operation IN ('create','rename','archive','reactivate','add','remove','set_cover','clear_cover'));
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_cover_asset_fk FOREIGN KEY (cover_asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE carlina.album_states ADD CONSTRAINT album_states_cover_asset_fk FOREIGN KEY (cover_asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id) DEFERRABLE INITIALLY DEFERRED;

-- Historical schema-36 snapshots are explicitly no-cover.  These checks make
-- the new authority unambiguous and stop direct SQL from smuggling a cover into
-- a metadata/member command.
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_cover_shape CHECK (
    (operation='set_cover' AND cover_asset_id IS NOT NULL AND cover_observed_revision_id IS NOT NULL)
 OR (operation<>'set_cover' AND cover_observed_revision_id IS NULL
     AND (operation NOT IN ('create','clear_cover') OR cover_asset_id IS NULL))
);

CREATE OR REPLACE FUNCTION carlina.validate_album_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous carlina.album_revisions%ROWTYPE;
BEGIN
    IF NEW.operation = 'create' THEN
        IF NEW.archived OR NEW.next_ordinal <> 1 OR NEW.cover_asset_id IS NOT NULL THEN
            RAISE EXCEPTION 'album create snapshot must be active, no-cover, and ordinal one' USING ERRCODE='23514';
        END IF;
        IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN
            RAISE EXCEPTION 'album create must be published through its state head' USING ERRCODE='23514';
        END IF;
        RETURN NULL;
    END IF;
    SELECT * INTO previous FROM carlina.album_revisions WHERE album_revision_id=NEW.predecessor_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF previous.album_revision_id IS NULL OR previous.generation <> NEW.generation-1 THEN
        RAISE EXCEPTION 'album command predecessor must be adjacent' USING ERRCODE='23514';
    END IF;
    IF (NEW.operation='rename' AND (previous.archived OR NEW.name IS NOT DISTINCT FROM previous.name OR NEW.archived IS DISTINCT FROM previous.archived OR NEW.next_ordinal <> previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='archive' AND (previous.archived OR NOT NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='reactivate' AND (NOT previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='add' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.member_ordinal <> previous.next_ordinal OR NEW.next_ordinal <> previous.next_ordinal+1 OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='remove' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM CASE WHEN previous.cover_asset_id=NEW.member_asset_id THEN NULL ELSE previous.cover_asset_id END))
       OR (NEW.operation='set_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR NEW.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='clear_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR previous.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT NULL)) THEN
        RAISE EXCEPTION 'album command snapshot is inconsistent with predecessor' USING ERRCODE='23514';
    END IF;
    IF NEW.operation IN ('add','remove') AND NOT EXISTS (
        SELECT 1 FROM carlina.album_member_revisions event
        WHERE event.album_revision_id=NEW.album_revision_id
          AND event.album_id=NEW.album_id AND event.library_id=NEW.library_id
          AND event.asset_id=NEW.member_asset_id AND event.operation=NEW.operation
          AND event.ordinal=NEW.member_ordinal
    ) THEN
        RAISE EXCEPTION 'album member command requires its immutable member event' USING ERRCODE='23514';
    END IF;
    IF NEW.cover_asset_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM carlina.album_member_states member
         WHERE member.album_id=NEW.album_id AND member.library_id=NEW.library_id
           AND member.asset_id=NEW.cover_asset_id AND member.included
    ) THEN
        RAISE EXCEPTION 'album cover must be an included member' USING ERRCODE='23514';
    END IF;
    IF NEW.operation='set_cover' AND NOT EXISTS (
        SELECT 1 FROM carlina.assets asset
        JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
        JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
        WHERE asset.asset_id=NEW.cover_asset_id AND asset.library_id=NEW.library_id
          AND asset.current_revision_id=NEW.cover_observed_revision_id
          AND asset.state='active' AND revision.state='ready'
          AND blob.state='available' AND blob.purpose IN ('original','cache')
        FOR SHARE OF asset,revision,blob
    ) THEN
        RAISE EXCEPTION 'album cover publication must observe the exact current ready deliverable revision' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN
        RAISE EXCEPTION 'album command must be published through its state head' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_album_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
BEGIN
    IF TG_OP='UPDATE' AND (NEW.album_id IS DISTINCT FROM OLD.album_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation <> OLD.generation+1) THEN
        RAISE EXCEPTION 'album state must advance one generation' USING ERRCODE='23514';
    END IF;
    SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.head_album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF command.album_revision_id IS NULL OR command.generation<>NEW.generation OR command.name IS DISTINCT FROM NEW.name OR command.archived IS DISTINCT FROM NEW.archived OR command.next_ordinal<>NEW.next_ordinal OR command.cover_asset_id IS DISTINCT FROM NEW.cover_asset_id THEN
        RAISE EXCEPTION 'album state must equal immutable command snapshot' USING ERRCODE='23514';
    END IF;
    IF NEW.cover_asset_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id AND member.library_id=NEW.library_id AND member.asset_id=NEW.cover_asset_id AND member.included) THEN
        RAISE EXCEPTION 'album state cover must be an included member' USING ERRCODE='23514';
    END IF;
    IF TG_OP='INSERT' AND (NEW.generation<>1 OR command.operation<>'create') THEN
        RAISE EXCEPTION 'album state must initialize from generation-one create command' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;

-- Provenance must be a live session owned by the declared actor, not merely two
-- independently valid foreign keys. This is deferred for the same reason as
-- the existing immutable command/head publication links.
CREATE FUNCTION carlina.validate_album_revision_provenance()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM carlina.sessions session WHERE session.session_id=NEW.created_by_session_id AND session.user_id=NEW.created_by_user_id) THEN
        RAISE EXCEPTION 'album command session must belong to command user' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_revisions_provenance_valid AFTER INSERT ON carlina.album_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_revision_provenance();

COMMENT ON COLUMN carlina.album_revisions.cover_asset_id IS 'Logical selected cover snapshot; never a public browser identity.';
COMMENT ON COLUMN carlina.album_revisions.cover_observed_revision_id IS 'Private exact-current revision fence for set-cover publication; not a durable cover binding.';
