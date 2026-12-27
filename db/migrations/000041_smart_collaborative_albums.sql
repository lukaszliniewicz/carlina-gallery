-- Schema 41: library-scoped, collaborative, append-only smart albums.
--
-- Smart albums deliberately have a root/revision/state authority separate from
-- static albums.  A revision is a complete typed expression snapshot; the
-- mutable state and library epoch are guarded projections only.

CREATE FUNCTION carlina.smart_album_text_array_canonical(input_values text[])
RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
    SELECT cardinality(input_values) IS NOT NULL
       AND NOT EXISTS (
           SELECT 1
           FROM unnest(input_values) WITH ORDINALITY AS value_row(value, ordinal)
           LEFT JOIN LATERAL (
               SELECT previous_value
               FROM unnest(input_values) WITH ORDINALITY AS prior(previous_value, prior_ordinal)
               WHERE prior_ordinal = value_row.ordinal - 1
           ) previous ON true
           WHERE value_row.value <> btrim(value_row.value)
              OR value_row.value <> normalize(value_row.value, NFC)
			  OR value_row.value <> lower(value_row.value)
              OR char_length(value_row.value) NOT BETWEEN 3 AND 64
              OR value_row.value ~ '[[:space:]]'
              OR value_row.value ~ '[[:cntrl:]]'
              OR value_row.value ~ E'[/"''“”‘’*?\\[\\]{}]'
              OR (value_row.ordinal > 1 AND value_row.value COLLATE "C" <= previous.previous_value COLLATE "C")
       )
       AND COALESCE((SELECT sum(octet_length(value)) + GREATEST(cardinality(input_values)-1, 0) FROM unnest(input_values) AS entry(value)), 0) <= 256;
$$;

CREATE FUNCTION carlina.smart_album_uuid_array_canonical(input_values uuid[])
RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
    SELECT cardinality(input_values) IS NOT NULL
       AND NOT EXISTS (
           SELECT 1
           FROM unnest(input_values) WITH ORDINALITY AS value_row(value, ordinal)
           LEFT JOIN LATERAL (
               SELECT previous_value
               FROM unnest(input_values) WITH ORDINALITY AS prior(previous_value, prior_ordinal)
               WHERE prior_ordinal = value_row.ordinal - 1
           ) previous ON true
           WHERE value_row.ordinal > 1 AND value_row.value <= previous.previous_value
       );
$$;

CREATE TABLE carlina.smart_albums (
    smart_album_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE (smart_album_id, library_id)
);

