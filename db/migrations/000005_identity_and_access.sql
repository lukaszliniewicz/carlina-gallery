ALTER TABLE carlina.stores
    DROP CONSTRAINT stores_kind_value,
    ADD CONSTRAINT stores_kind_value CHECK (kind IN ('local', 's3', 'nextcloud'));

CREATE TABLE carlina.users (
    user_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    username text,
    display_name text NOT NULL,
    email text,
    state text NOT NULL DEFAULT 'active',
    system_role text NOT NULL DEFAULT 'user',
    auth_revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    disabled_at timestamptz,
    CONSTRAINT users_username_format CHECK (
        username IS NULL OR (
            username = lower(btrim(username))
            AND username ~ '^[a-z0-9][a-z0-9._-]{2,63}$'
        )
    ),
    CONSTRAINT users_display_name_format CHECK (
        display_name = btrim(display_name)
        AND length(display_name) BETWEEN 1 AND 200
    ),
    CONSTRAINT users_email_format CHECK (
        email IS NULL OR (
            email = lower(btrim(email))
            AND length(email) BETWEEN 3 AND 320
            AND email LIKE '%_@_%._%'
        )
    ),
    CONSTRAINT users_state_value CHECK (state IN ('active', 'disabled')),
    CONSTRAINT users_system_role_value CHECK (system_role IN ('user', 'admin')),
    CONSTRAINT users_auth_revision_positive CHECK (auth_revision > 0),
    CONSTRAINT users_disabled_shape CHECK (
        (state = 'active' AND disabled_at IS NULL)
        OR (state = 'disabled' AND disabled_at IS NOT NULL)
    )
);

CREATE UNIQUE INDEX users_username_unique
    ON carlina.users (username)
    WHERE username IS NOT NULL;

CREATE INDEX users_state_created
    ON carlina.users (state, created_at, user_id);

CREATE TABLE carlina.local_credentials (
    user_id uuid PRIMARY KEY REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    password_hash text NOT NULL,
    failed_attempts smallint NOT NULL DEFAULT 0,
    locked_until timestamptz,
    password_changed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT local_credentials_hash_format CHECK (
        password_hash LIKE '$argon2id$%'
        AND length(password_hash) BETWEEN 40 AND 512
    ),
    CONSTRAINT local_credentials_attempt_bounds CHECK (
        failed_attempts BETWEEN 0 AND 100
    )
);

CREATE TABLE carlina.external_identities (
    identity_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    provider text NOT NULL,
    issuer text NOT NULL,
    subject text NOT NULL,
    display_name text,
    email text,
    claims jsonb NOT NULL DEFAULT '{}'::jsonb,
    state text NOT NULL DEFAULT 'linked',
    linked_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_authenticated_at timestamptz,
    revoked_at timestamptz,
    CONSTRAINT external_identities_provider_format CHECK (
        provider ~ '^[a-z][a-z0-9._-]{0,63}$'
    ),
    CONSTRAINT external_identities_issuer_format CHECK (
        issuer = btrim(issuer) AND length(issuer) BETWEEN 8 AND 2048
    ),
    CONSTRAINT external_identities_subject_format CHECK (
        subject = btrim(subject) AND length(subject) BETWEEN 1 AND 512
    ),
    CONSTRAINT external_identities_display_name_format CHECK (
        display_name IS NULL OR (
            display_name = btrim(display_name)
            AND length(display_name) BETWEEN 1 AND 200
        )
    ),
    CONSTRAINT external_identities_email_format CHECK (
        email IS NULL OR (
            email = lower(btrim(email))
            AND length(email) BETWEEN 3 AND 320
        )
    ),
    CONSTRAINT external_identities_claims_object CHECK (
        jsonb_typeof(claims) = 'object'
        AND octet_length(claims::text) <= 16384
    ),
    CONSTRAINT external_identities_state_value CHECK (
        state IN ('linked', 'revoked')
    ),
    CONSTRAINT external_identities_revocation_shape CHECK (
        (state = 'linked' AND revoked_at IS NULL)
        OR (state = 'revoked' AND revoked_at IS NOT NULL)
    ),
    UNIQUE (provider, issuer, subject),
    UNIQUE (identity_id, user_id)
);

