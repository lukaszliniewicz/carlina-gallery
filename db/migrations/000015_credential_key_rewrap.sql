-- Credential-key authority is intentionally database-fenced.  This migration
-- stores only key identifiers and ciphertext envelopes; protected key files,
-- plaintext, host paths, and restore-proof envelopes stay outside PostgreSQL.

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM carlina.connector_credentials
        WHERE secret_kind = 'refresh_token'
    ) THEN
        RAISE EXCEPTION
            'migration 15 cannot upgrade connector refresh_token credentials; remove or explicitly migrate them before retrying'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

ALTER TABLE carlina.installation
    ADD COLUMN credential_active_key_id text,
    ADD COLUMN credential_key_generation bigint NOT NULL DEFAULT 0,
    ADD CONSTRAINT installation_installation_id_unique UNIQUE (installation_id),
    ADD CONSTRAINT installation_credential_key_authority_shape CHECK (
        (credential_key_generation = 0 AND credential_active_key_id IS NULL)
        OR
        (
            credential_key_generation > 0
            AND credential_active_key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
        )
    );

ALTER TABLE carlina.connector_credentials
    ADD COLUMN envelope_version bigint NOT NULL DEFAULT 1,
    ALTER COLUMN key_id DROP NOT NULL,
    ALTER COLUMN nonce DROP NOT NULL,
    ALTER COLUMN ciphertext DROP NOT NULL;

ALTER TABLE carlina.nextcloud_login_flows
    ADD COLUMN envelope_version bigint NOT NULL DEFAULT 1,
    ALTER COLUMN key_id DROP NOT NULL,
    ALTER COLUMN nonce DROP NOT NULL;

ALTER TABLE carlina.nextcloud_credential_cleanups
    ADD COLUMN envelope_version bigint NOT NULL DEFAULT 1,
    ALTER COLUMN key_id DROP NOT NULL;

-- Terminal records no longer retain a misleading key identifier or partial
-- envelope.  These updates run before the strengthened state constraints.
UPDATE carlina.connector_credentials
SET key_id = NULL, nonce = NULL, ciphertext = NULL
WHERE state = 'revoked';

UPDATE carlina.nextcloud_login_flows
SET key_id = NULL, nonce = NULL, poll_token_ciphertext = NULL
WHERE state <> 'pending';

UPDATE carlina.nextcloud_credential_cleanups
SET key_id = NULL, nonce = NULL, ciphertext = NULL
WHERE state = 'deleted';

ALTER TABLE carlina.connector_credentials
    ADD CONSTRAINT connector_credentials_envelope_version_positive CHECK (envelope_version > 0),
    ADD CONSTRAINT connector_credentials_envelope_state_shape CHECK (
        (
            state IN ('active', 'superseded')
            AND key_id IS NOT NULL AND nonce IS NOT NULL AND ciphertext IS NOT NULL
        )
        OR
        (
            state = 'revoked'
            AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL
        )
    ),
    DROP CONSTRAINT connector_credentials_secret_kind_value,
    ADD CONSTRAINT connector_credentials_secret_kind_value CHECK (secret_kind = 'app_password');

ALTER TABLE carlina.nextcloud_login_flows
    ADD CONSTRAINT nextcloud_login_flows_envelope_version_positive CHECK (envelope_version > 0),
    ADD CONSTRAINT nextcloud_login_flows_envelope_state_shape CHECK (
        (state = 'pending'
            AND key_id IS NOT NULL AND nonce IS NOT NULL AND poll_token_ciphertext IS NOT NULL)
        OR
        (state IN ('completed', 'expired', 'failed', 'cancelled')
            AND key_id IS NULL AND nonce IS NULL AND poll_token_ciphertext IS NULL)
    );

ALTER TABLE carlina.nextcloud_credential_cleanups
    ADD CONSTRAINT nextcloud_credential_cleanups_envelope_version_positive CHECK (envelope_version > 0),
    ADD CONSTRAINT nextcloud_credential_cleanups_envelope_state_shape CHECK (
        (state = 'pending' AND key_id IS NOT NULL AND nonce IS NOT NULL AND ciphertext IS NOT NULL)
        OR (state = 'deleted' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL)
    );

-- A populated migration-14 catalog has no durable authority row yet.  Infer
-- generation one only when every retained legacy envelope agrees on one key;
-- otherwise stop safely for operator adjudication rather than guessing.
DO $$
DECLARE
    retained_key_count bigint;
    inferred_key_id text;