CREATE TABLE carlina.smart_album_revisions (
    smart_album_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    smart_album_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    predecessor_revision_id uuid,
    restore_revision_id uuid,
    name text NOT NULL,
    archived boolean NOT NULL,
    expression_version smallint NOT NULL DEFAULT 1,
    filename_terms text[] NOT NULL DEFAULT '{}',
    capture_after timestamptz,
    capture_before timestamptz,
    exact_tag_node_ids uuid[] NOT NULL DEFAULT '{}',
    tag_branch_node_ids uuid[] NOT NULL DEFAULT '{}',
    static_album_id uuid,
    sort text NOT NULL,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users (user_id),
    created_by_session_id uuid NOT NULL REFERENCES carlina.sessions (session_id),
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT smart_album_revisions_root_fk FOREIGN KEY (smart_album_id, library_id) REFERENCES carlina.smart_albums (smart_album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT smart_album_revisions_static_album_fk FOREIGN KEY (static_album_id, library_id) REFERENCES carlina.albums (album_id, library_id),
	CONSTRAINT smart_album_revisions_actor_session_fk FOREIGN KEY (created_by_session_id, created_by_user_id) REFERENCES carlina.sessions (session_id, user_id),
    CONSTRAINT smart_album_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT smart_album_revisions_operation_value CHECK (operation IN ('create','rename','update_expression','archive','reactivate','restore_expression')),
    CONSTRAINT smart_album_revisions_name_format CHECK (name = btrim(name) AND name = normalize(name, NFC) AND length(name) BETWEEN 1 AND 160 AND name !~ '[[:cntrl:]]'),
    CONSTRAINT smart_album_revisions_expression_version CHECK (expression_version = 1),
    CONSTRAINT smart_album_revisions_filename_terms CHECK (cardinality(filename_terms) <= 4 AND carlina.smart_album_text_array_canonical(filename_terms)),
    CONSTRAINT smart_album_revisions_capture_range CHECK (capture_after IS NULL OR capture_before IS NULL OR capture_after < capture_before),
    CONSTRAINT smart_album_revisions_capture_millisecond CHECK ((capture_after IS NULL OR capture_after=date_trunc('milliseconds',capture_after)) AND (capture_before IS NULL OR capture_before=date_trunc('milliseconds',capture_before))),
    CONSTRAINT smart_album_revisions_exact_tags CHECK (cardinality(exact_tag_node_ids) <= 8 AND carlina.smart_album_uuid_array_canonical(exact_tag_node_ids)),
    CONSTRAINT smart_album_revisions_branch_tags CHECK (cardinality(tag_branch_node_ids) <= 8 AND carlina.smart_album_uuid_array_canonical(tag_branch_node_ids)),
    CONSTRAINT smart_album_revisions_tag_overlap CHECK (NOT (exact_tag_node_ids && tag_branch_node_ids) AND cardinality(exact_tag_node_ids) + cardinality(tag_branch_node_ids) <= 8),
    CONSTRAINT smart_album_revisions_sort CHECK (sort IN ('capture_newest','capture_oldest','import_newest','import_oldest','filename_ascending')),
	CONSTRAINT smart_album_revisions_not_saved_all_photos CHECK (cardinality(filename_terms)>0 OR capture_after IS NOT NULL OR capture_before IS NOT NULL OR cardinality(exact_tag_node_ids)>0 OR cardinality(tag_branch_node_ids)>0 OR static_album_id IS NOT NULL OR sort<>'capture_newest'),
    CONSTRAINT smart_album_revisions_create_shape CHECK ((operation='create' AND generation=1 AND predecessor_revision_id IS NULL AND restore_revision_id IS NULL) OR (operation<>'create' AND generation>1 AND predecessor_revision_id IS NOT NULL)),
    CONSTRAINT smart_album_revisions_restore_shape CHECK ((operation='restore_expression' AND restore_revision_id IS NOT NULL) OR (operation<>'restore_expression' AND restore_revision_id IS NULL)),
    CONSTRAINT smart_album_revisions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT smart_album_revisions_request_format CHECK (request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'),
    CONSTRAINT smart_album_revisions_idempotency_format CHECK (idempotency_key = btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'),
    CONSTRAINT smart_album_revisions_identity_unique UNIQUE (smart_album_revision_id, smart_album_id, library_id),
    CONSTRAINT smart_album_revisions_generation_unique UNIQUE (smart_album_id, generation),
    CONSTRAINT smart_album_revisions_predecessor_fk FOREIGN KEY (predecessor_revision_id, smart_album_id, library_id) REFERENCES carlina.smart_album_revisions (smart_album_revision_id, smart_album_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT smart_album_revisions_restore_fk FOREIGN KEY (restore_revision_id, smart_album_id, library_id) REFERENCES carlina.smart_album_revisions (smart_album_revision_id, smart_album_id, library_id) DEFERRABLE INITIALLY DEFERRED
);
CREATE UNIQUE INDEX smart_album_revisions_replay ON carlina.smart_album_revisions (library_id, created_by_user_id, idempotency_key);
CREATE INDEX smart_album_revisions_history ON carlina.smart_album_revisions (smart_album_id, generation DESC, smart_album_revision_id DESC);

CREATE TABLE carlina.smart_album_states (
    smart_album_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    head_smart_album_revision_id uuid NOT NULL,
    name text NOT NULL,
    archived boolean NOT NULL,
    expression_version smallint NOT NULL,
    filename_terms text[] NOT NULL,
    capture_after timestamptz,
    capture_before timestamptz,
    exact_tag_node_ids uuid[] NOT NULL,
    tag_branch_node_ids uuid[] NOT NULL,
    static_album_id uuid,
    sort text NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT smart_album_states_root_fk FOREIGN KEY (smart_album_id, library_id) REFERENCES carlina.smart_albums (smart_album_id, library_id) ON DELETE CASCADE,
    CONSTRAINT smart_album_states_head_fk FOREIGN KEY (head_smart_album_revision_id, smart_album_id, library_id) REFERENCES carlina.smart_album_revisions (smart_album_revision_id, smart_album_id, library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT smart_album_states_static_album_fk FOREIGN KEY (static_album_id, library_id) REFERENCES carlina.albums (album_id, library_id),
    CONSTRAINT smart_album_states_generation_positive CHECK (generation > 0),
    CONSTRAINT smart_album_states_expression_version CHECK (expression_version=1),
    CONSTRAINT smart_album_states_filename_terms CHECK (cardinality(filename_terms)<=4 AND carlina.smart_album_text_array_canonical(filename_terms)),
    CONSTRAINT smart_album_states_capture_range CHECK (capture_after IS NULL OR capture_before IS NULL OR capture_after<capture_before),
    CONSTRAINT smart_album_states_capture_millisecond CHECK ((capture_after IS NULL OR capture_after=date_trunc('milliseconds',capture_after)) AND (capture_before IS NULL OR capture_before=date_trunc('milliseconds',capture_before))),
    CONSTRAINT smart_album_states_exact_tags CHECK (cardinality(exact_tag_node_ids)<=8 AND carlina.smart_album_uuid_array_canonical(exact_tag_node_ids)),
    CONSTRAINT smart_album_states_branch_tags CHECK (cardinality(tag_branch_node_ids)<=8 AND carlina.smart_album_uuid_array_canonical(tag_branch_node_ids)),
    CONSTRAINT smart_album_states_tag_overlap CHECK (NOT (exact_tag_node_ids && tag_branch_node_ids) AND cardinality(exact_tag_node_ids) + cardinality(tag_branch_node_ids) <= 8),
    CONSTRAINT smart_album_states_sort CHECK (sort IN ('capture_newest','capture_oldest','import_newest','import_oldest','filename_ascending')),
	CONSTRAINT smart_album_states_not_saved_all_photos CHECK (cardinality(filename_terms)>0 OR capture_after IS NOT NULL OR capture_before IS NOT NULL OR cardinality(exact_tag_node_ids)>0 OR cardinality(tag_branch_node_ids)>0 OR static_album_id IS NOT NULL OR sort<>'capture_newest'),
    CONSTRAINT smart_album_states_name_format CHECK (name=btrim(name) AND name=normalize(name,NFC) AND length(name) BETWEEN 1 AND 160 AND name !~ '[[:cntrl:]]')
);
CREATE INDEX smart_album_states_library_order ON carlina.smart_album_states (library_id, archived, name, smart_album_id);

CREATE TABLE carlina.smart_album_library_projection_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_smart_album_projection_xid xid8 NOT NULL DEFAULT '0'::xid8,
    CONSTRAINT smart_album_library_projection_generation_nonnegative CHECK (generation>=0)
);

CREATE FUNCTION carlina.reject_smart_album_immutable_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id) THEN RETURN OLD; END IF;
    RAISE EXCEPTION 'smart album history is immutable' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER smart_albums_immutable BEFORE UPDATE OR DELETE ON carlina.smart_albums FOR EACH ROW EXECUTE FUNCTION carlina.reject_smart_album_immutable_mutation();
CREATE TRIGGER smart_album_revisions_immutable BEFORE UPDATE OR DELETE ON carlina.smart_album_revisions FOR EACH ROW EXECUTE FUNCTION carlina.reject_smart_album_immutable_mutation();
CREATE TRIGGER smart_album_states_delete_guard BEFORE DELETE ON carlina.smart_album_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_smart_album_immutable_mutation();

CREATE FUNCTION carlina.validate_smart_album_root_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM carlina.smart_album_states state
        JOIN carlina.smart_album_revisions revision
          ON revision.smart_album_revision_id=state.head_smart_album_revision_id
         AND revision.smart_album_id=state.smart_album_id
         AND revision.library_id=state.library_id
        JOIN carlina.smart_album_library_projection_states epoch
          ON epoch.library_id=state.library_id
        WHERE state.smart_album_id=NEW.smart_album_id AND state.library_id=NEW.library_id
          AND state.generation=1 AND revision.generation=1 AND revision.operation='create'
          AND epoch.last_smart_album_projection_xid=pg_current_xact_id()
    ) THEN RAISE EXCEPTION 'smart album root requires same-transaction generation-one publication' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER smart_albums_publication_valid AFTER INSERT ON carlina.smart_albums DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_smart_album_root_publication();

CREATE FUNCTION carlina.validate_smart_album_revision_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous carlina.smart_album_revisions%ROWTYPE;
DECLARE restored carlina.smart_album_revisions%ROWTYPE;
BEGIN
    IF NEW.operation='create' THEN
        IF NEW.archived OR NOT EXISTS (SELECT 1 FROM carlina.smart_album_states state WHERE state.smart_album_id=NEW.smart_album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'smart album create must publish active generation one state' USING ERRCODE='23514'; END IF;
        RETURN NULL;
    END IF;
    SELECT * INTO previous FROM carlina.smart_album_revisions WHERE smart_album_revision_id=NEW.predecessor_revision_id AND smart_album_id=NEW.smart_album_id AND library_id=NEW.library_id;
    IF previous.smart_album_revision_id IS NULL OR previous.generation<>NEW.generation-1 THEN RAISE EXCEPTION 'smart album predecessor must be adjacent' USING ERRCODE='23514'; END IF;
    IF NEW.operation='rename' AND (previous.archived OR NEW.name IS NOT DISTINCT FROM previous.name OR NEW.archived IS DISTINCT FROM previous.archived OR ROW(NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS DISTINCT FROM ROW(previous.expression_version,previous.filename_terms,previous.capture_after,previous.capture_before,previous.exact_tag_node_ids,previous.tag_branch_node_ids,previous.static_album_id,previous.sort))
       OR (NEW.operation='archive' AND (previous.archived OR NOT NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR ROW(NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS DISTINCT FROM ROW(previous.expression_version,previous.filename_terms,previous.capture_after,previous.capture_before,previous.exact_tag_node_ids,previous.tag_branch_node_ids,previous.static_album_id,previous.sort)))
       OR (NEW.operation='reactivate' AND (NOT previous.archived OR NEW.archived OR NEW.name IS DISTINCT FROM previous.name OR ROW(NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS DISTINCT FROM ROW(previous.expression_version,previous.filename_terms,previous.capture_after,previous.capture_before,previous.exact_tag_node_ids,previous.tag_branch_node_ids,previous.static_album_id,previous.sort)))
       OR NEW.operation='update_expression' AND (previous.archived OR NEW.archived IS DISTINCT FROM previous.archived OR NEW.name IS DISTINCT FROM previous.name OR ROW(NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS NOT DISTINCT FROM ROW(previous.expression_version,previous.filename_terms,previous.capture_after,previous.capture_before,previous.exact_tag_node_ids,previous.tag_branch_node_ids,previous.static_album_id,previous.sort)) THEN
        RAISE EXCEPTION 'smart album command snapshot is inconsistent with predecessor' USING ERRCODE='23514';
    END IF;
    IF NEW.operation='restore_expression' THEN
        SELECT * INTO restored FROM carlina.smart_album_revisions WHERE smart_album_revision_id=NEW.restore_revision_id AND smart_album_id=NEW.smart_album_id AND library_id=NEW.library_id;
        IF previous.archived OR NEW.archived IS DISTINCT FROM previous.archived OR NEW.name IS DISTINCT FROM previous.name OR restored.smart_album_revision_id IS NULL OR restored.generation>=previous.generation OR ROW(NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS DISTINCT FROM ROW(restored.expression_version,restored.filename_terms,restored.capture_after,restored.capture_before,restored.exact_tag_node_ids,restored.tag_branch_node_ids,restored.static_album_id,restored.sort) OR ROW(NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS NOT DISTINCT FROM ROW(previous.expression_version,previous.filename_terms,previous.capture_after,previous.capture_before,previous.exact_tag_node_ids,previous.tag_branch_node_ids,previous.static_album_id,previous.sort) THEN RAISE EXCEPTION 'smart album restore must copy a prior distinct local expression' USING ERRCODE='23514'; END IF;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM carlina.smart_album_states state WHERE state.smart_album_id=NEW.smart_album_id AND state.library_id=NEW.library_id AND state.generation>=NEW.generation) THEN RAISE EXCEPTION 'smart album command must be published through state head' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER smart_album_revisions_snapshot_valid AFTER INSERT ON carlina.smart_album_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_smart_album_revision_snapshot();

-- A structurally valid command is not publishable merely because a caller can
-- issue direct DML. At deferred-commit time, bind the immutable provenance to
-- a live session/user/active membership with contributor-or-higher authority
-- and require the matching success audit event written in this transaction.
-- The FOR SHARE witnesses make a concurrent revocation wait behind a command
-- that has reached its final authority fence; a prior revocation fails.
CREATE FUNCTION carlina.validate_smart_album_revision_publication_authority() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE actor_role text;
DECLARE projection_generation bigint;
BEGIN
    SELECT membership.role INTO actor_role
      FROM carlina.sessions session
      JOIN carlina.users user_row ON user_row.user_id=session.user_id
      JOIN carlina.library_memberships membership ON membership.library_id=NEW.library_id AND membership.user_id=session.user_id
     WHERE session.session_id=NEW.created_by_session_id
       AND session.user_id=NEW.created_by_user_id
       AND session.revoked_at IS NULL
       AND session.auth_revision=user_row.auth_revision
       AND session.idle_expires_at>clock_timestamp()
       AND session.absolute_expires_at>clock_timestamp()
       AND user_row.state='active'
       AND membership.state='active'
       AND membership.role IN ('owner','manager','contributor')
     FOR SHARE OF session,user_row,membership;
    IF actor_role IS NULL THEN
        RAISE EXCEPTION 'smart album publication requires live contributor authority' USING ERRCODE='23514';
    END IF;
    SELECT generation INTO projection_generation
      FROM carlina.smart_album_library_projection_states
     WHERE library_id=NEW.library_id;
    IF projection_generation IS NULL OR NOT EXISTS (
        SELECT 1 FROM carlina.audit_events audit
         WHERE audit.actor_user_id=NEW.created_by_user_id
           AND audit.actor_session_id=NEW.created_by_session_id
           AND audit.library_id=NEW.library_id
           AND audit.event_type='smart_album.'||NEW.operation
           AND audit.subject_type='smart_album'
           AND audit.subject_id=NEW.smart_album_id::text
           AND audit.outcome='success'
           AND audit.request_id=NEW.request_id
           AND audit.details->>'operation'=NEW.operation
           AND audit.details->>'generation'=NEW.generation::text
           AND audit.details->>'library_projection_generation'=projection_generation::text
           AND audit.xmin::text::xid8=pg_current_xact_id()
    ) THEN
        RAISE EXCEPTION 'smart album publication requires matching same-transaction audit' USING ERRCODE='23514';
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER smart_album_revisions_publication_authority_valid AFTER INSERT ON carlina.smart_album_revisions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_smart_album_revision_publication_authority();

CREATE FUNCTION carlina.validate_smart_album_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE revision carlina.smart_album_revisions%ROWTYPE;
BEGIN
    IF TG_OP='UPDATE' AND (NEW.smart_album_id IS DISTINCT FROM OLD.smart_album_id OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1) THEN RAISE EXCEPTION 'smart album state must advance one generation' USING ERRCODE='23514'; END IF;
    SELECT * INTO revision FROM carlina.smart_album_revisions WHERE smart_album_revision_id=NEW.head_smart_album_revision_id AND smart_album_id=NEW.smart_album_id AND library_id=NEW.library_id;
    IF revision.smart_album_revision_id IS NULL OR revision.generation<>NEW.generation OR ROW(NEW.name,NEW.archived,NEW.expression_version,NEW.filename_terms,NEW.capture_after,NEW.capture_before,NEW.exact_tag_node_ids,NEW.tag_branch_node_ids,NEW.static_album_id,NEW.sort) IS DISTINCT FROM ROW(revision.name,revision.archived,revision.expression_version,revision.filename_terms,revision.capture_after,revision.capture_before,revision.exact_tag_node_ids,revision.tag_branch_node_ids,revision.static_album_id,revision.sort) THEN RAISE EXCEPTION 'smart album state must equal immutable complete snapshot' USING ERRCODE='23514'; END IF;
    IF TG_OP='INSERT' AND (NEW.generation<>1 OR revision.operation<>'create') THEN RAISE EXCEPTION 'smart album state must initialize at generation one create' USING ERRCODE='23514'; END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER smart_album_states_valid AFTER INSERT OR UPDATE ON carlina.smart_album_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_smart_album_state();

CREATE FUNCTION carlina.validate_smart_album_library_projection_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' THEN IF NEW.generation<>0 OR NEW.last_smart_album_projection_xid<>'0'::xid8 THEN RAISE EXCEPTION 'smart album library projection initializes at zero' USING ERRCODE='23514'; END IF;
    ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation<>OLD.generation+1 THEN RAISE EXCEPTION 'smart album library projection must advance one' USING ERRCODE='23514'; END IF;
    RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER smart_album_library_projection_states_valid AFTER INSERT OR UPDATE ON carlina.smart_album_library_projection_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_smart_album_library_projection_state();
CREATE FUNCTION carlina.stamp_smart_album_library_projection_xid() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.last_smart_album_projection_xid:=pg_current_xact_id(); RETURN NEW; END; $$;
CREATE TRIGGER smart_album_library_projection_states_stamp_xid BEFORE UPDATE ON carlina.smart_album_library_projection_states FOR EACH ROW EXECUTE FUNCTION carlina.stamp_smart_album_library_projection_xid();
CREATE FUNCTION carlina.validate_smart_album_head_projection_epoch_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='INSERT' OR NEW.head_smart_album_revision_id IS DISTINCT FROM OLD.head_smart_album_revision_id THEN
        IF NOT EXISTS (SELECT 1 FROM carlina.smart_album_library_projection_states epoch WHERE epoch.library_id=NEW.library_id AND epoch.last_smart_album_projection_xid=pg_current_xact_id()) THEN RAISE EXCEPTION 'smart album head requires same-transaction library projection epoch advance' USING ERRCODE='23514'; END IF;
    END IF;
    RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER smart_album_states_projection_epoch_link AFTER INSERT OR UPDATE OF head_smart_album_revision_id ON carlina.smart_album_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_smart_album_head_projection_epoch_link();
CREATE FUNCTION carlina.reject_smart_album_library_projection_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF pg_trigger_depth()>1 AND NOT EXISTS (SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id) THEN RETURN OLD; END IF; RAISE EXCEPTION 'smart album library projection cannot be deleted or reinitialized' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER smart_album_library_projection_states_delete_guard BEFORE DELETE ON carlina.smart_album_library_projection_states FOR EACH ROW EXECUTE FUNCTION carlina.reject_smart_album_library_projection_delete();
CREATE FUNCTION carlina.seed_smart_album_library_projection_after_library_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO carlina.smart_album_library_projection_states(library_id) VALUES(NEW.library_id); RETURN NEW; END; $$;
CREATE TRIGGER libraries_smart_album_projection_seed AFTER INSERT ON carlina.libraries FOR EACH ROW EXECUTE FUNCTION carlina.seed_smart_album_library_projection_after_library_insert();
INSERT INTO carlina.smart_album_library_projection_states(library_id) SELECT library_id FROM carlina.libraries ON CONFLICT DO NOTHING;

COMMENT ON TABLE carlina.smart_album_revisions IS 'Immutable complete typed smart-album command snapshots.';
COMMENT ON TABLE carlina.smart_album_library_projection_states IS 'Monotonic per-library cursor authority for smart album lists.';
