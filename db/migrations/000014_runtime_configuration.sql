-- Runtime configuration is an immutable, database-authoritative semantic
-- document.  Host bootstrap and protected file references deliberately remain
-- outside this schema; this migration stores no host path or plaintext secret.

CREATE TABLE carlina.runtime_configuration_revisions (
    revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    creation_sequence bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    schema_version integer NOT NULL,
    document jsonb NOT NULL,
    canonical_document text NOT NULL,
    document_digest character(64) NOT NULL,
    secret_material_set_digest character(64) NOT NULL,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    supersedes_revision_id uuid REFERENCES carlina.runtime_configuration_revisions (revision_id) ON DELETE RESTRICT,
    CONSTRAINT runtime_configuration_revisions_sequence_positive CHECK (creation_sequence > 0),
    CONSTRAINT runtime_configuration_revisions_schema_version_positive CHECK (
        schema_version BETWEEN 1 AND 1000
    ),
    CONSTRAINT runtime_configuration_revisions_document_object CHECK (
        jsonb_typeof(document) = 'object'
        AND octet_length(document::text) BETWEEN 2 AND 65536
    ),
    CONSTRAINT runtime_configuration_revisions_canonical_document_shape CHECK (
        canonical_document = btrim(canonical_document)
        AND octet_length(canonical_document) BETWEEN 2 AND 65536
        AND left(canonical_document, 1) = '{'
        AND document = canonical_document::jsonb
    ),
    CONSTRAINT runtime_configuration_revisions_document_digest_format CHECK (
        document_digest ~ '^[0-9a-f]{64}$'
        AND document_digest = encode(sha256(convert_to(canonical_document, 'UTF8')), 'hex')
    ),
    CONSTRAINT runtime_configuration_revisions_secret_set_digest_format CHECK (
        secret_material_set_digest ~ '^[0-9a-f]{64}$'
    ),
    UNIQUE (document_digest, secret_material_set_digest),
    UNIQUE (revision_id, document_digest),
    UNIQUE (revision_id, document_digest, secret_material_set_digest)
);

CREATE INDEX runtime_configuration_revisions_created
    ON carlina.runtime_configuration_revisions (creation_sequence DESC, revision_id DESC);