BEGIN
    PERFORM 1
    FROM carlina.installation
    WHERE singleton
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'migration 15 requires the singleton installation row' USING ERRCODE = '55000';
    END IF;

    SELECT count(DISTINCT key_id), min(key_id)
    INTO retained_key_count, inferred_key_id
    FROM (
        SELECT key_id
        FROM carlina.runtime_secret_materials
        UNION ALL
        SELECT key_id
        FROM carlina.connector_credentials
        WHERE state IN ('active', 'superseded')
        UNION ALL
        SELECT key_id
        FROM carlina.nextcloud_login_flows
        WHERE state = 'pending'
        UNION ALL
        SELECT key_id
        FROM carlina.nextcloud_credential_cleanups
        WHERE state = 'pending'
    ) AS retained_envelopes;

    IF retained_key_count > 1 THEN
        RAISE EXCEPTION
            'migration 15 cannot infer credential key authority: retained envelopes use more than one key ID'
            USING ERRCODE = '55000';
    END IF;

    IF retained_key_count = 1 THEN
        UPDATE carlina.installation
        SET credential_active_key_id = inferred_key_id,
            credential_key_generation = 1
        WHERE singleton;
    END IF;
END;
$$;

CREATE TABLE carlina.credential_key_attestations (
    installation_id uuid NOT NULL
        REFERENCES carlina.installation (installation_id) ON DELETE RESTRICT,
    key_generation bigint NOT NULL,
    active_key_id text NOT NULL,
    key_id text NOT NULL,
    nonce bytea NOT NULL,
    ciphertext bytea NOT NULL,
    envelope_version bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (installation_id, key_generation),
    CONSTRAINT credential_key_attestations_generation_positive CHECK (key_generation > 0),
    CONSTRAINT credential_key_attestations_active_key_id_format CHECK (
        active_key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT credential_key_attestations_key_id_format CHECK (
        key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT credential_key_attestations_nonce_size CHECK (
        octet_length(nonce) BETWEEN 12 AND 32
    ),
    CONSTRAINT credential_key_attestations_ciphertext_size CHECK (
        octet_length(ciphertext) BETWEEN 17 AND 16384
    ),
    CONSTRAINT credential_key_attestations_envelope_version_positive CHECK (envelope_version > 0),
    UNIQUE (installation_id, key_generation, active_key_id)
);

CREATE TABLE carlina.credential_retired_keys (
    retired_key_id text PRIMARY KEY,
    installation_id uuid NOT NULL
        REFERENCES carlina.installation (installation_id) ON DELETE RESTRICT,
    target_key_generation bigint NOT NULL,
    successful_rewrap_job_id uuid NOT NULL
        REFERENCES carlina.jobs (job_id) ON DELETE RESTRICT,
    restore_proof_digest character(64) NOT NULL,
    retired_by_user_id uuid NOT NULL
        REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    retired_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT credential_retired_keys_key_id_format CHECK (
        retired_key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT credential_retired_keys_target_generation_positive CHECK (target_key_generation > 0),
    CONSTRAINT credential_retired_keys_target_attestation_fk
        FOREIGN KEY (installation_id, target_key_generation)
        REFERENCES carlina.credential_key_attestations (installation_id, key_generation)
        ON DELETE RESTRICT,
    CONSTRAINT credential_retired_keys_restore_proof_digest_format CHECK (
        restore_proof_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT credential_retired_keys_timestamp_shape CHECK (retired_at >= created_at),
    UNIQUE (installation_id, target_key_generation),
    UNIQUE (successful_rewrap_job_id)
);

CREATE INDEX runtime_secret_materials_key_rewrap
    ON carlina.runtime_secret_materials (key_id, secret_slot_id, material_version);

CREATE INDEX connector_credentials_key_rewrap
    ON carlina.connector_credentials (key_id, credential_id)
    WHERE state IN ('active', 'superseded');

CREATE INDEX nextcloud_login_flows_key_rewrap
    ON carlina.nextcloud_login_flows (key_id, flow_id)
    WHERE state = 'pending';

CREATE INDEX nextcloud_credential_cleanups_key_rewrap
    ON carlina.nextcloud_credential_cleanups (key_id, cleanup_id)
    WHERE state = 'pending';

CREATE INDEX credential_key_attestations_key_rewrap
    ON carlina.credential_key_attestations (key_id, installation_id, key_generation);

CREATE INDEX credential_retired_keys_target_generation
    ON carlina.credential_retired_keys (installation_id, target_key_generation DESC, retired_at DESC);

CREATE FUNCTION carlina.enforce_installation_credential_key_authority_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.credential_active_key_id IS NOT DISTINCT FROM OLD.credential_active_key_id
        AND NEW.credential_key_generation = OLD.credential_key_generation THEN
        RETURN NEW;
    END IF;

    IF OLD.credential_key_generation = 0 THEN
        IF NEW.credential_key_generation <> 1 OR NEW.credential_active_key_id IS NULL THEN
            RAISE EXCEPTION 'credential key authority initialization must set generation one and an active key ID'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.credential_key_generation <> OLD.credential_key_generation + 1
        OR NEW.credential_active_key_id IS NULL
        OR NEW.credential_active_key_id IS NOT DISTINCT FROM OLD.credential_active_key_id THEN
        RAISE EXCEPTION 'credential key authority generation must advance by one with an active key ID'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.credential_key_generation > 0 THEN
        PERFORM 1
        FROM carlina.credential_key_attestations
        WHERE installation_id = OLD.installation_id
          AND key_generation = OLD.credential_key_generation
          AND active_key_id = OLD.credential_active_key_id
        FOR SHARE;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'credential key authority cannot advance before the current generation is attested'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF OLD.credential_key_generation > 1 AND NOT EXISTS (
        SELECT 1
        FROM carlina.credential_retired_keys
        WHERE installation_id = OLD.installation_id
          AND target_key_generation = OLD.credential_key_generation
    ) THEN
        RAISE EXCEPTION 'credential key authority cannot advance before the current generation is retired'
            USING ERRCODE = '55000';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM carlina.credential_retired_keys
        WHERE retired_key_id = NEW.credential_active_key_id
    ) THEN
        RAISE EXCEPTION 'a retired credential key ID cannot become active again' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER installation_enforce_credential_key_authority_mutation
    BEFORE UPDATE OF credential_active_key_id, credential_key_generation ON carlina.installation
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_installation_credential_key_authority_mutation();

CREATE FUNCTION carlina.enforce_connector_credential_envelope()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    authority_key_id text;
    envelope_changed boolean;
BEGIN
    SELECT credential_active_key_id
    INTO authority_key_id
    FROM carlina.installation
    WHERE singleton
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'credential key authority is unavailable' USING ERRCODE = '55000';
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NEW.envelope_version <> 1 THEN
            RAISE EXCEPTION 'connector credential envelope must begin at version one' USING ERRCODE = '55000';
        END IF;
        IF NEW.key_id IS NOT NULL AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'connector credential envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    ELSE
        IF NOT (
            (OLD.state = 'active' AND NEW.state IN ('active', 'superseded', 'revoked'))
            OR (OLD.state = 'superseded' AND NEW.state IN ('superseded', 'revoked'))
            OR (OLD.state = 'revoked' AND NEW.state = 'revoked')
        ) THEN
            RAISE EXCEPTION 'connector credential state transition is not allowed' USING ERRCODE = '55000';
        END IF;
        envelope_changed := NEW.key_id IS DISTINCT FROM OLD.key_id
            OR NEW.nonce IS DISTINCT FROM OLD.nonce
            OR NEW.ciphertext IS DISTINCT FROM OLD.ciphertext;
        IF envelope_changed AND NEW.envelope_version <> OLD.envelope_version + 1 THEN
            RAISE EXCEPTION 'connector credential envelope version must advance by one' USING ERRCODE = '55000';
        ELSIF NOT envelope_changed AND NEW.envelope_version <> OLD.envelope_version THEN
            RAISE EXCEPTION 'connector credential envelope version changed without an envelope change'
                USING ERRCODE = '55000';
        END IF;
        IF envelope_changed AND NEW.key_id IS NOT NULL
            AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'connector credential envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER connector_credentials_enforce_envelope
    BEFORE INSERT OR UPDATE ON carlina.connector_credentials
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_connector_credential_envelope();

CREATE FUNCTION carlina.enforce_nextcloud_login_flow_envelope()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    authority_key_id text;
    envelope_changed boolean;
BEGIN
    SELECT credential_active_key_id
    INTO authority_key_id
    FROM carlina.installation
    WHERE singleton
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'credential key authority is unavailable' USING ERRCODE = '55000';
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NEW.envelope_version <> 1 THEN
            RAISE EXCEPTION 'Nextcloud login-flow envelope must begin at version one' USING ERRCODE = '55000';
        END IF;
        IF NEW.key_id IS NOT NULL AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'Nextcloud login-flow envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    ELSE
        IF NOT (
            (OLD.state = 'pending' AND NEW.state IN ('pending', 'completed', 'expired', 'failed', 'cancelled'))
            OR (OLD.state IN ('completed', 'expired', 'failed', 'cancelled') AND NEW.state = OLD.state)
        ) THEN
            RAISE EXCEPTION 'Nextcloud login-flow state transition is not allowed' USING ERRCODE = '55000';
        END IF;
        envelope_changed := NEW.key_id IS DISTINCT FROM OLD.key_id
            OR NEW.nonce IS DISTINCT FROM OLD.nonce
            OR NEW.poll_token_ciphertext IS DISTINCT FROM OLD.poll_token_ciphertext;
        IF envelope_changed AND NEW.envelope_version <> OLD.envelope_version + 1 THEN
            RAISE EXCEPTION 'Nextcloud login-flow envelope version must advance by one' USING ERRCODE = '55000';
        ELSIF NOT envelope_changed AND NEW.envelope_version <> OLD.envelope_version THEN
            RAISE EXCEPTION 'Nextcloud login-flow envelope version changed without an envelope change'
                USING ERRCODE = '55000';
        END IF;
        IF envelope_changed AND NEW.key_id IS NOT NULL
            AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'Nextcloud login-flow envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER nextcloud_login_flows_enforce_envelope
    BEFORE INSERT OR UPDATE ON carlina.nextcloud_login_flows
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_nextcloud_login_flow_envelope();

CREATE FUNCTION carlina.enforce_nextcloud_credential_cleanup_envelope()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    authority_key_id text;
    envelope_changed boolean;
BEGIN
    SELECT credential_active_key_id
    INTO authority_key_id
    FROM carlina.installation
    WHERE singleton
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'credential key authority is unavailable' USING ERRCODE = '55000';
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NEW.envelope_version <> 1 THEN
            RAISE EXCEPTION 'Nextcloud credential-cleanup envelope must begin at version one' USING ERRCODE = '55000';
        END IF;
        IF NEW.key_id IS NOT NULL AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'Nextcloud credential-cleanup envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    ELSE
        IF NOT (
            (OLD.state = 'pending' AND NEW.state IN ('pending', 'deleted'))
            OR (OLD.state = 'deleted' AND NEW.state = 'deleted')
        ) THEN
            RAISE EXCEPTION 'Nextcloud credential-cleanup state transition is not allowed' USING ERRCODE = '55000';
        END IF;
        envelope_changed := NEW.key_id IS DISTINCT FROM OLD.key_id
            OR NEW.nonce IS DISTINCT FROM OLD.nonce
            OR NEW.ciphertext IS DISTINCT FROM OLD.ciphertext;
        IF envelope_changed AND NEW.envelope_version <> OLD.envelope_version + 1 THEN
            RAISE EXCEPTION 'Nextcloud credential-cleanup envelope version must advance by one'
                USING ERRCODE = '55000';
        ELSIF NOT envelope_changed AND NEW.envelope_version <> OLD.envelope_version THEN
            RAISE EXCEPTION 'Nextcloud credential-cleanup envelope version changed without an envelope change'
                USING ERRCODE = '55000';
        END IF;
        IF envelope_changed AND NEW.key_id IS NOT NULL
            AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'Nextcloud credential-cleanup envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER nextcloud_credential_cleanups_enforce_envelope
    BEFORE INSERT OR UPDATE ON carlina.nextcloud_credential_cleanups
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_nextcloud_credential_cleanup_envelope();

DROP TRIGGER runtime_secret_materials_enforce_mutation ON carlina.runtime_secret_materials;
DROP FUNCTION carlina.enforce_runtime_secret_material_mutation();

CREATE FUNCTION carlina.enforce_runtime_secret_material_envelope()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    authority_key_id text;
    envelope_changed boolean;
BEGIN
    SELECT credential_active_key_id
    INTO authority_key_id
    FROM carlina.installation
    WHERE singleton
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'credential key authority is unavailable' USING ERRCODE = '55000';
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'runtime secret materials are immutable' USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.envelope_version <> 1 THEN
            RAISE EXCEPTION 'runtime secret envelope must begin at version one' USING ERRCODE = '55000';
        END IF;
        IF NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'runtime secret envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    ELSE
        IF NEW.secret_slot_id IS DISTINCT FROM OLD.secret_slot_id
            OR NEW.material_version IS DISTINCT FROM OLD.material_version
            OR NEW.purpose IS DISTINCT FROM OLD.purpose
            OR NEW.public_fingerprint IS DISTINCT FROM OLD.public_fingerprint
            OR NEW.created_by IS DISTINCT FROM OLD.created_by
            OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'runtime secret material identity is immutable' USING ERRCODE = '55000';
        END IF;
        envelope_changed := NEW.key_id IS DISTINCT FROM OLD.key_id
            OR NEW.nonce IS DISTINCT FROM OLD.nonce
            OR NEW.ciphertext IS DISTINCT FROM OLD.ciphertext;
        IF envelope_changed AND NEW.envelope_version <> OLD.envelope_version + 1 THEN
            RAISE EXCEPTION 'runtime secret envelope version must advance by one' USING ERRCODE = '55000';
        ELSIF NOT envelope_changed AND NEW.envelope_version <> OLD.envelope_version THEN
            RAISE EXCEPTION 'runtime secret envelope version changed without an envelope change'
                USING ERRCODE = '55000';
        END IF;
        IF envelope_changed AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'runtime secret envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER runtime_secret_materials_enforce_envelope
    BEFORE INSERT OR UPDATE OR DELETE ON carlina.runtime_secret_materials
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_runtime_secret_material_envelope();

CREATE FUNCTION carlina.enforce_credential_key_attestation_envelope()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    authority_installation_id uuid;
    authority_key_id text;
    authority_generation bigint;
    envelope_changed boolean;
BEGIN
    SELECT installation_id, credential_active_key_id, credential_key_generation
    INTO authority_installation_id, authority_key_id, authority_generation
    FROM carlina.installation
    WHERE singleton
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'credential key authority is unavailable' USING ERRCODE = '55000';
    END IF;

    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'credential key attestations are append-only' USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.installation_id IS DISTINCT FROM authority_installation_id
            OR NEW.key_generation <> authority_generation
            OR NEW.active_key_id IS DISTINCT FROM authority_key_id
            OR NEW.envelope_version <> 1 THEN
            RAISE EXCEPTION 'credential key attestation must describe the current credential authority at envelope version one'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'credential key attestation envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    ELSE
        IF NEW.installation_id IS DISTINCT FROM OLD.installation_id
            OR NEW.key_generation IS DISTINCT FROM OLD.key_generation
            OR NEW.active_key_id IS DISTINCT FROM OLD.active_key_id
            OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'credential key attestation identity is immutable' USING ERRCODE = '55000';
        END IF;
        envelope_changed := NEW.key_id IS DISTINCT FROM OLD.key_id
            OR NEW.nonce IS DISTINCT FROM OLD.nonce
            OR NEW.ciphertext IS DISTINCT FROM OLD.ciphertext;
        IF envelope_changed AND NEW.envelope_version <> OLD.envelope_version + 1 THEN
            RAISE EXCEPTION 'credential key attestation envelope version must advance by one'
                USING ERRCODE = '55000';
        ELSIF NOT envelope_changed AND NEW.envelope_version <> OLD.envelope_version THEN
            RAISE EXCEPTION 'credential key attestation envelope version changed without an envelope change'
                USING ERRCODE = '55000';
        END IF;
        IF envelope_changed AND NEW.key_id IS DISTINCT FROM authority_key_id THEN
            RAISE EXCEPTION 'credential key attestation envelope key ID is not the active credential key'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER credential_key_attestations_enforce_envelope
    BEFORE INSERT OR UPDATE OR DELETE ON carlina.credential_key_attestations
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_credential_key_attestation_envelope();

CREATE FUNCTION carlina.enforce_credential_retired_key_append_only()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    authority_installation_id uuid;
    authority_key_id text;
    authority_generation bigint;
    rewrap_job_queue text;
    rewrap_job_kind text;
    rewrap_job_state text;
    rewrap_job_payload jsonb;
    rewrap_job_result jsonb;
    actor_system_role text;
    actor_state text;
    prior_active_key_id text;
BEGIN
    SELECT installation_id, credential_active_key_id, credential_key_generation
    INTO authority_installation_id, authority_key_id, authority_generation
    FROM carlina.installation
    WHERE singleton
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'credential key authority is unavailable' USING ERRCODE = '55000';
    END IF;
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'credential retired-key records are append-only' USING ERRCODE = '55000';
    END IF;
    SELECT system_role, state
    INTO actor_system_role, actor_state
    FROM carlina.users
    WHERE user_id = NEW.retired_by_user_id
    FOR SHARE;
    IF NOT FOUND OR actor_state <> 'active' OR actor_system_role <> 'admin' THEN
        RAISE EXCEPTION 'credential retired-key record requires an active administrator' USING ERRCODE = '55000';
    END IF;
    IF NEW.installation_id IS DISTINCT FROM authority_installation_id
        OR NEW.target_key_generation <> authority_generation
        OR NEW.retired_key_id IS NOT DISTINCT FROM authority_key_id THEN
        RAISE EXCEPTION 'credential retired-key record must target the current authority and a non-active key ID'
            USING ERRCODE = '55000';
    END IF;
    IF authority_generation <= 1 THEN
        RAISE EXCEPTION 'credential retired-key records require a prior credential-key generation'
            USING ERRCODE = '55000';
    END IF;
    SELECT active_key_id
    INTO prior_active_key_id
    FROM carlina.credential_key_attestations
    WHERE installation_id = authority_installation_id
      AND key_generation = authority_generation - 1
    FOR SHARE;
    IF NOT FOUND OR NEW.retired_key_id IS DISTINCT FROM prior_active_key_id THEN
        RAISE EXCEPTION 'credential retired-key record must retire the prior generation active key ID'
            USING ERRCODE = '55000';
    END IF;
    SELECT queue, kind, state, payload, result
    INTO rewrap_job_queue, rewrap_job_kind, rewrap_job_state, rewrap_job_payload, rewrap_job_result
    FROM carlina.jobs
    WHERE job_id = NEW.successful_rewrap_job_id
    FOR SHARE;
    IF NOT FOUND OR rewrap_job_queue <> 'credential' OR rewrap_job_kind <> 'credential.rewrap'
        OR rewrap_job_state <> 'succeeded'
        OR rewrap_job_payload IS DISTINCT FROM jsonb_build_object(
            'schema_version', 1,
            'source_key_id', NEW.retired_key_id,
            'target_key_id', authority_key_id,
            'target_key_generation', authority_generation
        )
        OR rewrap_job_result IS DISTINCT FROM jsonb_build_object(
            'schema_version', 1,
            'target_key_generation', authority_generation
        ) THEN
        RAISE EXCEPTION 'credential retired-key record requires a successful credential rewrap job'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1
        FROM carlina.runtime_secret_materials
        WHERE key_id = NEW.retired_key_id
    ) OR EXISTS (
        SELECT 1
        FROM carlina.connector_credentials
        WHERE key_id = NEW.retired_key_id
          AND state IN ('active', 'superseded')
    ) OR EXISTS (
        SELECT 1
        FROM carlina.nextcloud_login_flows
        WHERE key_id = NEW.retired_key_id
          AND state = 'pending'
    ) OR EXISTS (
        SELECT 1
        FROM carlina.nextcloud_credential_cleanups
        WHERE key_id = NEW.retired_key_id
          AND state = 'pending'
    ) OR EXISTS (
        SELECT 1
        FROM carlina.credential_key_attestations
        WHERE key_id = NEW.retired_key_id
    ) THEN
        RAISE EXCEPTION 'credential retired-key record requires no retained source-key envelopes'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER credential_retired_keys_enforce_append_only
    BEFORE INSERT OR UPDATE OR DELETE ON carlina.credential_retired_keys
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_credential_retired_key_append_only();

COMMENT ON TABLE carlina.credential_key_attestations IS
    'Immutable credential-key generation identities with version-fenced sealed attestations; no plaintext, key bytes, or host paths';
COMMENT ON TABLE carlina.credential_retired_keys IS
    'Append-only retired credential key IDs and restore-proof digests; no protected key material or host paths';
