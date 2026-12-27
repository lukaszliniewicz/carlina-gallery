CREATE TABLE carlina.upload_intents (
    upload_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    actor_user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    actor_session_id uuid NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    membership_revision bigint NOT NULL,
    destination_kind text NOT NULL,
    destination_id text NOT NULL,
    source_binding_id uuid,
    relative_child text NOT NULL DEFAULT '/',
    filename text NOT NULL,
    declared_media_type text NOT NULL,
    detected_media_type text,
    byte_length bigint,
    sha256 character(64),
    state text NOT NULL DEFAULT 'receiving',
    job_id uuid REFERENCES carlina.jobs (job_id) ON DELETE SET NULL,
    asset_id uuid,
    revision_id uuid,
    idempotency_key text NOT NULL,
    initial_request_id text,
    failure_code text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    CONSTRAINT upload_intents_membership_revision_positive CHECK (membership_revision > 0),
    CONSTRAINT upload_intents_destination_kind_value CHECK (
        destination_kind IN ('managed_originals', 'nextcloud_dav')
    ),
    CONSTRAINT upload_intents_destination_id_format CHECK (
        destination_id = btrim(destination_id)
        AND length(destination_id) BETWEEN 1 AND 200
        AND destination_id ~ '^[a-z][a-z0-9._:-]{0,199}$'
    ),
    CONSTRAINT upload_intents_destination_shape CHECK (
        (destination_kind = 'managed_originals' AND source_binding_id IS NULL)
        OR (destination_kind = 'nextcloud_dav' AND source_binding_id IS NOT NULL)
    ),
    CONSTRAINT upload_intents_relative_child_format CHECK (
        relative_child = btrim(relative_child)
        AND octet_length(relative_child) BETWEEN 1 AND 4096
        AND relative_child LIKE '/%'
        AND position(E'\\' IN relative_child) = 0
        AND relative_child !~ '//'
        AND relative_child !~ E'(^|/)(\\.{1,2})(/|$)'
    ),
    CONSTRAINT upload_intents_filename_format CHECK (
        filename = btrim(filename)
        AND length(filename) BETWEEN 1 AND 1024
        AND position('/' IN filename) = 0
        AND position(E'\\' IN filename) = 0
    ),
    CONSTRAINT upload_intents_declared_media_type_format CHECK (
        declared_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT upload_intents_detected_media_type_format CHECK (
        detected_media_type IS NULL OR detected_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT upload_intents_staged_fact_shape CHECK (
        (byte_length IS NULL AND sha256 IS NULL AND detected_media_type IS NULL)
        OR (
            byte_length > 0 AND sha256 ~ '^[0-9a-f]{64}$'
            AND detected_media_type IS NOT NULL
        )
    ),
    CONSTRAINT upload_intents_state_value CHECK (
        state IN ('receiving', 'publishing', 'inspecting', 'reconciling', 'ready', 'conflict', 'failed', 'cancelled')
    ),
    CONSTRAINT upload_intents_catalog_effect_shape CHECK (
        (asset_id IS NULL AND revision_id IS NULL AND job_id IS NULL)
        OR (asset_id IS NOT NULL AND revision_id IS NOT NULL AND job_id IS NOT NULL)
    ),
    CONSTRAINT upload_intents_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id)
        ON DELETE RESTRICT,
    CONSTRAINT upload_intents_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id)
        ON DELETE RESTRICT,
    CONSTRAINT upload_intents_actor_session_fk
        FOREIGN KEY (actor_session_id, actor_user_id)
        REFERENCES carlina.sessions (session_id, user_id)
        ON DELETE RESTRICT,
    CONSTRAINT upload_intents_source_binding_library_fk
        FOREIGN KEY (source_binding_id, library_id)
        REFERENCES carlina.source_bindings (source_binding_id, library_id)
        ON DELETE RESTRICT,
    CONSTRAINT upload_intents_idempotency_key_format CHECK (
        idempotency_key = btrim(idempotency_key)
        AND octet_length(idempotency_key) BETWEEN 1 AND 512
    ),
    CONSTRAINT upload_intents_initial_request_id_format CHECK (
        initial_request_id IS NULL OR (
            initial_request_id = btrim(initial_request_id)
            AND length(initial_request_id) BETWEEN 1 AND 128
        )
    ),
    CONSTRAINT upload_intents_failure_code_format CHECK (
        failure_code IS NULL OR failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT upload_intents_terminal_shape CHECK (
        (state IN ('ready', 'conflict', 'failed', 'cancelled')) = (completed_at IS NOT NULL)
    ),
    CONSTRAINT upload_intents_failure_shape CHECK (
        (state = 'failed' AND failure_code IS NOT NULL)
        OR (state <> 'failed' AND failure_code IS NULL)
    ),
    UNIQUE (actor_user_id, idempotency_key),
    UNIQUE (upload_id, actor_user_id),
    UNIQUE (upload_id, library_id)
);

CREATE INDEX upload_intents_actor_created
    ON carlina.upload_intents (actor_user_id, created_at DESC, upload_id DESC);

CREATE INDEX upload_intents_library_state_updated
    ON carlina.upload_intents (library_id, state, updated_at DESC, upload_id DESC);

COMMENT ON TABLE carlina.upload_intents IS
    'Browser upload intent and repair ledger. A receiving row may follow a storage or catalog ambiguity; replay with the actor-scoped key reuses the durable catalog idempotency effect.';
COMMENT ON COLUMN carlina.upload_intents.destination_id IS
    'Opaque browser destination identity, never a storage key, provider path, or credential reference.';
COMMENT ON COLUMN carlina.upload_intents.relative_child IS
    'Canonical root-relative future destination child; managed-original intake currently accepts only root.';

CREATE FUNCTION carlina.sync_upload_intent_from_revision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.state = 'ready' THEN
        UPDATE carlina.upload_intents
        SET state = 'ready', failure_code = NULL,
            completed_at = COALESCE(NEW.inspected_at, clock_timestamp()),
            updated_at = clock_timestamp()
        WHERE revision_id = NEW.revision_id AND state = 'inspecting';
    ELSIF NEW.state = 'failed' THEN
        UPDATE carlina.upload_intents
        SET state = 'failed', failure_code = 'inspection_failed',
            completed_at = COALESCE(NEW.inspected_at, clock_timestamp()),
            updated_at = clock_timestamp()
        WHERE revision_id = NEW.revision_id AND state = 'inspecting';
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER asset_revision_sync_upload_intent
AFTER UPDATE OF state ON carlina.asset_revisions
FOR EACH ROW
WHEN (OLD.state IS DISTINCT FROM NEW.state AND NEW.state IN ('ready', 'failed'))
EXECUTE FUNCTION carlina.sync_upload_intent_from_revision();

COMMENT ON FUNCTION carlina.sync_upload_intent_from_revision() IS
    'Projects terminal media inspection state into the matching browser upload intent in the same transaction.';
