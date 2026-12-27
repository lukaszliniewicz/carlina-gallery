CREATE TABLE carlina.nextcloud_credential_cleanups (
    cleanup_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    server_url text NOT NULL,
    login_name text NOT NULL,
    secret_hash character(64) NOT NULL UNIQUE,
    reason text NOT NULL,
    key_id text NOT NULL,
    nonce bytea,
    ciphertext bytea,
    state text NOT NULL DEFAULT 'pending',
    attempt_count integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_attempt_at timestamptz,
    completed_at timestamptz,
    last_error_code text,
    CONSTRAINT nextcloud_credential_cleanups_server_format CHECK (
        server_url = btrim(server_url) AND length(server_url) BETWEEN 8 AND 2048
    ),
    CONSTRAINT nextcloud_credential_cleanups_login_format CHECK (
        login_name = btrim(login_name) AND length(login_name) BETWEEN 1 AND 512
    ),
    CONSTRAINT nextcloud_credential_cleanups_hash_format CHECK (
        secret_hash ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT nextcloud_credential_cleanups_reason_format CHECK (
        reason ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT nextcloud_credential_cleanups_key_id_format CHECK (
        key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT nextcloud_credential_cleanups_nonce_size CHECK (
        nonce IS NULL OR octet_length(nonce) BETWEEN 12 AND 32
    ),
    CONSTRAINT nextcloud_credential_cleanups_ciphertext_size CHECK (
        ciphertext IS NULL OR octet_length(ciphertext) BETWEEN 17 AND 16384
    ),
    CONSTRAINT nextcloud_credential_cleanups_state_value CHECK (
        state IN ('pending', 'deleted')
    ),
    CONSTRAINT nextcloud_credential_cleanups_attempt_bounds CHECK (
        attempt_count BETWEEN 0 AND 1000000
    ),
    CONSTRAINT nextcloud_credential_cleanups_error_format CHECK (
        last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT nextcloud_credential_cleanups_state_shape CHECK (
        (
            state = 'pending'
            AND nonce IS NOT NULL
            AND ciphertext IS NOT NULL
            AND completed_at IS NULL
        )
        OR (
            state = 'deleted'
            AND nonce IS NULL
            AND ciphertext IS NULL
            AND completed_at IS NOT NULL
        )
    )
);

CREATE INDEX nextcloud_credential_cleanups_pending_attempt
    ON carlina.nextcloud_credential_cleanups (next_attempt_at, cleanup_id)
    WHERE state = 'pending';

COMMENT ON TABLE carlina.nextcloud_credential_cleanups IS
    'Encrypted retry queue for one-time Nextcloud app passwords that could not be persisted or immediately deleted';
