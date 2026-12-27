ALTER TABLE carlina.jobs
    ADD COLUMN failure_count smallint;

-- Prior releases used claim count as their retry budget. Preserve that
-- conservative interpretation for pre-existing work while new claims retain
-- an independent, monotonic history number.
UPDATE carlina.jobs
SET failure_count = attempt_count;

ALTER TABLE carlina.jobs
    ALTER COLUMN attempt_count TYPE integer,
    ALTER COLUMN failure_count SET DEFAULT 0,
    ALTER COLUMN failure_count SET NOT NULL,
    DROP CONSTRAINT jobs_attempt_bounds,
    ADD CONSTRAINT jobs_attempt_bounds CHECK (
        max_attempts BETWEEN 1 AND 100
        AND attempt_count >= 0
        AND failure_count BETWEEN 0 AND max_attempts
    ),
    DROP CONSTRAINT jobs_state_value,
    ADD CONSTRAINT jobs_state_value CHECK (
        state IN ('queued', 'waiting', 'running', 'succeeded', 'cancelled', 'dead')
    ),
    DROP CONSTRAINT jobs_lease_shape,
    ADD CONSTRAINT jobs_lease_shape CHECK (
        (state = 'running'
            AND lease_owner IS NOT NULL
            AND lease_token IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND finished_at IS NULL)
        OR
        (state IN ('queued', 'waiting')
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND finished_at IS NULL)
        OR
        (state IN ('succeeded', 'cancelled', 'dead')
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND finished_at IS NOT NULL)
    );

ALTER TABLE carlina.job_attempts
    ALTER COLUMN attempt_number TYPE integer,
    DROP CONSTRAINT job_attempts_number_positive,
    ADD CONSTRAINT job_attempts_number_positive CHECK (attempt_number >= 1),
    DROP CONSTRAINT job_attempts_status_value,
    ADD CONSTRAINT job_attempts_status_value CHECK (
        status IN ('running', 'waiting', 'succeeded', 'retryable', 'failed', 'cancelled', 'lease_expired')
    );

ALTER TABLE carlina.installation
    ADD COLUMN embedding_manifest_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN embedding_manifest_digest character(64) NOT NULL DEFAULT repeat('0', 64),
    ADD CONSTRAINT installation_embedding_manifest_shape CHECK (
        (embedding_manifest_generation = 0
            AND embedding_manifest_digest = repeat('0', 64))
        OR
        (embedding_manifest_generation > 0
            AND embedding_manifest_digest ~ '^[0-9a-f]{64}$'
            AND embedding_manifest_digest <> repeat('0', 64))
    );

