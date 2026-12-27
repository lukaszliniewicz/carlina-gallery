CREATE TABLE carlina.source_scans (
    scan_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_grant_id uuid NOT NULL REFERENCES carlina.source_grants (source_grant_id) ON DELETE CASCADE,
    grant_revision bigint NOT NULL,
    state text NOT NULL DEFAULT 'running',
    pending_paths text[] NOT NULL,
    processed_paths text[] NOT NULL DEFAULT ARRAY[]::text[],
    directories_processed integer NOT NULL DEFAULT 0,
    objects_seen integer NOT NULL DEFAULT 0,
    ignored_seen integer NOT NULL DEFAULT 0,
    lease_token uuid,
    lease_expires_at timestamptz,
    started_by uuid NOT NULL REFERENCES carlina.users (user_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    failure_code text,
    CONSTRAINT source_scans_state_value CHECK (
        state IN ('running', 'completed', 'failed', 'cancelled')
    ),
    CONSTRAINT source_scans_grant_revision_positive CHECK (grant_revision > 0),
    CONSTRAINT source_scans_counters_nonnegative CHECK (
        directories_processed >= 0 AND objects_seen >= 0 AND ignored_seen >= 0
    ),
    CONSTRAINT source_scans_paths_bounded CHECK (
        cardinality(pending_paths) <= 100000
        AND cardinality(processed_paths) <= 100000
    ),
    CONSTRAINT source_scans_path_shape CHECK (
        array_position(pending_paths, NULL) IS NULL
        AND array_position(processed_paths, NULL) IS NULL
    ),
    CONSTRAINT source_scans_lease_shape CHECK (
        (lease_token IS NULL AND lease_expires_at IS NULL)
        OR (lease_token IS NOT NULL AND lease_expires_at IS NOT NULL AND state = 'running')
    ),
    CONSTRAINT source_scans_terminal_shape CHECK (
        (state = 'running' AND completed_at IS NULL AND failure_code IS NULL)
        OR (state = 'completed' AND completed_at IS NOT NULL AND failure_code IS NULL)
        OR (state = 'failed' AND completed_at IS NOT NULL AND failure_code IS NOT NULL)
        OR (state = 'cancelled' AND completed_at IS NOT NULL)
    ),
    CONSTRAINT source_scans_failure_code_format CHECK (
        failure_code IS NULL OR failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    )
);

CREATE UNIQUE INDEX source_scans_one_running_grant
    ON carlina.source_scans (source_grant_id)
    WHERE state = 'running';

CREATE INDEX source_scans_grant_created
    ON carlina.source_scans (source_grant_id, created_at DESC, scan_id);

CREATE TABLE carlina.source_objects (
    source_object_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_grant_id uuid NOT NULL REFERENCES carlina.source_grants (source_grant_id) ON DELETE CASCADE,
    connector_account_id uuid NOT NULL REFERENCES carlina.connector_accounts (connector_account_id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    external_id text NOT NULL,
    identity_kind text NOT NULL,
    path text NOT NULL,
    name text NOT NULL,
    is_collection boolean NOT NULL,
    media_type text,
    etag text,
    content_length bigint,
    modified_at timestamptz,
    permissions text,
    owner_id text,
    mount_type text,
    encrypted boolean,
    state text NOT NULL DEFAULT 'active',
    seen_scan_id uuid NOT NULL REFERENCES carlina.source_scans (scan_id),
    first_seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    missing_at timestamptz,
    CONSTRAINT source_objects_external_id_format CHECK (
        external_id = btrim(external_id) AND length(external_id) BETWEEN 1 AND 1024
    ),
    CONSTRAINT source_objects_identity_kind_value CHECK (
        identity_kind IN ('fileid', 'path')
    ),
    CONSTRAINT source_objects_path_format CHECK (
        path = btrim(path) AND length(path) BETWEEN 1 AND 4096 AND path LIKE '/%'
    ),
    CONSTRAINT source_objects_name_format CHECK (
        name = btrim(name) AND length(name) BETWEEN 1 AND 1024
    ),
    CONSTRAINT source_objects_media_type_format CHECK (
        media_type IS NULL OR (
            media_type = lower(media_type)
            AND media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
        )
    ),
    CONSTRAINT source_objects_etag_bounded CHECK (
        etag IS NULL OR length(etag) BETWEEN 1 AND 1024
    ),
    CONSTRAINT source_objects_content_length_shape CHECK (
        content_length IS NULL OR content_length >= 0
    ),
    CONSTRAINT source_objects_property_bounds CHECK (
        (permissions IS NULL OR length(permissions) BETWEEN 1 AND 256)
        AND (owner_id IS NULL OR length(owner_id) BETWEEN 1 AND 512)
        AND (mount_type IS NULL OR length(mount_type) BETWEEN 1 AND 128)
    ),
    CONSTRAINT source_objects_state_value CHECK (state IN ('active', 'missing')),
    CONSTRAINT source_objects_missing_shape CHECK (
        (state = 'active' AND missing_at IS NULL)
        OR (state = 'missing' AND missing_at IS NOT NULL)
    ),
    UNIQUE (source_grant_id, external_id),
    UNIQUE (source_object_id, library_id)
);

CREATE UNIQUE INDEX source_objects_active_path
    ON carlina.source_objects (source_grant_id, path)
    WHERE state = 'active';

CREATE INDEX source_objects_library_active
    ON carlina.source_objects (library_id, updated_at DESC, source_object_id)
    WHERE state = 'active' AND is_collection = false;

CREATE INDEX source_objects_connector_active
    ON carlina.source_objects (connector_account_id, state, source_object_id);

COMMENT ON TABLE carlina.source_scans IS
    'Bounded resumable directory worklists for one revision-pinned external source grant';
COMMENT ON TABLE carlina.source_objects IS
    'Reconciled Nextcloud DAV facts; discovery does not imply that original bytes were materialized or hashed';