CREATE INDEX external_identities_user_state
    ON carlina.external_identities (user_id, state, identity_id);

CREATE TABLE carlina.sessions (
    session_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    token_hash character(64) NOT NULL UNIQUE,
    csrf_hash character(64) NOT NULL,
    auth_revision bigint NOT NULL,
    client_label text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    rotated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    idle_expires_at timestamptz NOT NULL,
    absolute_expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    revocation_reason text,
    CONSTRAINT sessions_token_hash_format CHECK (
        token_hash ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT sessions_csrf_hash_format CHECK (
        csrf_hash ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT sessions_auth_revision_positive CHECK (auth_revision > 0),
    CONSTRAINT sessions_client_label_format CHECK (
        client_label IS NULL OR (
            client_label = btrim(client_label)
            AND length(client_label) BETWEEN 1 AND 200
        )
    ),
    CONSTRAINT sessions_expiry_shape CHECK (
        idle_expires_at > created_at
        AND absolute_expires_at >= idle_expires_at
        AND last_seen_at >= created_at
        AND rotated_at >= created_at
    ),
    CONSTRAINT sessions_revocation_shape CHECK (
        (revoked_at IS NULL AND revocation_reason IS NULL)
        OR (
            revoked_at IS NOT NULL
            AND revocation_reason IS NOT NULL
            AND revocation_reason ~ '^[a-z][a-z0-9._-]{0,99}$'
        )
    ),
    UNIQUE (session_id, user_id)
);

CREATE INDEX sessions_active_user_expiry
    ON carlina.sessions (user_id, idle_expires_at, absolute_expires_at)
    WHERE revoked_at IS NULL;

CREATE TABLE carlina.invitations (
    invitation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash character(64) NOT NULL UNIQUE,
    email text,
    username text,
    system_role text NOT NULL DEFAULT 'user',
    state text NOT NULL DEFAULT 'pending',
    created_by uuid NOT NULL REFERENCES carlina.users (user_id),
    accepted_by uuid REFERENCES carlina.users (user_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    accepted_at timestamptz,
    revoked_at timestamptz,
    CONSTRAINT invitations_token_hash_format CHECK (
        token_hash ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT invitations_email_format CHECK (
        email IS NULL OR (
            email = lower(btrim(email))
            AND length(email) BETWEEN 3 AND 320
        )
    ),
    CONSTRAINT invitations_username_format CHECK (
        username IS NULL OR (
            username = lower(btrim(username))
            AND username ~ '^[a-z0-9][a-z0-9._-]{2,63}$'
        )
    ),
    CONSTRAINT invitations_recipient_present CHECK (
        email IS NOT NULL OR username IS NOT NULL
    ),
    CONSTRAINT invitations_system_role_value CHECK (
        system_role IN ('user', 'admin')
    ),
    CONSTRAINT invitations_state_value CHECK (
        state IN ('pending', 'accepted', 'revoked', 'expired')
    ),
    CONSTRAINT invitations_expiry_shape CHECK (expires_at > created_at),
    CONSTRAINT invitations_state_shape CHECK (
        (state = 'pending' AND accepted_by IS NULL AND accepted_at IS NULL AND revoked_at IS NULL)
        OR (state = 'accepted' AND accepted_by IS NOT NULL AND accepted_at IS NOT NULL AND revoked_at IS NULL)
        OR (state = 'revoked' AND accepted_by IS NULL AND accepted_at IS NULL AND revoked_at IS NOT NULL)
        OR (state = 'expired' AND accepted_by IS NULL AND accepted_at IS NULL)
    )
);

CREATE INDEX invitations_pending_expiry
    ON carlina.invitations (expires_at, invitation_id)
    WHERE state = 'pending';

CREATE TABLE carlina.invitation_memberships (
    invitation_id uuid NOT NULL REFERENCES carlina.invitations (invitation_id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    role text NOT NULL,
    PRIMARY KEY (invitation_id, library_id),
    CONSTRAINT invitation_memberships_role_value CHECK (
        role IN ('owner', 'manager', 'contributor', 'viewer')
    )
);

CREATE TABLE carlina.library_memberships (
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    role text NOT NULL,
    state text NOT NULL DEFAULT 'active',
    location_precision text NOT NULL DEFAULT 'exact',
    membership_revision bigint NOT NULL DEFAULT 1,
    created_by uuid REFERENCES carlina.users (user_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    revoked_at timestamptz,
    PRIMARY KEY (library_id, user_id),
    CONSTRAINT library_memberships_role_value CHECK (
        role IN ('owner', 'manager', 'contributor', 'viewer')
    ),
    CONSTRAINT library_memberships_state_value CHECK (
        state IN ('active', 'revoked')
    ),
    CONSTRAINT library_memberships_precision_value CHECK (
        location_precision IN ('exact', 'coarse', 'hidden')
    ),
    CONSTRAINT library_memberships_revision_positive CHECK (
        membership_revision > 0
    ),
    CONSTRAINT library_memberships_revocation_shape CHECK (
        (state = 'active' AND revoked_at IS NULL)
        OR (state = 'revoked' AND revoked_at IS NOT NULL)
    )
);

CREATE INDEX library_memberships_user_state
    ON carlina.library_memberships (user_id, state, library_id);

CREATE TABLE carlina.connector_accounts (
    connector_account_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    external_identity_id uuid,
    provider text NOT NULL,
    server_url text NOT NULL,
    external_subject text NOT NULL,
    login_name text NOT NULL,
    display_name text,
    capabilities jsonb NOT NULL DEFAULT '{}'::jsonb,
    state text NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    verified_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    revoked_at timestamptz,
    CONSTRAINT connector_accounts_provider_format CHECK (
        provider ~ '^[a-z][a-z0-9._-]{0,63}$'
    ),
    CONSTRAINT connector_accounts_server_url_format CHECK (
        server_url = btrim(server_url)
        AND length(server_url) BETWEEN 8 AND 2048
    ),
    CONSTRAINT connector_accounts_subject_format CHECK (
        external_subject = btrim(external_subject)
        AND length(external_subject) BETWEEN 1 AND 512
    ),
    CONSTRAINT connector_accounts_login_name_format CHECK (
        login_name = btrim(login_name)
        AND length(login_name) BETWEEN 1 AND 512
    ),
    CONSTRAINT connector_accounts_display_name_format CHECK (
        display_name IS NULL OR (
            display_name = btrim(display_name)
            AND length(display_name) BETWEEN 1 AND 200
        )
    ),
    CONSTRAINT connector_accounts_capabilities_object CHECK (
        jsonb_typeof(capabilities) = 'object'
        AND octet_length(capabilities::text) <= 65536
    ),
    CONSTRAINT connector_accounts_state_value CHECK (
        state IN ('active', 'reauthorization_required', 'revoked')
    ),
    CONSTRAINT connector_accounts_revocation_shape CHECK (
        (state <> 'revoked' AND revoked_at IS NULL)
        OR (state = 'revoked' AND revoked_at IS NOT NULL)
    ),
    CONSTRAINT connector_accounts_external_identity_owner FOREIGN KEY (external_identity_id, user_id)
        REFERENCES carlina.external_identities (identity_id, user_id),
    UNIQUE (provider, server_url, external_subject),
    UNIQUE (connector_account_id, user_id)
);

CREATE INDEX connector_accounts_user_state
    ON carlina.connector_accounts (user_id, state, connector_account_id);

CREATE TABLE carlina.connector_credentials (
    credential_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    connector_account_id uuid NOT NULL REFERENCES carlina.connector_accounts (connector_account_id) ON DELETE CASCADE,
    secret_kind text NOT NULL,
    key_id text NOT NULL,
    nonce bytea NOT NULL,
    ciphertext bytea NOT NULL,
    state text NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_used_at timestamptz,
    revoked_at timestamptz,
    CONSTRAINT connector_credentials_secret_kind_value CHECK (
        secret_kind IN ('app_password', 'refresh_token')
    ),
    CONSTRAINT connector_credentials_key_id_format CHECK (
        key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT connector_credentials_nonce_size CHECK (
        octet_length(nonce) BETWEEN 12 AND 32
    ),
    CONSTRAINT connector_credentials_ciphertext_size CHECK (
        octet_length(ciphertext) BETWEEN 17 AND 16384
    ),
    CONSTRAINT connector_credentials_state_value CHECK (
        state IN ('active', 'superseded', 'revoked')
    ),
    CONSTRAINT connector_credentials_revocation_shape CHECK (
        (state = 'active' AND revoked_at IS NULL)
        OR (state <> 'active' AND revoked_at IS NOT NULL)
    )
);

CREATE UNIQUE INDEX connector_credentials_one_active_kind
    ON carlina.connector_credentials (connector_account_id, secret_kind)
    WHERE state = 'active';

CREATE TABLE carlina.source_grants (
    source_grant_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    connector_account_id uuid NOT NULL REFERENCES carlina.connector_accounts (connector_account_id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    root_path text NOT NULL,
    state text NOT NULL DEFAULT 'active',
    grant_revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    revoked_at timestamptz,
    CONSTRAINT source_grants_root_path_format CHECK (
        root_path = btrim(root_path)
        AND length(root_path) BETWEEN 1 AND 2048
        AND root_path LIKE '/%'
    ),
    CONSTRAINT source_grants_state_value CHECK (
        state IN ('active', 'revoked')
    ),
    CONSTRAINT source_grants_revision_positive CHECK (grant_revision > 0),
    CONSTRAINT source_grants_revocation_shape CHECK (
        (state = 'active' AND revoked_at IS NULL)
        OR (state = 'revoked' AND revoked_at IS NOT NULL)
    ),
    UNIQUE (connector_account_id, library_id, root_path)
);

CREATE INDEX source_grants_library_state
    ON carlina.source_grants (library_id, state, connector_account_id);

CREATE TABLE carlina.map_filter_tokens (
    map_filter_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash character(64) NOT NULL UNIQUE,
    user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE CASCADE,
    session_id uuid NOT NULL,
    filter_document jsonb NOT NULL DEFAULT '{}'::jsonb,
    filter_digest character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT map_filter_tokens_token_hash_format CHECK (
        token_hash ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT map_filter_tokens_filter_object CHECK (
        jsonb_typeof(filter_document) = 'object'
        AND octet_length(filter_document::text) <= 65536
    ),
    CONSTRAINT map_filter_tokens_filter_digest_format CHECK (
        filter_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT map_filter_tokens_expiry_shape CHECK (expires_at > created_at),
    CONSTRAINT map_filter_tokens_session_owner FOREIGN KEY (session_id, user_id)
        REFERENCES carlina.sessions (session_id, user_id) ON DELETE CASCADE
);

CREATE INDEX map_filter_tokens_active_expiry
    ON carlina.map_filter_tokens (expires_at, map_filter_id)
    WHERE revoked_at IS NULL;

CREATE TABLE carlina.nextcloud_login_flows (
    flow_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    browser_secret_hash character(64) NOT NULL,
    expected_server_url text NOT NULL,
    login_url text NOT NULL,
    poll_url text NOT NULL,
    key_id text NOT NULL,
    nonce bytea NOT NULL,
    poll_token_ciphertext bytea,
    initiated_by_session uuid REFERENCES carlina.sessions (session_id) ON DELETE SET NULL,
    state text NOT NULL DEFAULT 'pending',
    attempt_count smallint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL,
    completed_at timestamptz,
    failure_code text,
    CONSTRAINT nextcloud_login_flows_secret_hash_format CHECK (
        browser_secret_hash ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT nextcloud_login_flows_expected_server_format CHECK (
        expected_server_url = btrim(expected_server_url)
        AND length(expected_server_url) BETWEEN 8 AND 2048
    ),
    CONSTRAINT nextcloud_login_flows_login_url_format CHECK (
        login_url = btrim(login_url) AND length(login_url) BETWEEN 8 AND 4096
    ),
    CONSTRAINT nextcloud_login_flows_poll_url_format CHECK (
        poll_url = btrim(poll_url) AND length(poll_url) BETWEEN 8 AND 4096
    ),
    CONSTRAINT nextcloud_login_flows_key_id_format CHECK (
        key_id ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT nextcloud_login_flows_nonce_size CHECK (
        octet_length(nonce) BETWEEN 12 AND 32
    ),
    CONSTRAINT nextcloud_login_flows_ciphertext_size CHECK (
        poll_token_ciphertext IS NULL
        OR octet_length(poll_token_ciphertext) BETWEEN 17 AND 16384
    ),
    CONSTRAINT nextcloud_login_flows_state_value CHECK (
        state IN ('pending', 'completed', 'expired', 'failed', 'cancelled')
    ),
    CONSTRAINT nextcloud_login_flows_attempt_bounds CHECK (
        attempt_count BETWEEN 0 AND 500
    ),
    CONSTRAINT nextcloud_login_flows_expiry_shape CHECK (expires_at > created_at),
    CONSTRAINT nextcloud_login_flows_terminal_shape CHECK (
        (state = 'pending' AND completed_at IS NULL AND failure_code IS NULL AND poll_token_ciphertext IS NOT NULL)
        OR (state = 'completed' AND completed_at IS NOT NULL AND failure_code IS NULL AND poll_token_ciphertext IS NULL)
        OR (state IN ('expired', 'cancelled') AND completed_at IS NOT NULL AND poll_token_ciphertext IS NULL)
        OR (
            state = 'failed'
            AND completed_at IS NOT NULL
            AND failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'
            AND poll_token_ciphertext IS NULL
        )
    )
);

CREATE INDEX nextcloud_login_flows_pending_expiry
    ON carlina.nextcloud_login_flows (expires_at, flow_id)
    WHERE state = 'pending';

CREATE TABLE carlina.audit_events (
    event_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    actor_user_id uuid REFERENCES carlina.users (user_id) ON DELETE SET NULL,
    actor_session_id uuid REFERENCES carlina.sessions (session_id) ON DELETE SET NULL,
    library_id uuid REFERENCES carlina.libraries (library_id) ON DELETE SET NULL,
    event_type text NOT NULL,
    subject_type text NOT NULL,
    subject_id text NOT NULL,
    outcome text NOT NULL DEFAULT 'success',
    request_id text,
    details jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT audit_events_event_type_format CHECK (
        event_type ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT audit_events_subject_type_format CHECK (
        subject_type ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT audit_events_subject_id_format CHECK (
        subject_id = btrim(subject_id) AND length(subject_id) BETWEEN 1 AND 512
    ),
    CONSTRAINT audit_events_outcome_value CHECK (
        outcome IN ('success', 'denied', 'failure')
    ),
    CONSTRAINT audit_events_request_id_format CHECK (
        request_id IS NULL OR (
            request_id = btrim(request_id)
            AND length(request_id) BETWEEN 1 AND 128
        )
    ),
    CONSTRAINT audit_events_details_object CHECK (
        jsonb_typeof(details) = 'object'
        AND octet_length(details::text) <= 65536
    )
);

CREATE INDEX audit_events_actor_created
    ON carlina.audit_events (actor_user_id, created_at DESC, event_id DESC);

CREATE INDEX audit_events_library_created
    ON carlina.audit_events (library_id, created_at DESC, event_id DESC)
    WHERE library_id IS NOT NULL;

COMMENT ON TABLE carlina.users IS
    'Stable provider-neutral Carlina principals and global lifecycle state';
COMMENT ON TABLE carlina.external_identities IS
    'Verified sign-in identities; browser identity is separate from source credentials';
COMMENT ON TABLE carlina.sessions IS
    'Hashed, revocable browser sessions bound to a user authorization revision';
COMMENT ON TABLE carlina.library_memberships IS
    'Role and location-release authorization for one user in one library';
COMMENT ON TABLE carlina.connector_accounts IS
    'Per-user external source principals such as a canonical Nextcloud user';
COMMENT ON TABLE carlina.connector_credentials IS
    'Envelope-encrypted revocable source credentials; plaintext never enters the database';
COMMENT ON TABLE carlina.nextcloud_login_flows IS
    'Durable encrypted Nextcloud Login Flow v2 transactions with browser-bound polling';
COMMENT ON TABLE carlina.audit_events IS
    'Security-relevant identity, authorization, connector, and mutation facts';
