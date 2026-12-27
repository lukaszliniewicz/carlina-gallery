-- One key encrypts all stored passwords and API keys. The installation keeps a
-- value sealed with it, which shows at the start whether the key file is right.

DROP TABLE carlina.credential_retired_keys;
DROP TABLE carlina.credential_key_attestations;
DROP FUNCTION carlina.enforce_credential_retired_key_append_only();
DROP FUNCTION carlina.enforce_credential_key_attestation_envelope();

DROP TRIGGER installation_enforce_credential_key_authority_mutation ON carlina.installation;
DROP FUNCTION carlina.enforce_installation_credential_key_authority_mutation();
ALTER TABLE carlina.installation
    DROP CONSTRAINT installation_installation_id_unique,
    DROP COLUMN credential_active_key_id,
    DROP COLUMN credential_key_generation,
    ADD COLUMN encryption_key_check bytea;
COMMENT ON COLUMN carlina.installation.encryption_key_check IS
    'Nonce and ciphertext of a fixed text, sealed with the encryption key; empty until the first start with a key';

DROP TRIGGER runtime_secret_materials_enforce_envelope ON carlina.runtime_secret_materials;
DROP FUNCTION carlina.enforce_runtime_secret_material_envelope();
ALTER TABLE carlina.runtime_secret_materials
    DROP COLUMN key_id,
    DROP COLUMN envelope_version,
    ALTER COLUMN nonce DROP NOT NULL,
    ALTER COLUMN ciphertext DROP NOT NULL,
    ADD CONSTRAINT runtime_secret_materials_envelope_shape CHECK ((nonce IS NULL) = (ciphertext IS NULL));

-- Runtime revisions point to these rows for good. When the key is lost, a row
-- therefore stays and only its encrypted value goes.
CREATE FUNCTION carlina.enforce_runtime_secret_material_immutability()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.ciphertext IS NULL THEN
            RAISE EXCEPTION 'runtime secret material needs an encrypted value' USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;
    IF TG_OP = 'DELETE'
        OR NEW.secret_slot_id IS DISTINCT FROM OLD.secret_slot_id
        OR NEW.material_version IS DISTINCT FROM OLD.material_version
        OR NEW.purpose IS DISTINCT FROM OLD.purpose
        OR NEW.public_fingerprint IS DISTINCT FROM OLD.public_fingerprint
        OR NEW.created_by IS DISTINCT FROM OLD.created_by
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
        OR (NEW.ciphertext IS NOT NULL
            AND (NEW.nonce IS DISTINCT FROM OLD.nonce OR NEW.ciphertext IS DISTINCT FROM OLD.ciphertext)) THEN
        RAISE EXCEPTION 'runtime secret materials are immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER runtime_secret_materials_enforce_immutability
    BEFORE INSERT OR UPDATE OR DELETE ON carlina.runtime_secret_materials
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_runtime_secret_material_immutability();

DROP TRIGGER connector_credentials_enforce_envelope ON carlina.connector_credentials;
DROP FUNCTION carlina.enforce_connector_credential_envelope();
ALTER TABLE carlina.connector_credentials
    DROP CONSTRAINT connector_credentials_envelope_state_shape,
    DROP COLUMN key_id,
    DROP COLUMN envelope_version,
    ADD CONSTRAINT connector_credentials_envelope_state_shape CHECK (
        (state IN ('active', 'superseded') AND nonce IS NOT NULL AND ciphertext IS NOT NULL)
        OR (state = 'revoked' AND nonce IS NULL AND ciphertext IS NULL)
    );
CREATE FUNCTION carlina.enforce_connector_credential_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NOT (
        (OLD.state = 'active' AND NEW.state IN ('active', 'superseded', 'revoked'))
        OR (OLD.state = 'superseded' AND NEW.state IN ('superseded', 'revoked'))
        OR (OLD.state = 'revoked' AND NEW.state = 'revoked')
    ) THEN
        RAISE EXCEPTION 'connector credential state transition is not allowed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER connector_credentials_enforce_state
    BEFORE UPDATE ON carlina.connector_credentials
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_connector_credential_state();

