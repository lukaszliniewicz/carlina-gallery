-- Schema 40: append-only manual order for static-album member incarnations.
--
-- The existing member ordinal remains immutable incarnation identity (and is
-- already caption authority). Ordering is a distinct private sparse-rank
-- authority. A removal publishes an excluded order head so the active frontier
-- stays on a partial current-order index; a re-add has a fresh ordinal and a
-- new generation-one order authority.

ALTER TABLE carlina.album_revisions DROP CONSTRAINT album_revisions_operation_value;
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_operation_value CHECK (operation IN ('create','rename','archive','reactivate','add','remove','set_cover','clear_cover','set_caption','clear_caption','restore_caption','move_member'));
ALTER TABLE carlina.album_revisions DROP CONSTRAINT album_revisions_member_shape;
ALTER TABLE carlina.album_revisions ADD CONSTRAINT album_revisions_member_shape CHECK (
    (operation IN ('add','remove','set_caption','clear_caption','restore_caption','move_member') AND member_asset_id IS NOT NULL AND member_ordinal IS NOT NULL AND member_ordinal > 0)
 OR (operation NOT IN ('add','remove','set_caption','clear_caption','restore_caption','move_member') AND member_asset_id IS NULL AND member_ordinal IS NULL)
);

CREATE TABLE carlina.album_member_order_bootstraps (
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    member_ordinal bigint NOT NULL,
    PRIMARY KEY (album_id, asset_id, member_ordinal),
    CONSTRAINT album_member_order_bootstraps_album_fk FOREIGN KEY (album_id, library_id) REFERENCES carlina.albums (album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT album_member_order_bootstraps_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_order_bootstraps_ordinal_positive CHECK (member_ordinal > 0)
);

CREATE TABLE carlina.album_member_order_revisions (
    album_member_order_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    album_revision_id uuid,
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    member_ordinal bigint NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    predecessor_order_revision_id uuid,
    observed_revision_id uuid,
    rank numeric NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT album_member_order_revisions_parent_fk FOREIGN KEY (album_revision_id, album_id, library_id) REFERENCES carlina.album_revisions (album_revision_id, album_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_order_revisions_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_order_revisions_observed_fk FOREIGN KEY (observed_revision_id, library_id) REFERENCES carlina.asset_revisions (revision_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_order_revisions_ordinal_positive CHECK (member_ordinal > 0),
    CONSTRAINT album_member_order_revisions_generation_positive CHECK (generation > 0),
	CONSTRAINT album_member_order_revisions_rank_pageable CHECK (rank > -(10::numeric^64) AND rank < 10::numeric^64 AND scale(rank) <= 64),
    CONSTRAINT album_member_order_revisions_operation CHECK (operation IN ('bootstrap','add','remove','move_member')),
    CONSTRAINT album_member_order_revisions_parent_shape CHECK ((operation='bootstrap' AND album_revision_id IS NULL AND observed_revision_id IS NULL) OR (operation<>'bootstrap' AND album_revision_id IS NOT NULL AND observed_revision_id IS NOT NULL)),
    CONSTRAINT album_member_order_revisions_shape CHECK ((generation=1 AND predecessor_order_revision_id IS NULL) OR (generation>1 AND predecessor_order_revision_id IS NOT NULL)),
    UNIQUE (album_revision_id),
    UNIQUE (album_member_order_revision_id, album_id, asset_id, library_id, member_ordinal),
    UNIQUE (album_id, asset_id, library_id, member_ordinal, generation),
    CONSTRAINT album_member_order_revisions_predecessor_fk FOREIGN KEY (predecessor_order_revision_id, album_id, asset_id, library_id, member_ordinal) REFERENCES carlina.album_member_order_revisions (album_member_order_revision_id, album_id, asset_id, library_id, member_ordinal) DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX album_member_order_revisions_history ON carlina.album_member_order_revisions (album_id, asset_id, library_id, member_ordinal, generation DESC);

CREATE TABLE carlina.album_member_order_states (
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    member_ordinal bigint NOT NULL,
    generation bigint NOT NULL,
    head_album_member_order_revision_id uuid NOT NULL,
    included boolean NOT NULL,
    rank numeric NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (album_id, asset_id, member_ordinal),
    CONSTRAINT album_member_order_states_album_fk FOREIGN KEY (album_id, library_id) REFERENCES carlina.albums (album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT album_member_order_states_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_order_states_head_fk FOREIGN KEY (head_album_member_order_revision_id, album_id, asset_id, library_id, member_ordinal) REFERENCES carlina.album_member_order_revisions (album_member_order_revision_id, album_id, asset_id, library_id, member_ordinal) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_order_states_generation_positive CHECK (generation > 0),
	CONSTRAINT album_member_order_states_rank_pageable CHECK (rank > -(10::numeric^64) AND rank < 10::numeric^64 AND scale(rank) <= 64),
    CONSTRAINT album_member_order_states_ordinal_positive CHECK (member_ordinal > 0)
);
CREATE INDEX album_member_order_states_current_order ON carlina.album_member_order_states (album_id, rank, member_ordinal) WHERE included;
CREATE INDEX album_member_order_states_current_ordinal ON carlina.album_member_order_states (album_id, library_id, member_ordinal) WHERE included;

-- Existing included members predate this authority. Bootstrap only those exact
-- rows with a deterministic sparse rank; old removed incarnations intentionally
-- have no order history.
INSERT INTO carlina.album_member_order_bootstraps(album_id,asset_id,library_id,member_ordinal)
SELECT album_id,asset_id,library_id,ordinal FROM carlina.album_member_states WHERE included;
INSERT INTO carlina.album_member_order_revisions(album_id,asset_id,library_id,member_ordinal,generation,operation,rank)
SELECT album_id,asset_id,library_id,ordinal,1,'bootstrap',ordinal::numeric*1024
FROM carlina.album_member_states WHERE included;
INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank)
SELECT revision.album_id,revision.asset_id,revision.library_id,revision.member_ordinal,1,revision.album_member_order_revision_id,true,revision.rank
FROM carlina.album_member_order_revisions revision WHERE revision.operation='bootstrap';

CREATE TRIGGER album_member_order_bootstraps_immutable BEFORE UPDATE OR DELETE ON carlina.album_member_order_bootstraps FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE FUNCTION carlina.reject_album_member_order_bootstrap_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'album order bootstrap set is sealed' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER album_member_order_bootstraps_insert_guard BEFORE INSERT ON carlina.album_member_order_bootstraps FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_member_order_bootstrap_insert();
CREATE TRIGGER album_member_order_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.album_member_order_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE TRIGGER album_member_order_states_delete_guard BEFORE DELETE ON carlina.album_member_order_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE FUNCTION carlina.reject_published_album_member_order_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.album_revision_id IS NOT NULL AND EXISTS (SELECT 1 FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id) THEN RAISE EXCEPTION 'published album command order is immutable' USING ERRCODE='55000'; END IF; RETURN NEW; END; $$;
CREATE TRIGGER album_member_order_revisions_published_immutable BEFORE INSERT ON carlina.album_member_order_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_published_album_member_order_insert();

CREATE OR REPLACE FUNCTION carlina.validate_album_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous carlina.album_revisions%ROWTYPE;
BEGIN
    IF NEW.operation='create' THEN
        IF NEW.archived OR NEW.next_ordinal<>1 OR NEW.cover_asset_id IS NOT NULL THEN RAISE EXCEPTION 'album create snapshot must be active, no-cover, and ordinal one' USING ERRCODE='23514'; END IF;
        IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'album create must be published through its state head' USING ERRCODE='23514'; END IF;
        RETURN NULL;
    END IF;
    SELECT * INTO previous FROM carlina.album_revisions WHERE album_revision_id=NEW.predecessor_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF previous.album_revision_id IS NULL OR previous.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'album command predecessor must be adjacent' USING ERRCODE='23514'; END IF;
    IF (NEW.operation='rename' AND (previous.archived OR NEW.name IS NOT DISTINCT FROM previous.name OR NEW.archived IS DISTINCT FROM previous.archived OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='archive' AND (previous.archived OR NOT NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='reactivate' AND (NOT previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='add' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.member_ordinal<>previous.next_ordinal OR NEW.next_ordinal<>previous.next_ordinal+1 OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='remove' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM CASE WHEN previous.cover_asset_id=NEW.member_asset_id THEN NULL ELSE previous.cover_asset_id END))
       OR (NEW.operation='set_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT DISTINCT FROM previous.cover_asset_id))
       OR (NEW.operation='clear_cover' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR previous.cover_asset_id IS NULL OR NEW.cover_asset_id IS NOT NULL))
       OR (NEW.operation IN ('set_caption','clear_caption','restore_caption','move_member') AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal<>previous.next_ordinal OR NEW.cover_asset_id IS DISTINCT FROM previous.cover_asset_id)) THEN
        RAISE EXCEPTION 'album command snapshot is inconsistent with predecessor' USING ERRCODE='23514';
    END IF;
    IF NEW.operation IN ('add','remove') AND NOT EXISTS (SELECT 1 FROM carlina.album_member_revisions event WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id AND event.library_id=NEW.library_id AND event.asset_id=NEW.member_asset_id AND event.operation=NEW.operation AND event.ordinal=NEW.member_ordinal) THEN RAISE EXCEPTION 'album member command requires its immutable member event' USING ERRCODE='23514'; END IF;
    IF NEW.operation IN ('add','remove','move_member') AND NOT EXISTS (SELECT 1 FROM carlina.album_member_order_revisions event WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id AND event.library_id=NEW.library_id AND event.asset_id=NEW.member_asset_id AND event.member_ordinal=NEW.member_ordinal AND event.operation=NEW.operation) THEN RAISE EXCEPTION 'album member command requires its immutable order event' USING ERRCODE='23514'; END IF;
    IF NEW.operation IN ('set_caption','clear_caption','restore_caption') AND NOT EXISTS (SELECT 1 FROM carlina.album_member_caption_revisions event WHERE event.album_revision_id=NEW.album_revision_id AND event.album_id=NEW.album_id AND event.asset_id=NEW.member_asset_id AND event.library_id=NEW.library_id AND event.member_ordinal=NEW.member_ordinal AND event.operation=NEW.operation) THEN RAISE EXCEPTION 'album caption command requires its immutable caption event' USING ERRCODE='23514'; END IF;
    IF NEW.cover_asset_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id AND member.library_id=NEW.library_id AND member.asset_id=NEW.cover_asset_id AND member.included) THEN RAISE EXCEPTION 'album cover must be an included member' USING ERRCODE='23514'; END IF;
    IF NEW.operation='set_cover' AND NOT EXISTS (SELECT 1 FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id WHERE asset.asset_id=NEW.cover_asset_id AND asset.library_id=NEW.library_id AND asset.current_revision_id=NEW.cover_observed_revision_id AND asset.state='active' AND revision.state='ready' AND blob.state='available' AND blob.purpose IN ('original','cache') FOR SHARE OF asset,revision,blob) THEN RAISE EXCEPTION 'album cover publication must observe the exact current ready deliverable revision' USING ERRCODE='23514'; END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'album command must be published through its state head' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_album_member_order_revision()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
DECLARE predecessor carlina.album_member_order_revisions%ROWTYPE;
DECLARE expected_included boolean;
BEGIN
    IF NEW.operation='bootstrap' THEN
        IF NOT EXISTS (SELECT 1 FROM carlina.album_member_order_bootstraps bootstrap WHERE bootstrap.album_id=NEW.album_id AND bootstrap.asset_id=NEW.asset_id AND bootstrap.library_id=NEW.library_id AND bootstrap.member_ordinal=NEW.member_ordinal) OR NEW.rank<>NEW.member_ordinal::numeric*1024 THEN RAISE EXCEPTION 'album order bootstrap must exactly match migration candidate' USING ERRCODE='23514'; END IF;
        expected_included := true;
    ELSE
        SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
        IF command.album_revision_id IS NULL OR command.operation<>NEW.operation OR command.member_asset_id IS DISTINCT FROM NEW.asset_id OR command.member_ordinal<>NEW.member_ordinal THEN RAISE EXCEPTION 'album order event must exactly represent its command' USING ERRCODE='23514'; END IF;
        expected_included := NEW.operation<>'remove';
        IF NOT EXISTS (SELECT 1 FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id WHERE asset.asset_id=NEW.asset_id AND asset.library_id=NEW.library_id AND asset.current_revision_id=NEW.observed_revision_id AND asset.state='active' AND revision.state='ready' AND blob.state='available' AND blob.purpose IN ('original','cache') FOR SHARE OF asset,revision,blob) THEN RAISE EXCEPTION 'album order publication must observe the exact current ready deliverable revision' USING ERRCODE='23514'; END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id AND member.ordinal=NEW.member_ordinal AND member.included=expected_included) THEN RAISE EXCEPTION 'album order must target the exact current member-incarnation transition' USING ERRCODE='23514'; END IF;
    IF NEW.generation>1 THEN
        SELECT * INTO predecessor FROM carlina.album_member_order_revisions WHERE album_member_order_revision_id=NEW.predecessor_order_revision_id AND album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
        IF predecessor.album_member_order_revision_id IS NULL OR predecessor.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'album order predecessor must be adjacent and local to its member incarnation' USING ERRCODE='23514'; END IF;
    END IF;
    IF NEW.operation='remove' AND NEW.rank IS DISTINCT FROM predecessor.rank THEN RAISE EXCEPTION 'album order removal must retain its prior private rank' USING ERRCODE='23514'; END IF;
    IF NEW.operation='move_member' AND NEW.rank IS NOT DISTINCT FROM predecessor.rank THEN RAISE EXCEPTION 'album member move cannot publish a no-op rank' USING ERRCODE='23514'; END IF;
    IF NEW.operation<>'bootstrap' AND NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=command.generation) THEN RAISE EXCEPTION 'album order command must be published through its state head' USING ERRCODE='23514'; END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_member_order_states state WHERE state.album_id=NEW.album_id AND state.asset_id=NEW.asset_id AND state.library_id=NEW.library_id AND state.member_ordinal=NEW.member_ordinal AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'album order event must be published through its order state head' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_member_order_revisions_valid AFTER INSERT ON carlina.album_member_order_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_member_order_revision();

CREATE FUNCTION carlina.validate_album_member_order_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE event carlina.album_member_order_revisions%ROWTYPE;
DECLARE newest_generation bigint;
BEGIN
    IF TG_OP='UPDATE' AND (NEW.album_id IS DISTINCT FROM OLD.album_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.member_ordinal<>OLD.member_ordinal OR NEW.generation<>OLD.generation+1) THEN RAISE EXCEPTION 'album order state must advance one generation' USING ERRCODE='23514'; END IF;
    SELECT * INTO event FROM carlina.album_member_order_revisions WHERE album_member_order_revision_id=NEW.head_album_member_order_revision_id AND album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
    IF event.album_member_order_revision_id IS NULL OR event.generation<>NEW.generation OR event.rank IS DISTINCT FROM NEW.rank OR NEW.included<>(event.operation IN ('bootstrap','add','move_member')) THEN RAISE EXCEPTION 'album order state must equal immutable order event' USING ERRCODE='23514'; END IF;
    IF TG_OP='INSERT' AND NEW.generation<>1 THEN RAISE EXCEPTION 'album order state must initialize at generation one' USING ERRCODE='23514'; END IF;
    SELECT max(generation) INTO newest_generation FROM carlina.album_member_order_revisions WHERE album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id AND member_ordinal=NEW.member_ordinal;
    IF newest_generation IS NULL OR newest_generation<>NEW.generation THEN RAISE EXCEPTION 'album order state must be newest complete member-incarnation history head' USING ERRCODE='23514'; END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.album_member_states member WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id AND member.ordinal=NEW.member_ordinal AND member.included=NEW.included) THEN RAISE EXCEPTION 'album order state must match exact current member-incarnation transition' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_member_order_states_valid AFTER INSERT OR UPDATE ON carlina.album_member_order_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_member_order_state();

COMMENT ON TABLE carlina.album_member_order_revisions IS 'Immutable private sparse-rank snapshots scoped to one static-album membership incarnation.';
COMMENT ON TABLE carlina.album_member_order_states IS 'CAS-protected current private rank heads; the partial included index is the album item frontier.';
