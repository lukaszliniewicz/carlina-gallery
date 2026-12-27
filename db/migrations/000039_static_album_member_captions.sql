-- Schema 39: append-only captions for one static-album member incarnation.
--
-- A caption belongs to the (album, logical asset, ordinal) membership
-- incarnation, never to an asset globally.  Removing a member leaves its
-- caption history sealed; a later re-add receives a new ordinal and starts
-- without a caption head.

ALTER TABLE carlina.album_revisions DROP CONSTRAINT album_revisions_operation_value;
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_operation_value CHECK (operation IN ('create','rename','archive','reactivate','add','remove','set_cover','clear_cover','set_caption','clear_caption','restore_caption'));
ALTER TABLE carlina.album_revisions DROP CONSTRAINT album_revisions_member_shape;
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_member_shape CHECK (
    (operation IN ('add','remove','set_caption','clear_caption','restore_caption') AND member_asset_id IS NOT NULL AND member_ordinal IS NOT NULL AND member_ordinal > 0)
 OR (operation NOT IN ('add','remove','set_caption','clear_caption','restore_caption') AND member_asset_id IS NULL AND member_ordinal IS NULL)
);

CREATE TABLE carlina.album_member_caption_revisions (
    album_member_caption_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    album_revision_id uuid NOT NULL,
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    member_ordinal bigint NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    predecessor_caption_revision_id uuid,
    restore_caption_revision_id uuid,
    observed_revision_id uuid NOT NULL,
    caption text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT album_member_caption_revisions_parent_fk FOREIGN KEY (album_revision_id, album_id, library_id) REFERENCES carlina.album_revisions (album_revision_id, album_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_caption_revisions_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_caption_revisions_observed_fk FOREIGN KEY (observed_revision_id, library_id) REFERENCES carlina.asset_revisions (revision_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_caption_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT album_member_caption_revisions_ordinal_positive CHECK (member_ordinal > 0),
    CONSTRAINT album_member_caption_revisions_operation CHECK (operation IN ('set_caption','clear_caption','restore_caption')),
    CONSTRAINT album_member_caption_revisions_caption_format CHECK (caption IS NULL OR (caption = btrim(caption) AND caption = normalize(caption, NFC) AND char_length(caption) BETWEEN 1 AND 1000 AND caption !~ '[[:cntrl:]]')),
    CONSTRAINT album_member_caption_revisions_set_shape CHECK (
        (operation='set_caption' AND caption IS NOT NULL AND restore_caption_revision_id IS NULL)
     OR (operation='clear_caption' AND caption IS NULL AND restore_caption_revision_id IS NULL)
     OR (operation='restore_caption' AND restore_caption_revision_id IS NOT NULL)
    ),
    UNIQUE (album_revision_id),
    UNIQUE (album_member_caption_revision_id, album_id, asset_id, library_id, member_ordinal),
    UNIQUE (album_id, asset_id, library_id, member_ordinal, generation),
    CONSTRAINT album_member_caption_revisions_predecessor_fk FOREIGN KEY (predecessor_caption_revision_id, album_id, asset_id, library_id, member_ordinal) REFERENCES carlina.album_member_caption_revisions (album_member_caption_revision_id, album_id, asset_id, library_id, member_ordinal) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_caption_revisions_restore_fk FOREIGN KEY (restore_caption_revision_id, album_id, asset_id, library_id, member_ordinal) REFERENCES carlina.album_member_caption_revisions (album_member_caption_revision_id, album_id, asset_id, library_id, member_ordinal) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_caption_revisions_shape CHECK ((generation = 1 AND predecessor_caption_revision_id IS NULL) OR (generation > 1 AND predecessor_caption_revision_id IS NOT NULL))
);
CREATE INDEX album_member_caption_revisions_history ON carlina.album_member_caption_revisions (album_id, asset_id, library_id, member_ordinal, generation DESC);

CREATE TABLE carlina.album_member_caption_states (
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    member_ordinal bigint NOT NULL,
    generation bigint NOT NULL,
    head_album_member_caption_revision_id uuid NOT NULL,
    caption text,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (album_id, asset_id, member_ordinal),
    CONSTRAINT album_member_caption_states_album_fk FOREIGN KEY (album_id, library_id) REFERENCES carlina.albums (album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT album_member_caption_states_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_caption_states_head_fk FOREIGN KEY (head_album_member_caption_revision_id, album_id, asset_id, library_id, member_ordinal) REFERENCES carlina.album_member_caption_revisions (album_member_caption_revision_id, album_id, asset_id, library_id, member_ordinal) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_caption_states_generation_positive CHECK (generation > 0),
    CONSTRAINT album_member_caption_states_ordinal_positive CHECK (member_ordinal > 0),
    CONSTRAINT album_member_caption_states_caption_format CHECK (caption IS NULL OR (caption = btrim(caption) AND caption = normalize(caption, NFC) AND char_length(caption) BETWEEN 1 AND 1000 AND caption !~ '[[:cntrl:]]'))
);
CREATE INDEX album_member_caption_states_current_item ON carlina.album_member_caption_states (album_id, asset_id, member_ordinal);

CREATE TRIGGER album_member_caption_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.album_member_caption_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE TRIGGER album_member_caption_states_delete_guard BEFORE DELETE ON carlina.album_member_caption_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();

CREATE FUNCTION carlina.reject_published_album_member_caption_insert()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id) THEN
        RAISE EXCEPTION 'published album command caption is immutable' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER album_member_caption_revisions_published_immutable BEFORE INSERT ON carlina.album_member_caption_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_published_album_member_caption_insert();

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
       OR (NEW.operation='clear_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR previous.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT NULL))
       OR (NEW.operation IN ('set_caption','clear_caption','restore_caption') AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id)) THEN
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
    IF NEW.operation IN ('set_caption','clear_caption','restore_caption') AND NOT EXISTS (
        SELECT 1 FROM carlina.album_member_caption_revisions event
        WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id
          AND event.asset_id=NEW.member_asset_id AND event.library_id=NEW.library_id
          AND event.member_ordinal=NEW.member_ordinal AND event.operation=NEW.operation
    ) THEN
        RAISE EXCEPTION 'album caption command requires its immutable caption event' USING ERRCODE='23514';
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

CREATE FUNCTION carlina.validate_album_member_caption_revision()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
DECLARE predecessor carlina.album_member_caption_revisions%ROWTYPE;
DECLARE restored carlina.album_member_caption_revisions%ROWTYPE;
BEGIN
    SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF command.album_revision_id IS NULL OR command.operation<>NEW.operation OR command.member_asset_id IS DISTINCT FROM NEW.asset_id OR command.member_ordinal<>NEW.member_ordinal THEN
        RAISE EXCEPTION 'album caption event must exactly represent its command' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.album_member_states member
        WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id
          AND member.included AND member.ordinal=NEW.member_ordinal
    ) THEN
        RAISE EXCEPTION 'album caption must target the current included member incarnation' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.assets asset
        JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
        JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
        WHERE asset.asset_id=NEW.asset_id AND asset.library_id=NEW.library_id
          AND asset.current_revision_id=NEW.observed_revision_id
          AND asset.state='active' AND revision.state='ready'
          AND blob.state='available' AND blob.purpose IN ('original','cache')
        FOR SHARE OF asset,revision,blob
    ) THEN
        RAISE EXCEPTION 'album caption publication must observe the exact current ready deliverable revision' USING ERRCODE='23514';
    END IF;
    IF NEW.generation=1 THEN
        IF NEW.predecessor_caption_revision_id IS NOT NULL THEN
            RAISE EXCEPTION 'first album caption event cannot have a predecessor' USING ERRCODE='23514';
        END IF;
    ELSE
        SELECT * INTO predecessor FROM carlina.album_member_caption_revisions
        WHERE album_member_caption_revision_id=NEW.predecessor_caption_revision_id AND album_id=NEW.album_id
          AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
        IF predecessor.album_member_caption_revision_id IS NULL OR predecessor.generation<>NEW.generation-1 THEN
            RAISE EXCEPTION 'album caption predecessor must be adjacent and local to its member incarnation' USING ERRCODE='23514';
        END IF;
    END IF;
    IF NEW.operation='set_caption' AND NEW.generation>1 AND NEW.caption IS NOT DISTINCT FROM predecessor.caption THEN
        RAISE EXCEPTION 'album caption set cannot be a no-op' USING ERRCODE='23514';
    END IF;
    IF NEW.operation='clear_caption' AND (NEW.generation=1 OR predecessor.caption IS NULL) THEN
        RAISE EXCEPTION 'album caption clear requires a current nonempty caption' USING ERRCODE='23514';
    END IF;
    IF NEW.operation='restore_caption' THEN
        SELECT * INTO restored FROM carlina.album_member_caption_revisions
        WHERE album_member_caption_revision_id=NEW.restore_caption_revision_id AND album_id=NEW.album_id
          AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
        IF NEW.generation=1 OR restored.album_member_caption_revision_id IS NULL OR restored.generation>=NEW.generation-1 OR NEW.restore_caption_revision_id=NEW.predecessor_caption_revision_id OR NEW.caption IS DISTINCT FROM restored.caption OR NEW.caption IS NOT DISTINCT FROM predecessor.caption THEN
            RAISE EXCEPTION 'album caption restore must exactly clone an earlier noncurrent distinct local snapshot' USING ERRCODE='23514';
        END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=command.generation) THEN
        RAISE EXCEPTION 'album caption command must be published through its state head' USING ERRCODE='23514';
    END IF;
    -- A child event is not merely an annotation on a published parent: every
    -- valid event must be covered by a same-incarnation caption head in this
    -- transaction (or by a later head when several caption commands publish
    -- together). The state validator below still proves that final head is
    -- exact and newest, so >= is intentional here.
    IF NOT EXISTS (
        SELECT 1 FROM carlina.album_member_caption_states state
        WHERE state.album_id=NEW.album_id AND state.asset_id=NEW.asset_id
          AND state.library_id=NEW.library_id AND state.member_ordinal=NEW.member_ordinal
          AND state.generation>=NEW.generation
    ) THEN
        RAISE EXCEPTION 'album caption event must be published through its caption state head' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_member_caption_revisions_valid AFTER INSERT ON carlina.album_member_caption_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_member_caption_revision();