DROP TRIGGER nextcloud_login_flows_enforce_envelope ON carlina.nextcloud_login_flows;
DROP FUNCTION carlina.enforce_nextcloud_login_flow_envelope();
ALTER TABLE carlina.nextcloud_login_flows
    DROP CONSTRAINT nextcloud_login_flows_envelope_state_shape,
    DROP COLUMN key_id,
    DROP COLUMN envelope_version,
    ADD CONSTRAINT nextcloud_login_flows_envelope_state_shape CHECK (
        (state = 'pending' AND nonce IS NOT NULL AND poll_token_ciphertext IS NOT NULL)
        OR (state <> 'pending' AND nonce IS NULL AND poll_token_ciphertext IS NULL)
    );
CREATE FUNCTION carlina.enforce_nextcloud_login_flow_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.state <> 'pending' AND NEW.state <> OLD.state THEN
        RAISE EXCEPTION 'Nextcloud login-flow state transition is not allowed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER nextcloud_login_flows_enforce_state
    BEFORE UPDATE ON carlina.nextcloud_login_flows
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_nextcloud_login_flow_state();

-- nextcloud_credential_cleanups_state_shape already says which state has an
-- encrypted value.
DROP TRIGGER nextcloud_credential_cleanups_enforce_envelope ON carlina.nextcloud_credential_cleanups;
DROP FUNCTION carlina.enforce_nextcloud_credential_cleanup_envelope();
ALTER TABLE carlina.nextcloud_credential_cleanups
    DROP COLUMN key_id,
    DROP COLUMN envelope_version;
CREATE FUNCTION carlina.enforce_nextcloud_credential_cleanup_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.state = 'deleted' AND NEW.state <> 'deleted' THEN
        RAISE EXCEPTION 'Nextcloud credential-cleanup state transition is not allowed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER nextcloud_credential_cleanups_enforce_state
    BEFORE UPDATE ON carlina.nextcloud_credential_cleanups
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_nextcloud_credential_cleanup_state();

ALTER TABLE carlina.nextcloud_origin_validation_attempts
    DROP CONSTRAINT nextcloud_origin_validation_attempts_state_shape,
    DROP COLUMN key_id,
    DROP COLUMN envelope_version,
    ADD CONSTRAINT nextcloud_origin_validation_attempts_state_shape CHECK (
        (state='starting' AND nonce IS NULL AND ciphertext IS NULL AND attached_at IS NULL
            AND last_poll_claim_id IS NULL AND finished_at IS NULL AND published_at IS NULL AND terminalized_at IS NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NULL)
        OR (state='pending' AND nonce IS NOT NULL AND ciphertext IS NOT NULL AND attached_at IS NOT NULL
            AND finished_at IS NULL AND published_at IS NULL AND terminalized_at IS NULL AND outcome_proof_digest IS NULL
            AND publication_command_id IS NULL)
        OR (state='ready_succeeded' AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NULL AND terminalized_at IS NULL
            AND outcome_proof_digest ~ '^[0-9a-f]{64}$' AND publication_command_id IS NULL)
        OR (state='ready_failed' AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NULL AND terminalized_at IS NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NULL)
        OR (state='published_succeeded' AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NOT NULL AND terminalized_at IS NULL
            AND outcome_proof_digest ~ '^[0-9a-f]{64}$' AND publication_command_id IS NOT NULL)
        OR (state='published_failed' AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NOT NULL AND terminalized_at IS NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NOT NULL)
        OR (state IN ('cancelled','expired','abandoned') AND nonce IS NULL AND ciphertext IS NULL
            AND poll_claim_id IS NULL AND finished_at IS NULL AND published_at IS NULL AND terminalized_at IS NOT NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NULL)
    );
