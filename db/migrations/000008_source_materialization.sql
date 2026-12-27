ALTER TABLE carlina.source_grants
    ADD CONSTRAINT source_grants_object_identity_unique
    UNIQUE (source_grant_id, connector_account_id, library_id);

ALTER TABLE carlina.source_objects
    ADD CONSTRAINT source_objects_materialization_identity_unique
    UNIQUE (source_object_id, source_grant_id, connector_account_id, library_id),
    ADD CONSTRAINT source_objects_grant_identity_fk
    FOREIGN KEY (source_grant_id, connector_account_id, library_id)
    REFERENCES carlina.source_grants (
        source_grant_id, connector_account_id, library_id
    ) ON DELETE CASCADE;

CREATE TABLE carlina.source_assets (
    source_object_id uuid PRIMARY KEY,
    source_grant_id uuid NOT NULL,
    connector_account_id uuid NOT NULL,
    library_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_assets_source_identity_fk
        FOREIGN KEY (source_object_id, source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_objects (
            source_object_id, source_grant_id, connector_account_id, library_id
        ) ON DELETE CASCADE,
    CONSTRAINT source_assets_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id) ON DELETE CASCADE,
    UNIQUE (asset_id),
    UNIQUE (source_object_id, asset_id, library_id)
);

CREATE TABLE carlina.source_materializations (
    materialization_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_object_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    requested_by uuid NOT NULL REFERENCES carlina.users (user_id),
    materialization_job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs (job_id),
    request_revision bigint NOT NULL DEFAULT 1,
    source_etag text NOT NULL,
    source_byte_length bigint NOT NULL,
    source_media_type text NOT NULL,
    state text NOT NULL DEFAULT 'requested',
    cache_blob_id uuid,
    revision_id uuid,
    inspection_job_id uuid REFERENCES carlina.jobs (job_id),
    failure_code text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    CONSTRAINT source_materializations_source_asset_fk
        FOREIGN KEY (source_object_id, asset_id, library_id)
        REFERENCES carlina.source_assets (source_object_id, asset_id, library_id)
        ON DELETE CASCADE,
    CONSTRAINT source_materializations_cache_blob_fk
        FOREIGN KEY (cache_blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT source_materializations_revision_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT source_materializations_asset_revision_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT source_materializations_source_etag_bounded CHECK (
        length(source_etag) BETWEEN 2 AND 1024
    ),
    CONSTRAINT source_materializations_request_revision_positive CHECK (
        request_revision > 0
    ),
    CONSTRAINT source_materializations_source_bytes_positive CHECK (
        source_byte_length > 0
    ),
    CONSTRAINT source_materializations_source_media_type_format CHECK (
        source_media_type = lower(source_media_type)
        AND source_media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT source_materializations_state_value CHECK (
        state IN ('requested', 'cached', 'failed')
    ),
    CONSTRAINT source_materializations_failure_code_format CHECK (
        failure_code IS NULL OR failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT source_materializations_state_shape CHECK (
        (
            state = 'requested'
            AND cache_blob_id IS NULL
            AND revision_id IS NULL
            AND inspection_job_id IS NULL
            AND failure_code IS NULL
            AND completed_at IS NULL
        )
        OR (
            state = 'cached'
            AND cache_blob_id IS NOT NULL
            AND revision_id IS NOT NULL
            AND inspection_job_id IS NOT NULL
            AND failure_code IS NULL
            AND completed_at IS NOT NULL
        )
        OR (
            state = 'failed'
            AND cache_blob_id IS NULL
            AND revision_id IS NULL
            AND inspection_job_id IS NULL
            AND failure_code IS NOT NULL
            AND completed_at IS NOT NULL
        )
    ),
    UNIQUE (source_object_id, source_etag, source_byte_length, source_media_type)
);

CREATE INDEX source_materializations_object_created
    ON carlina.source_materializations (source_object_id, created_at DESC, materialization_id);

CREATE INDEX source_materializations_state_updated
    ON carlina.source_materializations (state, updated_at, materialization_id);

COMMENT ON TABLE carlina.source_assets IS
    'Stable catalog asset identities whose release remains gated by one live external source object';
COMMENT ON TABLE carlina.source_materializations IS
    'Idempotent ETag/length-pinned source versions cached into immutable catalog revisions';