CREATE TABLE carlina.embedding_provider_profiles (
    provider_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider_key text NOT NULL UNIQUE,
    kind text NOT NULL,
    display_name text NOT NULL,
    config_digest character(64) NOT NULL,
    capabilities jsonb NOT NULL DEFAULT '{}'::jsonb,
    state text NOT NULL DEFAULT 'unavailable',
    last_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_probe_at timestamptz,
    last_probe_status text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT embedding_provider_profiles_key_format CHECK (
        provider_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT embedding_provider_profiles_kind_value CHECK (
        kind IN ('openclip', 'vertex', 'llama_cpp')
    ),
    CONSTRAINT embedding_provider_profiles_name_format CHECK (
        display_name = btrim(display_name) AND length(display_name) BETWEEN 1 AND 200
    ),
    CONSTRAINT embedding_provider_profiles_digest_format CHECK (
        config_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT embedding_provider_profiles_capabilities_object CHECK (
        jsonb_typeof(capabilities) = 'object'
        AND octet_length(capabilities::text) <= 65536
    ),
    CONSTRAINT embedding_provider_profiles_state_value CHECK (
        state IN ('active', 'disabled', 'unavailable')
    ),
    CONSTRAINT embedding_provider_profiles_probe_shape CHECK (
        last_probe_status IS NULL OR last_probe_status IN ('ok', 'error')
    )
);

CREATE TABLE carlina.embedding_spaces (
    space_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider_id uuid NOT NULL REFERENCES carlina.embedding_provider_profiles (provider_id),
    space_key text NOT NULL,
    version integer NOT NULL,
    display_name text NOT NULL,
    model_id text NOT NULL,
    model_revision text NOT NULL,
    dimension integer NOT NULL,
    native_dimension integer NOT NULL,
    normalization text NOT NULL DEFAULT 'l2',
    distance text NOT NULL DEFAULT 'cosine',
    adapter_contract text NOT NULL,
    preprocessing_digest character(64) NOT NULL,
    input_recipe_key text NOT NULL,
    input_format_key text NOT NULL,
    query_instruction text NOT NULL DEFAULT '',
    document_instruction text NOT NULL DEFAULT '',
    definition_digest character(64) NOT NULL UNIQUE,
    state text NOT NULL DEFAULT 'unavailable',
    last_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT embedding_spaces_key_format CHECK (
        space_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT embedding_spaces_version_positive CHECK (version > 0),
    CONSTRAINT embedding_spaces_name_format CHECK (
        display_name = btrim(display_name) AND length(display_name) BETWEEN 1 AND 200
    ),
    CONSTRAINT embedding_spaces_model_id_format CHECK (
        model_id = btrim(model_id) AND length(model_id) BETWEEN 1 AND 300
    ),
    CONSTRAINT embedding_spaces_model_revision_format CHECK (
        model_revision = btrim(model_revision) AND length(model_revision) BETWEEN 1 AND 300
    ),
    CONSTRAINT embedding_spaces_dimension_bounds CHECK (
        dimension BETWEEN 128 AND 4096
        AND native_dimension BETWEEN dimension AND 8192
    ),
    CONSTRAINT embedding_spaces_normalization_value CHECK (normalization = 'l2'),
    CONSTRAINT embedding_spaces_distance_value CHECK (distance = 'cosine'),
    CONSTRAINT embedding_spaces_contract_format CHECK (
        adapter_contract ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT embedding_spaces_preprocessing_digest_format CHECK (
        preprocessing_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT embedding_spaces_input_keys_format CHECK (
        input_recipe_key ~ '^[a-z][a-z0-9._-]{0,99}$'
        AND input_format_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT embedding_spaces_instruction_bounds CHECK (
        length(query_instruction) <= 2000 AND length(document_instruction) <= 2000
    ),
    CONSTRAINT embedding_spaces_definition_digest_format CHECK (
        definition_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT embedding_spaces_state_value CHECK (
        state IN ('active', 'unavailable', 'retired')
    ),
    UNIQUE (provider_id, space_key, version),
    UNIQUE (space_id, dimension)
);

CREATE TABLE carlina.embedding_runs (
    run_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    space_id uuid NOT NULL REFERENCES carlina.embedding_spaces (space_id),
    derivative_policy_id uuid NOT NULL REFERENCES carlina.derivative_policies (policy_id),
    dimension integer NOT NULL,
    generation bigint NOT NULL,
    generation_token uuid NOT NULL DEFAULT gen_random_uuid(),
    state text NOT NULL DEFAULT 'building',
    activate_when_ready boolean NOT NULL DEFAULT false,
    enumeration_complete boolean NOT NULL DEFAULT false,
    enumeration_cursor_asset_id uuid,
    targets_snapshotted_at timestamptz,
    total_items integer NOT NULL DEFAULT 0,
    succeeded_items integer NOT NULL DEFAULT 0,
    failed_items integer NOT NULL DEFAULT 0,
    skipped_items integer NOT NULL DEFAULT 0,
    root_job_id uuid UNIQUE REFERENCES carlina.jobs (job_id),
    created_by uuid NOT NULL REFERENCES carlina.users (user_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    activated_at timestamptz,
    purge_requested_at timestamptz,
    purged_at timestamptz,
    CONSTRAINT embedding_runs_space_dimension_fk
        FOREIGN KEY (space_id, dimension)
        REFERENCES carlina.embedding_spaces (space_id, dimension),
    CONSTRAINT embedding_runs_generation_positive CHECK (generation > 0),
    CONSTRAINT embedding_runs_state_value CHECK (
        state IN (
            'building', 'ready', 'ready_partial', 'failed',
            'cancel_requested', 'cancelled', 'purging', 'purged'
        )
    ),
    CONSTRAINT embedding_runs_counts_valid CHECK (
        total_items >= 0 AND succeeded_items >= 0 AND failed_items >= 0 AND skipped_items >= 0
        AND succeeded_items + failed_items + skipped_items <= total_items
    ),
    CONSTRAINT embedding_runs_purge_shape CHECK (
        (state = 'purged' AND purge_requested_at IS NOT NULL AND purged_at IS NOT NULL)
        OR (state = 'purging' AND purge_requested_at IS NOT NULL AND purged_at IS NULL)
        OR (state NOT IN ('purging', 'purged') AND purged_at IS NULL)
    ),
    UNIQUE (library_id, generation),
    UNIQUE (run_id, library_id, space_id),
    UNIQUE (run_id, generation_token)
);

CREATE INDEX embedding_runs_library_created
    ON carlina.embedding_runs (library_id, created_at DESC, run_id);

CREATE INDEX embedding_runs_state_updated
    ON carlina.embedding_runs (state, updated_at, run_id);

CREATE TABLE carlina.embedding_run_items (
    run_id uuid NOT NULL,
    library_id uuid NOT NULL,
    space_id uuid NOT NULL,
    generation_token uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    job_id uuid UNIQUE REFERENCES carlina.jobs (job_id),
    state text NOT NULL DEFAULT 'pending',
    error_code text,
    error_message text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    PRIMARY KEY (run_id, asset_id),
    CONSTRAINT embedding_run_items_run_fk
        FOREIGN KEY (run_id, library_id, space_id)
        REFERENCES carlina.embedding_runs (run_id, library_id, space_id),
    CONSTRAINT embedding_run_items_revision_asset_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT embedding_run_items_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT embedding_run_items_state_value CHECK (
        state IN ('pending', 'queued', 'waiting', 'running', 'succeeded', 'failed', 'skipped', 'cancelled')
    ),
    CONSTRAINT embedding_run_items_error_shape CHECK (
        (state = 'failed'
            AND error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
            AND error_message IS NOT NULL
            AND length(error_message) BETWEEN 1 AND 2048)
        OR (state <> 'failed' AND error_code IS NULL AND error_message IS NULL)
    ),
    CONSTRAINT embedding_run_items_finished_shape CHECK (
        (state IN ('succeeded', 'failed', 'skipped', 'cancelled') AND finished_at IS NOT NULL)
        OR (state IN ('pending', 'queued', 'waiting', 'running') AND finished_at IS NULL)
    ),
    UNIQUE (run_id, library_id, space_id, asset_id, revision_id)
);

CREATE INDEX embedding_run_items_run_state
    ON carlina.embedding_run_items (run_id, state, asset_id);

CREATE INDEX embedding_run_items_waiting_revision
    ON carlina.embedding_run_items (revision_id, asset_id, library_id, job_id)
    WHERE state = 'waiting';

CREATE TABLE carlina.asset_embeddings (
    embedding_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    run_id uuid NOT NULL,
    library_id uuid NOT NULL,
    space_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    dimension integer NOT NULL,
    embedding vector NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_embeddings_run_fk
        FOREIGN KEY (run_id, library_id, space_id)
        REFERENCES carlina.embedding_runs (run_id, library_id, space_id),
    CONSTRAINT asset_embeddings_space_dimension_fk
        FOREIGN KEY (space_id, dimension)
        REFERENCES carlina.embedding_spaces (space_id, dimension),
    CONSTRAINT asset_embeddings_item_fk
        FOREIGN KEY (run_id, library_id, space_id, asset_id, revision_id)
        REFERENCES carlina.embedding_run_items (run_id, library_id, space_id, asset_id, revision_id),
    CONSTRAINT asset_embeddings_vector_dimension CHECK (
        vector_dims(embedding) = dimension
    ),
    UNIQUE (run_id, asset_id)
);

CREATE INDEX asset_embeddings_run_lookup
    ON carlina.asset_embeddings (run_id, library_id, asset_id);

CREATE INDEX asset_embeddings_space_lookup
    ON carlina.asset_embeddings (space_id, run_id, library_id);

CREATE TABLE carlina.library_embedding_bindings (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id),
    run_id uuid NOT NULL,
    space_id uuid NOT NULL,
    activated_by uuid NOT NULL REFERENCES carlina.users (user_id),
    activation_source text NOT NULL DEFAULT 'manual',
    activated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT library_embedding_bindings_run_fk
        FOREIGN KEY (run_id, library_id, space_id)
        REFERENCES carlina.embedding_runs (run_id, library_id, space_id),
    CONSTRAINT library_embedding_bindings_source_value CHECK (
        activation_source IN ('manual', 'automatic')
    ),
    UNIQUE (run_id)
);

CREATE FUNCTION carlina.reject_embedding_space_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'embedding spaces are immutable; create a new space version'
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.provider_id, NEW.space_key, NEW.version, NEW.display_name,
        NEW.model_id, NEW.model_revision, NEW.dimension, NEW.native_dimension,
        NEW.normalization, NEW.distance, NEW.adapter_contract,
        NEW.preprocessing_digest, NEW.input_recipe_key, NEW.input_format_key,
        NEW.query_instruction, NEW.document_instruction, NEW.definition_digest,
        NEW.created_at)
       IS DISTINCT FROM
       (OLD.provider_id, OLD.space_key, OLD.version, OLD.display_name,
        OLD.model_id, OLD.model_revision, OLD.dimension, OLD.native_dimension,
        OLD.normalization, OLD.distance, OLD.adapter_contract,
        OLD.preprocessing_digest, OLD.input_recipe_key, OLD.input_format_key,
        OLD.query_instruction, OLD.document_instruction, OLD.definition_digest,
        OLD.created_at) THEN
        RAISE EXCEPTION 'embedding spaces are immutable; create a new space version'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER embedding_spaces_immutable
    BEFORE UPDATE OR DELETE ON carlina.embedding_spaces
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_embedding_space_mutation();

CREATE FUNCTION carlina.reject_embedding_provider_kind_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.kind <> OLD.kind AND EXISTS (
        SELECT 1 FROM carlina.embedding_spaces WHERE provider_id = OLD.provider_id
    ) THEN
        RAISE EXCEPTION 'embedding provider kind is immutable once spaces exist'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER embedding_provider_kind_immutable
    BEFORE UPDATE OF kind ON carlina.embedding_provider_profiles
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_embedding_provider_kind_mutation();

COMMENT ON TABLE carlina.embedding_provider_profiles IS
    'Non-secret runtime provider identities and safe capabilities; endpoints and credentials remain outside PostgreSQL';
COMMENT ON COLUMN carlina.installation.embedding_manifest_generation IS
    'Monotonic generation fencing whole-set embedding definition reconciliation across rolling replicas';
COMMENT ON COLUMN carlina.installation.embedding_manifest_digest IS
    'Canonical SHA-256 of the complete normalized provider and space definition set at its accepted generation';
COMMENT ON TABLE carlina.embedding_spaces IS
    'Immutable image/text coordinate-space definitions including exact model, revision, preprocessing, and dimensions';
COMMENT ON TABLE carlina.embedding_runs IS
    'Replaceable library generations with fencing tokens, atomic activation, cancellation, and purge lifecycle';
COMMENT ON TABLE carlina.embedding_run_items IS
    'Revision-pinned durable embedding work and redacted per-asset outcome facts';
COMMENT ON TABLE carlina.asset_embeddings IS
    'L2-normalized vectors scoped to one immutable space and one replaceable library run';
COMMENT ON TABLE carlina.library_embedding_bindings IS
    'Atomic active-run pointer used by authorized semantic retrieval';