CREATE TABLE carlina.runtime_secret_slots (
    secret_slot_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slot_key text NOT NULL UNIQUE,
    purpose text NOT NULL,
    kind text NOT NULL,
    state text NOT NULL DEFAULT 'unset',
    active_material_version bigint,
    slot_revision bigint NOT NULL DEFAULT 1,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT runtime_secret_slots_key_format CHECK (
        slot_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT runtime_secret_slots_purpose_format CHECK (
        purpose ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT runtime_secret_slots_kind_format CHECK (
        kind ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT runtime_secret_slots_state_value CHECK (
        state IN ('unset', 'set', 'retired')
    ),
    CONSTRAINT runtime_secret_slots_revision_positive CHECK (slot_revision > 0),
    CONSTRAINT runtime_secret_slots_state_shape CHECK (
        (state = 'set' AND active_material_version IS NOT NULL)
        OR (state IN ('unset', 'retired') AND active_material_version IS NULL)
    ),
    CONSTRAINT runtime_secret_slots_active_material_positive CHECK (
        active_material_version IS NULL OR active_material_version > 0
    ),
    UNIQUE (secret_slot_id, purpose),
    UNIQUE (secret_slot_id, active_material_version)
);

CREATE TABLE carlina.runtime_secret_materials (
    secret_slot_id uuid NOT NULL REFERENCES carlina.runtime_secret_slots (secret_slot_id) ON DELETE RESTRICT,
    material_version bigint NOT NULL,
    purpose text NOT NULL,
    public_fingerprint uuid NOT NULL DEFAULT gen_random_uuid(),
    key_id text NOT NULL,
    nonce bytea NOT NULL,
    ciphertext bytea NOT NULL,
    envelope_version bigint NOT NULL DEFAULT 1,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (secret_slot_id, material_version),
    CONSTRAINT runtime_secret_materials_version_positive CHECK (material_version > 0),
    CONSTRAINT runtime_secret_materials_purpose_format CHECK (
        purpose ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT runtime_secret_materials_slot_purpose_fk FOREIGN KEY (secret_slot_id, purpose)
        REFERENCES carlina.runtime_secret_slots (secret_slot_id, purpose) ON DELETE RESTRICT,
    CONSTRAINT runtime_secret_materials_key_id_format CHECK (
        key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT runtime_secret_materials_nonce_size CHECK (
        octet_length(nonce) BETWEEN 12 AND 32
    ),
    CONSTRAINT runtime_secret_materials_ciphertext_size CHECK (
        octet_length(ciphertext) BETWEEN 17 AND 16384
    ),
    CONSTRAINT runtime_secret_materials_envelope_version_positive CHECK (envelope_version > 0),
    UNIQUE (secret_slot_id, public_fingerprint)
);

ALTER TABLE carlina.runtime_secret_slots
    ADD CONSTRAINT runtime_secret_slots_active_material_fk
    FOREIGN KEY (secret_slot_id, active_material_version)
    REFERENCES carlina.runtime_secret_materials (secret_slot_id, material_version)
    ON DELETE RESTRICT
    DEFERRABLE INITIALLY IMMEDIATE;

CREATE INDEX runtime_secret_materials_created
    ON carlina.runtime_secret_materials (secret_slot_id, material_version DESC);

CREATE TABLE carlina.runtime_revision_secret_materials (
    revision_id uuid NOT NULL REFERENCES carlina.runtime_configuration_revisions (revision_id) ON DELETE RESTRICT,
    secret_slot_id uuid NOT NULL,
    material_version bigint NOT NULL,
    PRIMARY KEY (revision_id, secret_slot_id),
    CONSTRAINT runtime_revision_secret_materials_material_fk
        FOREIGN KEY (secret_slot_id, material_version)
        REFERENCES carlina.runtime_secret_materials (secret_slot_id, material_version) ON DELETE RESTRICT
);

CREATE INDEX runtime_revision_secret_materials_material
    ON carlina.runtime_revision_secret_materials (secret_slot_id, material_version, revision_id);

CREATE TABLE carlina.runtime_configuration_validations (
    validation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    revision_id uuid NOT NULL,
    revision_digest character(64) NOT NULL,
    secret_material_set_digest character(64) NOT NULL,
    definition_set_digest character(64),
    adapter_build text NOT NULL,
    status text NOT NULL,
    safe_details jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT runtime_configuration_validations_revision_fk
        FOREIGN KEY (revision_id, revision_digest, secret_material_set_digest)
        REFERENCES carlina.runtime_configuration_revisions (
            revision_id, document_digest, secret_material_set_digest
        ) ON DELETE RESTRICT,
    CONSTRAINT runtime_configuration_validations_adapter_build_format CHECK (
        adapter_build = btrim(adapter_build)
        AND adapter_build ~ '^[a-z0-9][a-z0-9._:+-]{0,199}$'
    ),
    CONSTRAINT runtime_configuration_validations_status_value CHECK (status IN ('ok', 'error')),
    CONSTRAINT runtime_configuration_validations_definition_set_shape CHECK (
        (status = 'ok'
            AND definition_set_digest ~ '^[0-9a-f]{64}$'
            AND definition_set_digest <> repeat('0', 64))
        OR (status = 'error' AND definition_set_digest IS NULL)
    ),
    CONSTRAINT runtime_configuration_validations_safe_details_shape CHECK (
        jsonb_typeof(safe_details) = 'object'
        AND octet_length(safe_details::text) <= 128
        AND safe_details ? 'code'
        AND (safe_details - 'code') = '{}'::jsonb
        AND jsonb_typeof(safe_details -> 'code') = 'string'
        AND length(safe_details ->> 'code') BETWEEN 1 AND 100
        AND (safe_details ->> 'code') ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    UNIQUE (
        validation_id, revision_id, revision_digest, secret_material_set_digest,
        definition_set_digest, status
    )
);

CREATE INDEX runtime_configuration_validations_revision_created
    ON carlina.runtime_configuration_validations (revision_id, created_at DESC, validation_id DESC);

CREATE TABLE carlina.runtime_configuration_activations (
    activation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    activation_generation bigint NOT NULL UNIQUE,
    validation_id bigint NOT NULL,
    validation_status text NOT NULL DEFAULT 'ok',
    revision_id uuid NOT NULL,
    revision_digest character(64) NOT NULL,
    secret_material_set_digest character(64) NOT NULL,
    definition_set_digest character(64) NOT NULL,
    actor_user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions (session_id) ON DELETE SET NULL,
    reason text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT runtime_configuration_activations_generation_positive CHECK (activation_generation > 0),
    CONSTRAINT runtime_configuration_activations_validation_status_ok CHECK (validation_status = 'ok'),
    CONSTRAINT runtime_configuration_activations_validation_fk
        FOREIGN KEY (
            validation_id, revision_id, revision_digest, secret_material_set_digest,
            definition_set_digest, validation_status
        ) REFERENCES carlina.runtime_configuration_validations (
            validation_id, revision_id, revision_digest, secret_material_set_digest,
            definition_set_digest, status
        ) ON DELETE RESTRICT,
    CONSTRAINT runtime_configuration_activations_revision_fk
        FOREIGN KEY (revision_id, revision_digest, secret_material_set_digest)
        REFERENCES carlina.runtime_configuration_revisions (
            revision_id, document_digest, secret_material_set_digest
        ) ON DELETE RESTRICT,
    CONSTRAINT runtime_configuration_activations_definition_set_digest_format CHECK (
        definition_set_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT runtime_configuration_activations_reason_format CHECK (
        reason IS NULL OR (
            reason = btrim(reason) AND length(reason) BETWEEN 1 AND 300
            AND reason !~ '[[:cntrl:]]'
        )
    ),
    UNIQUE (activation_generation, revision_id, revision_digest, definition_set_digest)
);

CREATE INDEX runtime_configuration_activations_created
    ON carlina.runtime_configuration_activations (activation_generation DESC, activation_id DESC);

ALTER TABLE carlina.installation
    ADD COLUMN runtime_configuration_revision_id uuid,
    ADD COLUMN runtime_configuration_activation_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN runtime_configuration_digest character(64),
    ADD COLUMN runtime_configuration_definition_set_digest character(64),
    ADD CONSTRAINT installation_runtime_configuration_shape CHECK (
        (runtime_configuration_activation_generation = 0
            AND runtime_configuration_revision_id IS NULL
            AND runtime_configuration_digest IS NULL
            AND runtime_configuration_definition_set_digest IS NULL)
        OR
        (runtime_configuration_activation_generation > 0
            AND runtime_configuration_revision_id IS NOT NULL
            AND runtime_configuration_digest ~ '^[0-9a-f]{64}$'
            AND runtime_configuration_definition_set_digest ~ '^[0-9a-f]{64}$')
    ),
    ADD CONSTRAINT installation_runtime_configuration_revision_fk
        FOREIGN KEY (runtime_configuration_revision_id, runtime_configuration_digest)
        REFERENCES carlina.runtime_configuration_revisions (revision_id, document_digest)
        ON DELETE RESTRICT,
    ADD CONSTRAINT installation_runtime_configuration_activation_fk
        FOREIGN KEY (
            runtime_configuration_activation_generation, runtime_configuration_revision_id,
            runtime_configuration_digest, runtime_configuration_definition_set_digest
        ) REFERENCES carlina.runtime_configuration_activations (
            activation_generation, revision_id, revision_digest, definition_set_digest
        ) ON DELETE RESTRICT;

CREATE TABLE carlina.bootstrap_proofs (
    bootstrap_proof_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    proof_hash character(64) NOT NULL UNIQUE,
    state text NOT NULL DEFAULT 'issued',
    bootstrap_session_id uuid UNIQUE,
    issued_by uuid REFERENCES carlina.users (user_id) ON DELETE SET NULL,
    consumed_by uuid REFERENCES carlina.users (user_id) ON DELETE SET NULL,
    issued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    proof_expires_at timestamptz NOT NULL,
    claimed_at timestamptz,
    session_expires_at timestamptz,
    consumed_at timestamptz,
    failed_attempts smallint NOT NULL DEFAULT 0,
    last_attempt_at timestamptz,
    CONSTRAINT bootstrap_proofs_hash_format CHECK (proof_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT bootstrap_proofs_state_value CHECK (
        state IN ('issued', 'claimed', 'consumed', 'expired')
    ),
    CONSTRAINT bootstrap_proofs_attempt_bounds CHECK (failed_attempts BETWEEN 0 AND 20),
    CONSTRAINT bootstrap_proofs_expiry_shape CHECK (proof_expires_at > issued_at),
    CONSTRAINT bootstrap_proofs_state_shape CHECK (
        (state = 'issued'
            AND bootstrap_session_id IS NULL
            AND consumed_by IS NULL AND claimed_at IS NULL
            AND session_expires_at IS NULL AND consumed_at IS NULL)
        OR
        (state = 'claimed'
            AND bootstrap_session_id IS NOT NULL AND claimed_at IS NOT NULL
            AND session_expires_at IS NOT NULL AND session_expires_at > claimed_at
            AND session_expires_at <= proof_expires_at
            AND claimed_at <= proof_expires_at
            AND consumed_by IS NULL AND consumed_at IS NULL)
        OR
        (state = 'consumed'
            AND bootstrap_session_id IS NOT NULL AND claimed_at IS NOT NULL
            AND session_expires_at IS NOT NULL AND session_expires_at > claimed_at
            AND session_expires_at <= proof_expires_at
            AND claimed_at <= proof_expires_at
            AND consumed_by IS NOT NULL AND consumed_at IS NOT NULL
            AND consumed_at >= claimed_at AND consumed_at <= session_expires_at
            AND consumed_at <= proof_expires_at)
        OR (state = 'expired'
            AND consumed_by IS NULL AND consumed_at IS NULL
            AND (
                (bootstrap_session_id IS NULL AND claimed_at IS NULL AND session_expires_at IS NULL)
                OR (bootstrap_session_id IS NOT NULL AND claimed_at IS NOT NULL
                    AND session_expires_at IS NOT NULL AND session_expires_at > claimed_at
                    AND session_expires_at <= proof_expires_at AND claimed_at <= proof_expires_at)
            ))
    ),
    UNIQUE (bootstrap_proof_id, state)
);

CREATE TABLE carlina.bootstrap_sessions (
    bootstrap_session_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    bootstrap_proof_id uuid NOT NULL UNIQUE
        REFERENCES carlina.bootstrap_proofs (bootstrap_proof_id) ON DELETE RESTRICT,
    cookie_hash character(64) NOT NULL UNIQUE,
    state text NOT NULL DEFAULT 'claimed',
    claimed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    failed_attempts smallint NOT NULL DEFAULT 0,
    last_attempt_at timestamptz,
    CONSTRAINT bootstrap_sessions_cookie_hash_format CHECK (cookie_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT bootstrap_sessions_state_value CHECK (state IN ('claimed', 'consumed', 'expired')),
    CONSTRAINT bootstrap_sessions_attempt_bounds CHECK (failed_attempts BETWEEN 0 AND 20),
    CONSTRAINT bootstrap_sessions_lifetime_shape CHECK (
        expires_at > claimed_at
        AND (
            (state = 'claimed' AND consumed_at IS NULL)
            OR (state = 'consumed' AND consumed_at IS NOT NULL
                AND consumed_at >= claimed_at AND consumed_at <= expires_at)
            OR (state = 'expired' AND consumed_at IS NULL)
        )
    ),
    CONSTRAINT bootstrap_sessions_proof_state_fk
        FOREIGN KEY (bootstrap_proof_id, state)
        REFERENCES carlina.bootstrap_proofs (bootstrap_proof_id, state)
        ON DELETE RESTRICT
        DEFERRABLE INITIALLY DEFERRED,
    UNIQUE (bootstrap_session_id, bootstrap_proof_id, state, claimed_at, expires_at)
);

ALTER TABLE carlina.bootstrap_proofs
    ADD CONSTRAINT bootstrap_proofs_pre_auth_session_fk
    FOREIGN KEY (
        bootstrap_session_id, bootstrap_proof_id, state, claimed_at, session_expires_at
    ) REFERENCES carlina.bootstrap_sessions (
        bootstrap_session_id, bootstrap_proof_id, state, claimed_at, expires_at
    )
    ON DELETE RESTRICT
    DEFERRABLE INITIALLY DEFERRED;

CREATE INDEX bootstrap_proofs_state_expiry
    ON carlina.bootstrap_proofs (state, proof_expires_at, bootstrap_proof_id)
    WHERE state IN ('issued', 'claimed');

CREATE INDEX bootstrap_sessions_state_expiry
    ON carlina.bootstrap_sessions (state, expires_at, bootstrap_session_id)
    WHERE state = 'claimed';

CREATE FUNCTION carlina.enforce_runtime_revision_secret_material_set_digest()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    target_revision_id uuid;
    stored_digest character(64);
    computed_digest text;
BEGIN
    IF TG_OP = 'DELETE' THEN
        target_revision_id := OLD.revision_id;
    ELSE
        target_revision_id := NEW.revision_id;
    END IF;
    SELECT secret_material_set_digest
    INTO stored_digest
    FROM carlina.runtime_configuration_revisions
    WHERE revision_id = target_revision_id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT encode(sha256(convert_to(
        '{"domain":"carlina.runtime-secret-material-set.v1","materials":[' ||
        COALESCE(string_agg(
            '{"material_version":' || reference.material_version::text ||
            ',"secret_slot_id":"' || reference.secret_slot_id::text || '"}',
            ',' ORDER BY reference.secret_slot_id::text, reference.material_version
        ), '') ||
        ']}', 'UTF8')), 'hex')
    INTO computed_digest
    FROM carlina.runtime_revision_secret_materials AS reference
    WHERE reference.revision_id = target_revision_id;

    IF stored_digest <> computed_digest THEN
        RAISE EXCEPTION 'runtime revision secret material set digest does not match immutable references'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER runtime_configuration_revisions_secret_set_digest_check
    AFTER INSERT OR UPDATE OR DELETE ON carlina.runtime_configuration_revisions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_runtime_revision_secret_material_set_digest();

CREATE CONSTRAINT TRIGGER runtime_revision_secret_materials_secret_set_digest_check
    AFTER INSERT OR UPDATE OR DELETE ON carlina.runtime_revision_secret_materials
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_runtime_revision_secret_material_set_digest();

CREATE FUNCTION carlina.reject_runtime_configuration_revision_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'runtime configuration revisions are immutable' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER runtime_configuration_revisions_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.runtime_configuration_revisions
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_runtime_configuration_revision_mutation();

CREATE FUNCTION carlina.reject_runtime_revision_secret_material_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'runtime revision secret references are immutable' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER runtime_revision_secret_materials_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.runtime_revision_secret_materials
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_runtime_revision_secret_material_mutation();

CREATE FUNCTION carlina.enforce_runtime_secret_slot_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.slot_key IS DISTINCT FROM OLD.slot_key
        OR NEW.purpose IS DISTINCT FROM OLD.purpose
        OR NEW.kind IS DISTINCT FROM OLD.kind
        OR NEW.created_by IS DISTINCT FROM OLD.created_by
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'runtime secret slot identity is immutable' USING ERRCODE = '55000';
    END IF;
    IF NEW.active_material_version IS DISTINCT FROM OLD.active_material_version THEN
        IF NEW.slot_revision <> OLD.slot_revision + 1 THEN
            RAISE EXCEPTION 'runtime secret slot revision must advance with its active material' USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.slot_revision <> OLD.slot_revision THEN
        RAISE EXCEPTION 'runtime secret slot revision changed without an active material change' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER runtime_secret_slots_enforce_mutation
    BEFORE UPDATE ON carlina.runtime_secret_slots
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_runtime_secret_slot_mutation();

CREATE FUNCTION carlina.enforce_runtime_secret_material_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'runtime secret materials are immutable' USING ERRCODE = '55000';
    END IF;
    IF NEW.secret_slot_id IS DISTINCT FROM OLD.secret_slot_id
        OR NEW.material_version IS DISTINCT FROM OLD.material_version
        OR NEW.purpose IS DISTINCT FROM OLD.purpose
        OR NEW.public_fingerprint IS DISTINCT FROM OLD.public_fingerprint
        OR NEW.created_by IS DISTINCT FROM OLD.created_by
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'runtime secret material identity is immutable' USING ERRCODE = '55000';
    END IF;
    IF NEW.envelope_version <> OLD.envelope_version + 1 THEN
        RAISE EXCEPTION 'runtime secret envelope version must advance by one' USING ERRCODE = '55000';
    END IF;
    IF NEW.key_id = OLD.key_id
        AND NEW.nonce = OLD.nonce
        AND NEW.ciphertext = OLD.ciphertext THEN
        RAISE EXCEPTION 'runtime secret envelope rewrap must change its envelope' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER runtime_secret_materials_enforce_mutation
    BEFORE UPDATE OR DELETE ON carlina.runtime_secret_materials
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_runtime_secret_material_mutation();

CREATE FUNCTION carlina.reject_runtime_configuration_validation_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'runtime configuration validations are append-only' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER runtime_configuration_validations_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.runtime_configuration_validations
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_runtime_configuration_validation_mutation();

CREATE FUNCTION carlina.reject_runtime_configuration_activation_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'runtime configuration activations are append-only' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER runtime_configuration_activations_reject_mutation
    BEFORE UPDATE OR DELETE ON carlina.runtime_configuration_activations
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_runtime_configuration_activation_mutation();

COMMENT ON TABLE carlina.runtime_configuration_revisions IS
    'Immutable bounded canonical runtime documents; no host paths or plaintext secrets';
COMMENT ON TABLE carlina.runtime_secret_slots IS
    'Stable secret metadata and current material pointer; safe projections omit envelopes';
COMMENT ON TABLE carlina.runtime_secret_materials IS
    'Versioned AES-GCM envelopes; plaintext never enters the database';
COMMENT ON TABLE carlina.runtime_revision_secret_materials IS
    'Exact immutable secret material versions referenced by one runtime revision';
COMMENT ON TABLE carlina.runtime_configuration_validations IS
    'Append-only redacted runtime validation observations without raw provider responses';
COMMENT ON TABLE carlina.runtime_configuration_activations IS
    'Append-only activation facts; definition reconciliation is added in a later slice';
COMMENT ON TABLE carlina.bootstrap_proofs IS
    'Hashed single-use first-run proof state; no proof or cookie plaintext';
COMMENT ON TABLE carlina.bootstrap_sessions IS
    'Pre-auth hashed bootstrap cookie state, separate from ordinary user sessions';
