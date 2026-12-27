-- A temporary staged-origin Login Flow v2 attempt is deliberately separate
-- from both ordinary account linking and schema 69's append-only validation
-- publication.  This table carries only the exact candidate fence, active
-- administrator/session request namespace, browser-secret hash, and a
-- pending encrypted poll envelope.  It never stores an app password, remote
-- account, capability document, response, or unredacted remote failure.

CREATE TABLE carlina.nextcloud_origin_validation_attempts (
    attempt_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    origin_id uuid NOT NULL,
    origin_revision_id uuid NOT NULL,
    definition_digest character(64) NOT NULL,
    canonical_origin text NOT NULL,
    network_policy text NOT NULL,
    authority_generation bigint NOT NULL,
    authority_generation_id uuid NOT NULL,
    authority_digest character(64) NOT NULL,
    lifecycle_revision_id uuid NOT NULL,
    lifecycle_generation bigint NOT NULL,
    lifecycle_state text NOT NULL,
    lifecycle_validation_state text NOT NULL,
    lifecycle_validation_id bigint,
    lifecycle_validation_fact_state text,
    actor_user_id uuid NOT NULL,
    actor_session_id uuid NOT NULL,
    request_id text NOT NULL,
    browser_secret_hash character(64) NOT NULL UNIQUE,
    state text NOT NULL DEFAULT 'starting',
    key_id text,
    nonce bytea,
    ciphertext bytea,
    envelope_version bigint NOT NULL DEFAULT 1,
    poll_claim_id uuid,
    poll_claimed_at timestamptz,
    poll_claim_expires_at timestamptz,
    last_poll_claim_id uuid,
    poll_attempt_count integer NOT NULL DEFAULT 0,
    outcome_proof_digest character(64),
    publication_command_id uuid REFERENCES carlina.nextcloud_origin_commands(command_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    attached_at timestamptz,
    finished_at timestamptz,
    published_at timestamptz,
    terminalized_at timestamptz,
    CONSTRAINT nextcloud_origin_validation_attempts_origin_revision_fk FOREIGN KEY
        (origin_revision_id, origin_id, definition_digest)
        REFERENCES carlina.nextcloud_origin_revisions(origin_revision_id, origin_id, definition_digest) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_validation_attempts_origin_pin_fk FOREIGN KEY
        (origin_revision_id, canonical_origin)
        REFERENCES carlina.nextcloud_origin_pin_witnesses(origin_revision_id, canonical_origin) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_validation_attempts_authority_fk FOREIGN KEY
        (authority_generation, authority_generation_id, authority_digest)
        REFERENCES carlina.nextcloud_origin_authority_generations(authority_generation, authority_generation_id, authority_digest) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_validation_attempts_lifecycle_fk FOREIGN KEY
        (lifecycle_revision_id, lifecycle_generation, origin_id, lifecycle_state)
        REFERENCES carlina.nextcloud_origin_lifecycle_revisions(lifecycle_revision_id, lifecycle_generation, origin_id, state) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_validation_attempts_validation_fact_fk FOREIGN KEY
        (lifecycle_validation_id, origin_revision_id, lifecycle_validation_fact_state)
        REFERENCES carlina.nextcloud_origin_validation_facts(validation_id, origin_revision_id, validation_state) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_validation_attempts_actor_session_fk FOREIGN KEY
        (actor_session_id, actor_user_id) REFERENCES carlina.sessions(session_id, user_id) ON DELETE RESTRICT,
    CONSTRAINT nextcloud_origin_validation_attempts_network_policy CHECK (network_policy IN ('public', 'private_lan')),
    CONSTRAINT nextcloud_origin_validation_attempts_candidate_state CHECK (lifecycle_state='staged' AND lifecycle_validation_state IN ('unvalidated','validation_failed')),
    CONSTRAINT nextcloud_origin_validation_attempts_candidate_fact_shape CHECK (
        (lifecycle_validation_state='unvalidated' AND lifecycle_validation_id IS NULL AND lifecycle_validation_fact_state IS NULL)
        OR (lifecycle_validation_state='validation_failed' AND lifecycle_validation_id IS NOT NULL AND lifecycle_validation_fact_state='failed')
    ),
    CONSTRAINT nextcloud_origin_validation_attempts_request_shape CHECK (
        request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128
        AND request_id !~ '[[:cntrl:]]'
    ),
    CONSTRAINT nextcloud_origin_validation_attempts_secret_hash_shape CHECK (browser_secret_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT nextcloud_origin_validation_attempts_state CHECK (state IN (
        'starting','pending','ready_succeeded','ready_failed','published_succeeded','published_failed','cancelled','expired','abandoned'
    )),
    CONSTRAINT nextcloud_origin_validation_attempts_key_shape CHECK (key_id IS NULL OR key_id ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT nextcloud_origin_validation_attempts_nonce_shape CHECK (nonce IS NULL OR octet_length(nonce) BETWEEN 12 AND 32),
    CONSTRAINT nextcloud_origin_validation_attempts_ciphertext_shape CHECK (ciphertext IS NULL OR octet_length(ciphertext) BETWEEN 17 AND 16384),
    CONSTRAINT nextcloud_origin_validation_attempts_envelope_version CHECK (envelope_version > 0),
    CONSTRAINT nextcloud_origin_validation_attempts_poll_attempts CHECK (poll_attempt_count BETWEEN 0 AND 500),
    CONSTRAINT nextcloud_origin_validation_attempts_expiry CHECK (expires_at > created_at AND expires_at <= created_at + interval '20 minutes'),
    CONSTRAINT nextcloud_origin_validation_attempts_claim_shape CHECK (
        (poll_claim_id IS NULL AND poll_claimed_at IS NULL AND poll_claim_expires_at IS NULL)
        OR (state='pending' AND poll_claim_id IS NOT NULL AND poll_claimed_at IS NOT NULL
            AND poll_claim_expires_at > poll_claimed_at AND poll_claim_expires_at <= poll_claimed_at + interval '10 minutes')
    ),
    CONSTRAINT nextcloud_origin_validation_attempts_state_shape CHECK (
        (state='starting' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND attached_at IS NULL
            AND last_poll_claim_id IS NULL AND finished_at IS NULL AND published_at IS NULL AND terminalized_at IS NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NULL)
        OR (state='pending' AND key_id IS NOT NULL AND nonce IS NOT NULL AND ciphertext IS NOT NULL AND attached_at IS NOT NULL
            AND finished_at IS NULL AND published_at IS NULL AND terminalized_at IS NULL AND outcome_proof_digest IS NULL
            AND publication_command_id IS NULL)
        OR (state='ready_succeeded' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NULL AND terminalized_at IS NULL
            AND outcome_proof_digest ~ '^[0-9a-f]{64}$' AND publication_command_id IS NULL)
        OR (state='ready_failed' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NULL AND terminalized_at IS NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NULL)
        OR (state='published_succeeded' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NOT NULL AND terminalized_at IS NULL
            AND outcome_proof_digest ~ '^[0-9a-f]{64}$' AND publication_command_id IS NOT NULL)
        OR (state='published_failed' AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL AND poll_claim_id IS NULL
            AND last_poll_claim_id IS NOT NULL AND finished_at IS NOT NULL AND published_at IS NOT NULL AND terminalized_at IS NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NOT NULL)
        OR (state IN ('cancelled','expired','abandoned') AND key_id IS NULL AND nonce IS NULL AND ciphertext IS NULL
            AND poll_claim_id IS NULL AND finished_at IS NULL AND published_at IS NULL AND terminalized_at IS NOT NULL
            AND outcome_proof_digest IS NULL AND publication_command_id IS NULL)
    ),
    UNIQUE (actor_user_id, actor_session_id, request_id),
    UNIQUE (attempt_id, origin_revision_id, canonical_origin)
);

CREATE UNIQUE INDEX nextcloud_origin_validation_attempts_one_outstanding_candidate
    ON carlina.nextcloud_origin_validation_attempts(origin_revision_id, lifecycle_revision_id)
    WHERE state IN ('starting','pending');
CREATE INDEX nextcloud_origin_validation_attempts_due
    ON carlina.nextcloud_origin_validation_attempts(expires_at, attempt_id)
    WHERE state IN ('starting','pending');

ALTER TABLE carlina.nextcloud_credential_cleanups
    ADD COLUMN cleanup_scope text NOT NULL DEFAULT 'connector',
    ADD COLUMN origin_validation_attempt_id uuid;

ALTER TABLE carlina.nextcloud_credential_cleanups
    ADD CONSTRAINT nextcloud_credential_cleanups_scope CHECK (cleanup_scope IN ('connector','origin_validation')),
    ADD CONSTRAINT nextcloud_credential_cleanups_scope_shape CHECK (
        (cleanup_scope='connector' AND origin_validation_attempt_id IS NULL)
        OR (cleanup_scope='origin_validation' AND origin_validation_attempt_id IS NOT NULL)
    ),
    ADD CONSTRAINT nextcloud_credential_cleanups_origin_validation_attempt_fk FOREIGN KEY
        (origin_validation_attempt_id, origin_revision_id, server_url)
        REFERENCES carlina.nextcloud_origin_validation_attempts(attempt_id, origin_revision_id, canonical_origin) ON DELETE RESTRICT;
CREATE UNIQUE INDEX nextcloud_credential_cleanups_one_origin_validation_attempt
    ON carlina.nextcloud_credential_cleanups(origin_validation_attempt_id)
    WHERE origin_validation_attempt_id IS NOT NULL;

CREATE FUNCTION carlina.reject_nextcloud_origin_validation_attempt_rewrite()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.attempt_id IS DISTINCT FROM NEW.attempt_id
       OR OLD.origin_id IS DISTINCT FROM NEW.origin_id
       OR OLD.origin_revision_id IS DISTINCT FROM NEW.origin_revision_id
       OR OLD.definition_digest IS DISTINCT FROM NEW.definition_digest
       OR OLD.canonical_origin IS DISTINCT FROM NEW.canonical_origin
       OR OLD.network_policy IS DISTINCT FROM NEW.network_policy
       OR OLD.authority_generation IS DISTINCT FROM NEW.authority_generation
       OR OLD.authority_generation_id IS DISTINCT FROM NEW.authority_generation_id
       OR OLD.authority_digest IS DISTINCT FROM NEW.authority_digest
       OR OLD.lifecycle_revision_id IS DISTINCT FROM NEW.lifecycle_revision_id
       OR OLD.lifecycle_generation IS DISTINCT FROM NEW.lifecycle_generation
       OR OLD.lifecycle_state IS DISTINCT FROM NEW.lifecycle_state
       OR OLD.lifecycle_validation_state IS DISTINCT FROM NEW.lifecycle_validation_state
       OR OLD.lifecycle_validation_id IS DISTINCT FROM NEW.lifecycle_validation_id
       OR OLD.lifecycle_validation_fact_state IS DISTINCT FROM NEW.lifecycle_validation_fact_state
       OR OLD.actor_user_id IS DISTINCT FROM NEW.actor_user_id
       OR OLD.actor_session_id IS DISTINCT FROM NEW.actor_session_id
       OR OLD.request_id IS DISTINCT FROM NEW.request_id
       OR OLD.browser_secret_hash IS DISTINCT FROM NEW.browser_secret_hash
       OR OLD.created_at IS DISTINCT FROM NEW.created_at
       OR OLD.expires_at IS DISTINCT FROM NEW.expires_at
       OR (OLD.publication_command_id IS NOT NULL AND OLD.publication_command_id IS DISTINCT FROM NEW.publication_command_id) THEN
        RAISE EXCEPTION 'Nextcloud origin validation attempt authority is immutable' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE FUNCTION carlina.reject_nextcloud_origin_validation_attempt_delete()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'Nextcloud origin validation attempts are retained' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER nextcloud_origin_validation_attempts_reject_rewrite
    BEFORE UPDATE ON carlina.nextcloud_origin_validation_attempts
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_validation_attempt_rewrite();
CREATE TRIGGER nextcloud_origin_validation_attempts_reject_delete
    BEFORE DELETE ON carlina.nextcloud_origin_validation_attempts
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_nextcloud_origin_validation_attempt_delete();
CREATE TRIGGER nextcloud_origin_validation_attempts_reject_truncate
    BEFORE TRUNCATE ON carlina.nextcloud_origin_validation_attempts
    FOR EACH STATEMENT EXECUTE FUNCTION carlina.reject_nextcloud_origin_validation_attempt_delete();

COMMENT ON TABLE carlina.nextcloud_origin_validation_attempts IS
    'Temporary staged-origin Login Flow v2 attempt state; pending poll URL/token are encrypted together, while app-password cleanup remains separately encrypted and retryable.';
