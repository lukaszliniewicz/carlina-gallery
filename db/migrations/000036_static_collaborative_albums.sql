-- Schema 36: library-scoped, collaborative, append-only static albums.
--
-- An album is a stable identity. Every visible change is a complete immutable
-- command snapshot; `album_states` and `album_member_states` are the only
-- mutable heads and are intentionally protected by adjacent-generation
-- checks. Members name logical assets, never a historical asset revision.

CREATE TABLE carlina.albums (
    album_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (album_id, library_id)
);

CREATE TABLE carlina.album_revisions (
    album_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    album_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    predecessor_revision_id uuid,
    name text NOT NULL,
    archived boolean NOT NULL,
    next_ordinal bigint NOT NULL,
    member_asset_id uuid,
    member_ordinal bigint,
    created_by_user_id uuid REFERENCES carlina.users (user_id),
    created_by_session_id uuid REFERENCES carlina.sessions (session_id),
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT album_revisions_album_fk FOREIGN KEY (album_id, library_id) REFERENCES carlina.albums (album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT album_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT album_revisions_operation_value CHECK (operation IN ('create','rename','archive','reactivate','add','remove')),
    CONSTRAINT album_revisions_name_format CHECK (name = btrim(name) AND name = normalize(name, NFC) AND length(name) BETWEEN 1 AND 160 AND name !~ '[[:cntrl:]]'),
    CONSTRAINT album_revisions_next_ordinal_positive CHECK (next_ordinal > 0),
    CONSTRAINT album_revisions_member_shape CHECK (
        (operation IN ('add','remove') AND member_asset_id IS NOT NULL AND member_ordinal IS NOT NULL AND member_ordinal > 0)
        OR (operation NOT IN ('add','remove') AND member_asset_id IS NULL AND member_ordinal IS NULL)
    ),
    CONSTRAINT album_revisions_create_shape CHECK ((operation = 'create' AND generation = 1 AND predecessor_revision_id IS NULL) OR (operation <> 'create' AND generation > 1 AND predecessor_revision_id IS NOT NULL)),
    CONSTRAINT album_revisions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT album_revisions_request_format CHECK (request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT album_revisions_idempotency_format CHECK (idempotency_key = btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT album_revisions_provenance CHECK (created_by_user_id IS NOT NULL AND created_by_session_id IS NOT NULL),
    CONSTRAINT album_revisions_identity_unique UNIQUE (album_revision_id, album_id, library_id),
    CONSTRAINT album_revisions_generation_unique UNIQUE (album_id, generation),
    CONSTRAINT album_revisions_predecessor_fk FOREIGN KEY (predecessor_revision_id, album_id, library_id) REFERENCES carlina.album_revisions (album_revision_id, album_id, library_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE UNIQUE INDEX album_revisions_replay ON carlina.album_revisions (library_id, created_by_user_id, idempotency_key);
CREATE INDEX album_revisions_history ON carlina.album_revisions (album_id, generation DESC, album_revision_id DESC);

CREATE TABLE carlina.album_states (
    album_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    head_album_revision_id uuid NOT NULL,
    name text NOT NULL,
    archived boolean NOT NULL,
    next_ordinal bigint NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT album_states_album_fk FOREIGN KEY (album_id, library_id) REFERENCES carlina.albums (album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT album_states_head_fk FOREIGN KEY (head_album_revision_id, album_id, library_id) REFERENCES carlina.album_revisions (album_revision_id, album_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_states_generation_positive CHECK (generation > 0),
    CONSTRAINT album_states_name_format CHECK (name = btrim(name) AND name = normalize(name, NFC) AND length(name) BETWEEN 1 AND 160 AND name !~ '[[:cntrl:]]'),
    CONSTRAINT album_states_next_ordinal_positive CHECK (next_ordinal > 0)
);
CREATE INDEX album_states_library_active ON carlina.album_states (library_id, name, album_id) WHERE NOT archived;

CREATE TABLE carlina.album_member_revisions (
    album_member_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    album_revision_id uuid NOT NULL,
    album_id uuid NOT NULL,
    library_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    operation text NOT NULL,
    ordinal bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT album_member_revisions_command_fk FOREIGN KEY (album_revision_id, album_id, library_id) REFERENCES carlina.album_revisions (album_revision_id, album_id, library_id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_revisions_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_revisions_operation CHECK (operation IN ('add','remove')),
    CONSTRAINT album_member_revisions_ordinal_positive CHECK (ordinal > 0),
    UNIQUE (album_revision_id),
    UNIQUE (album_member_revision_id, album_id, asset_id, library_id)
);
CREATE INDEX album_member_revisions_asset_history ON carlina.album_member_revisions (asset_id, library_id, album_id, created_at DESC);

CREATE TABLE carlina.album_member_states (
    album_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    head_album_member_revision_id uuid NOT NULL,
    included boolean NOT NULL,
    ordinal bigint NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (album_id, asset_id),
    CONSTRAINT album_member_states_album_fk FOREIGN KEY (album_id, library_id) REFERENCES carlina.albums (album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT album_member_states_asset_fk FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT album_member_states_head_fk FOREIGN KEY (head_album_member_revision_id, album_id, asset_id, library_id) REFERENCES carlina.album_member_revisions (album_member_revision_id, album_id, asset_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT album_member_states_generation_positive CHECK (generation > 0),
    CONSTRAINT album_member_states_ordinal_positive CHECK (ordinal > 0)
);
CREATE INDEX album_member_states_current_order ON carlina.album_member_states (album_id, ordinal, asset_id) WHERE included;
CREATE INDEX album_member_states_asset_included ON carlina.album_member_states (asset_id, library_id, album_id) WHERE included;

-- This is an independently scoped cursor authority for album lists. The xid
-- stamp/deferred link makes direct head publication without a same-transaction
-- list epoch advance impossible, while allowing a future bulk command to make
-- one final advance for many commands.
CREATE TABLE carlina.album_library_projection_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_album_projection_xid xid8 NOT NULL DEFAULT '0'::xid8,
    CONSTRAINT album_library_projection_states_generation_nonnegative CHECK (generation >= 0)
);

CREATE FUNCTION carlina.reject_album_immutable_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1
       AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id = OLD.library_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'album history is immutable' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER albums_immutable BEFORE UPDATE OR DELETE ON carlina.albums FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE TRIGGER album_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.album_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE TRIGGER album_member_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.album_member_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE TRIGGER album_states_delete_guard BEFORE DELETE ON carlina.album_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();
CREATE TRIGGER album_member_states_delete_guard BEFORE DELETE ON carlina.album_member_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_immutable_mutation();

CREATE FUNCTION carlina.reject_published_album_member_insert()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM carlina.album_revisions WHERE album_revision_id = NEW.album_revision_id) THEN
        RAISE EXCEPTION 'published album command membership is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER album_member_revisions_published_immutable BEFORE INSERT ON carlina.album_member_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_published_album_member_insert();

CREATE FUNCTION carlina.validate_album_revision_snapshot()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous carlina.album_revisions%ROWTYPE;
BEGIN
    IF NEW.operation = 'create' THEN
        IF NEW.archived OR NEW.next_ordinal <> 1 THEN
            RAISE EXCEPTION 'album create snapshot must be active with ordinal one' USING ERRCODE='23514';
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
    IF (NEW.operation='rename' AND (previous.archived OR NEW.name IS NOT DISTINCT FROM previous.name OR NEW.archived IS DISTINCT FROM previous.archived OR NEW.next_ordinal <> previous.next_ordinal))
       OR (NEW.operation='archive' AND (previous.archived OR NOT NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal))
       OR (NEW.operation='reactivate' AND (NOT previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal))
       OR (NEW.operation='add' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.member_ordinal <> previous.next_ordinal OR NEW.next_ordinal <> previous.next_ordinal+1))
       OR (NEW.operation='remove' AND (previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR NEW.next_ordinal <> previous.next_ordinal)) THEN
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
    -- A newly appended command cannot remain valid-looking orphan history.
    -- A later legitimate head may cover this row, so >= is intentional.
    IF NOT EXISTS (SELECT 1 FROM carlina.album_states state WHERE state.album_id=NEW.album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN
        RAISE EXCEPTION 'album command must be published through its state head' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_revisions_snapshot_valid AFTER INSERT ON carlina.album_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_revision_snapshot();

CREATE FUNCTION carlina.validate_album_member_revision()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
DECLARE event_count bigint;
DECLARE state_generation bigint;
DECLARE state_head_generation bigint;
BEGIN
    SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF command.album_revision_id IS NULL OR command.operation <> NEW.operation OR command.member_asset_id IS DISTINCT FROM NEW.asset_id OR command.member_ordinal <> NEW.ordinal THEN
        RAISE EXCEPTION 'album member event must exactly represent its command' USING ERRCODE='23514';
    END IF;
    SELECT count(*) INTO event_count FROM carlina.album_member_revisions
     WHERE album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
    SELECT state.generation,head_command.generation INTO state_generation,state_head_generation
      FROM carlina.album_member_states state
      JOIN carlina.album_member_revisions head_event ON head_event.album_member_revision_id=state.head_album_member_revision_id
      JOIN carlina.album_revisions head_command ON head_command.album_revision_id=head_event.album_revision_id
     WHERE state.album_id=NEW.album_id AND state.asset_id=NEW.asset_id AND state.library_id=NEW.library_id;
    IF state_generation IS NULL OR state_generation<>event_count OR state_head_generation<>(SELECT max(revision.generation) FROM carlina.album_member_revisions member JOIN carlina.album_revisions revision ON revision.album_revision_id=member.album_revision_id WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id) THEN
        RAISE EXCEPTION 'album member event must be published by its current member head' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_member_revisions_valid AFTER INSERT ON carlina.album_member_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_member_revision();

CREATE FUNCTION carlina.validate_album_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE command carlina.album_revisions%ROWTYPE;
BEGIN
    IF TG_OP='UPDATE' AND (NEW.album_id IS DISTINCT FROM OLD.album_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation <> OLD.generation+1) THEN
        RAISE EXCEPTION 'album state must advance one generation' USING ERRCODE='23514';
    END IF;
    SELECT * INTO command FROM carlina.album_revisions WHERE album_revision_id=NEW.head_album_revision_id AND album_id=NEW.album_id AND library_id=NEW.library_id;
    IF command.album_revision_id IS NULL OR command.generation<>NEW.generation OR command.name IS DISTINCT FROM NEW.name OR command.archived IS DISTINCT FROM NEW.archived OR command.next_ordinal<>NEW.next_ordinal THEN
        RAISE EXCEPTION 'album state must equal immutable command snapshot' USING ERRCODE='23514';
    END IF;
    IF TG_OP='INSERT' AND (NEW.generation<>1 OR command.operation<>'create') THEN
        RAISE EXCEPTION 'album state must initialize from generation-one create command' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_states_valid AFTER INSERT OR UPDATE ON carlina.album_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_state();

CREATE FUNCTION carlina.validate_album_member_state()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE event carlina.album_member_revisions%ROWTYPE;
DECLARE event_count bigint;
DECLARE head_command_generation bigint;
DECLARE newest_command_generation bigint;
BEGIN
    IF TG_OP='UPDATE' AND (NEW.album_id IS DISTINCT FROM OLD.album_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation <> OLD.generation+1) THEN
        RAISE EXCEPTION 'album member state must advance one generation' USING ERRCODE='23514';
    END IF;
    SELECT * INTO event FROM carlina.album_member_revisions WHERE album_member_revision_id=NEW.head_album_member_revision_id AND album_id=NEW.album_id AND asset_id=NEW.asset_id AND library_id=NEW.library_id;
    IF event.album_member_revision_id IS NULL OR event.ordinal<>NEW.ordinal OR NEW.included <> (event.operation='add') THEN
        RAISE EXCEPTION 'album member state must equal immutable member event' USING ERRCODE='23514';
    END IF;
    IF TG_OP='INSERT' AND (NEW.generation<>1 OR NOT NEW.included OR event.operation<>'add') THEN
        RAISE EXCEPTION 'first album member head must be an included add' USING ERRCODE='23514';
    END IF;
    IF TG_OP='UPDATE' AND ((OLD.included AND (NEW.included OR event.operation<>'remove' OR NEW.ordinal<>OLD.ordinal)) OR (NOT OLD.included AND (NOT NEW.included OR event.operation<>'add' OR NEW.ordinal<=OLD.ordinal))) THEN
        RAISE EXCEPTION 'album member transition must remove then append a fresh ordinal' USING ERRCODE='23514';
    END IF;
    SELECT count(*),max(command.generation) INTO event_count,newest_command_generation FROM carlina.album_member_revisions member JOIN carlina.album_revisions command ON command.album_revision_id=member.album_revision_id WHERE member.album_id=NEW.album_id AND member.asset_id=NEW.asset_id AND member.library_id=NEW.library_id;
    SELECT command.generation INTO head_command_generation FROM carlina.album_member_revisions member JOIN carlina.album_revisions command ON command.album_revision_id=member.album_revision_id WHERE member.album_member_revision_id=NEW.head_album_member_revision_id;
    IF NEW.generation<>event_count OR head_command_generation<>newest_command_generation THEN
        RAISE EXCEPTION 'album member state must be the newest complete member history head' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_member_states_valid AFTER INSERT OR UPDATE ON carlina.album_member_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_member_state();

CREATE FUNCTION carlina.validate_album_library_projection_state()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN
        IF NEW.generation<>0 THEN RAISE EXCEPTION 'album library projection must initialize at zero' USING ERRCODE='23514'; END IF;
    ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 THEN
        RAISE EXCEPTION 'album library projection must advance by one' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER album_library_projection_states_valid AFTER INSERT OR UPDATE ON carlina.album_library_projection_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_library_projection_state();
CREATE FUNCTION carlina.stamp_album_library_projection_xid() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.last_album_projection_xid:=pg_current_xact_id(); RETURN NEW; END; $$;
CREATE TRIGGER album_library_projection_states_stamp_xid BEFORE UPDATE ON carlina.album_library_projection_states FOR EACH ROW EXECUTE FUNCTION carlina.stamp_album_library_projection_xid();
CREATE FUNCTION carlina.validate_album_head_projection_epoch_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' OR NEW.head_album_revision_id IS DISTINCT FROM OLD.head_album_revision_id THEN
        IF NOT EXISTS (SELECT 1 FROM carlina.album_library_projection_states epoch WHERE epoch.library_id=NEW.library_id AND epoch.last_album_projection_xid=pg_current_xact_id()) THEN
            RAISE EXCEPTION 'album head requires same-transaction library projection epoch advance' USING ERRCODE='23514';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER album_states_projection_epoch_link AFTER INSERT OR UPDATE OF head_album_revision_id ON carlina.album_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_album_head_projection_epoch_link();
CREATE FUNCTION carlina.reject_album_library_projection_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id) THEN RETURN OLD; END IF; RAISE EXCEPTION 'album library projection cannot be deleted or reinitialized' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER album_library_projection_states_delete_guard BEFORE DELETE ON carlina.album_library_projection_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_album_library_projection_delete();
CREATE FUNCTION carlina.seed_album_library_projection_after_library_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO carlina.album_library_projection_states(library_id) VALUES(NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER libraries_album_projection_seed AFTER INSERT ON carlina.libraries FOR EACH ROW EXECUTE FUNCTION carlina.seed_album_library_projection_after_library_insert();
INSERT INTO carlina.album_library_projection_states(library_id) SELECT library_id FROM carlina.libraries ON CONFLICT DO NOTHING;

COMMENT ON TABLE carlina.album_revisions IS 'Immutable append-only complete command snapshots for static collaborative albums.';
COMMENT ON TABLE carlina.album_library_projection_states IS 'Monotonic library cursor authority for static album list/current membership projection.';