CREATE FUNCTION carlina.validate_album_member_caption_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE event carlina.album_member_caption_revisions%ROWTYPE;
DECLARE newest_generation bigint;
BEGIN
    IF TG_OP='UPDATE' AND (NEW.album_id IS DISTINCT FROM OLD.album_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.member_ordinal<>OLD.member_ordinal OR NEW.generation<>OLD.generation+1) THEN
        RAISE EXCEPTION 'album caption state must advance one generation' USING ERRCODE='23514';
    END IF;
    SELECT * INTO event FROM carlina.album_member_caption_revisions
    WHERE album_member_caption_revision_id=NEW.head_album_member_caption_revision_id AND album_id=NEW.album_id
      AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
    IF event.album_member_caption_revision_id IS NULL OR event.generation<>NEW.generation OR event.caption IS DISTINCT FROM NEW.caption THEN
        RAISE EXCEPTION 'album caption state must equal immutable caption event' USING ERRCODE='23514';
    END IF;
    IF TG_OP='INSERT' AND NEW.generation<>1 THEN
        RAISE EXCEPTION 'album caption state must initialize at generation one' USING ERRCODE='23514';
    END IF;
    SELECT max(generation) INTO newest_generation FROM carlina.album_member_caption_revisions
    WHERE album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
    IF newest_generation IS NULL OR newest_generation<>NEW.generation THEN
        RAISE EXCEPTION 'album caption state must be the newest complete member-incarnation history head' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id
          AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id
          AND member.included AND member.ordinal=NEW.member_ordinal
    ) THEN
        RAISE EXCEPTION 'album caption state may only be advanced for the current included member incarnation' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_member_caption_states_valid AFTER INSERT OR UPDATE ON carlina.album_member_caption_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_member_caption_state();

COMMENT ON TABLE carlina.album_member_caption_revisions IS 'Immutable complete caption snapshots scoped to one static-album member incarnation.';
COMMENT ON TABLE carlina.album_member_caption_states IS 'CAS-protected current caption heads; old member-incarnation rows remain sealed and unreachable.';
