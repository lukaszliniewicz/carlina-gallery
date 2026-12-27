CREATE TABLE carlina.stores (
    store_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    backend_key text NOT NULL UNIQUE,
    kind text NOT NULL,
    state text NOT NULL DEFAULT 'active',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT stores_backend_key_format CHECK (
        backend_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT stores_kind_value CHECK (kind IN ('local', 's3')),
    CONSTRAINT stores_state_value CHECK (
        state IN ('active', 'read_only', 'offline', 'retired')
    )
);

CREATE TABLE carlina.libraries (
    library_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_key text NOT NULL UNIQUE,
    name text NOT NULL,
    original_store_id uuid NOT NULL REFERENCES carlina.stores (store_id),
    derivative_store_id uuid REFERENCES carlina.stores (store_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT libraries_key_format CHECK (
        library_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT libraries_name_format CHECK (
        name = btrim(name) AND length(name) BETWEEN 1 AND 200
    ),
    UNIQUE (library_id, original_store_id)
);

CREATE TABLE carlina.blobs (
    blob_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    store_id uuid NOT NULL REFERENCES carlina.stores (store_id),
    purpose text NOT NULL,
    object_key text NOT NULL,
    sha256 character(64) NOT NULL,
    byte_length bigint NOT NULL,
    media_type text NOT NULL,
    state text NOT NULL DEFAULT 'available',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    verified_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT blobs_purpose_value CHECK (
        purpose IN ('original', 'derivative', 'cache')
    ),
    CONSTRAINT blobs_object_key_format CHECK (
        length(object_key) BETWEEN 1 AND 1024
        AND object_key = btrim(object_key)
        AND object_key !~ '(^|/)[.]{1,2}(/|$)'
        AND object_key !~ '^/'
        AND position(E'\\' in object_key) = 0
    ),
    CONSTRAINT blobs_sha256_format CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT blobs_byte_length_nonnegative CHECK (byte_length >= 0),
    CONSTRAINT blobs_media_type_format CHECK (
        media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT blobs_state_value CHECK (
        state IN ('available', 'orphaned', 'deleting')
    ),
    UNIQUE (store_id, object_key),
    UNIQUE (library_id, store_id, purpose, sha256),
    UNIQUE (blob_id, library_id)
);

CREATE INDEX blobs_library_created
    ON carlina.blobs (library_id, created_at DESC, blob_id);

CREATE TABLE carlina.assets (
    asset_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    state text NOT NULL DEFAULT 'active',
    current_revision_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    trashed_at timestamptz,
    CONSTRAINT assets_state_value CHECK (state IN ('active', 'trashed')),
    CONSTRAINT assets_trash_shape CHECK (
        (state = 'active' AND trashed_at IS NULL)
        OR (state = 'trashed' AND trashed_at IS NOT NULL)
    ),
    UNIQUE (asset_id, library_id)
);

CREATE INDEX assets_library_timeline
    ON carlina.assets (library_id, created_at DESC, asset_id)
    WHERE state = 'active';

CREATE TABLE carlina.asset_revisions (
    revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    blob_id uuid NOT NULL,
    revision_number integer NOT NULL,
    source_filename text NOT NULL,
    media_type text NOT NULL,
    byte_length bigint NOT NULL,
    sha256 character(64) NOT NULL,
    state text NOT NULL DEFAULT 'pending_metadata',
    width integer,
    height integer,
    captured_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_revisions_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT asset_revisions_blob_library_fk
        FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT asset_revisions_number_positive CHECK (revision_number > 0),
    CONSTRAINT asset_revisions_filename_format CHECK (
        source_filename = btrim(source_filename)
        AND length(source_filename) BETWEEN 1 AND 1024
    ),
    CONSTRAINT asset_revisions_media_type_format CHECK (
        media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT asset_revisions_byte_length_nonnegative CHECK (byte_length >= 0),
    CONSTRAINT asset_revisions_sha256_format CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT asset_revisions_state_value CHECK (
        state IN ('pending_metadata', 'ready', 'failed')
    ),
    CONSTRAINT asset_revisions_dimensions_shape CHECK (
        (width IS NULL AND height IS NULL)
        OR (width > 0 AND height > 0)
    ),
    UNIQUE (asset_id, revision_number),
    UNIQUE (asset_id, revision_id),
    UNIQUE (revision_id, library_id)
);

ALTER TABLE carlina.assets
    ADD CONSTRAINT assets_current_revision_fk
    FOREIGN KEY (asset_id, current_revision_id)
    REFERENCES carlina.asset_revisions (asset_id, revision_id)
    DEFERRABLE INITIALLY DEFERRED;

CREATE INDEX asset_revisions_library_created
    ON carlina.asset_revisions (library_id, created_at DESC, revision_id);

CREATE TABLE carlina.managed_ingests (
    idempotency_key text NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    blob_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    job_id uuid NOT NULL REFERENCES carlina.jobs (job_id),
    source_filename text NOT NULL,
    media_type text NOT NULL,
    byte_length bigint NOT NULL,
    sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (library_id, idempotency_key),
    CONSTRAINT managed_ingests_blob_library_fk
        FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT managed_ingests_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT managed_ingests_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT managed_ingests_key_format CHECK (
        idempotency_key = btrim(idempotency_key)
        AND length(idempotency_key) BETWEEN 1 AND 512
    ),
    CONSTRAINT managed_ingests_filename_format CHECK (
        source_filename = btrim(source_filename)
        AND length(source_filename) BETWEEN 1 AND 1024
    ),
    CONSTRAINT managed_ingests_media_type_format CHECK (
        media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT managed_ingests_byte_length_nonnegative CHECK (byte_length >= 0),
    CONSTRAINT managed_ingests_sha256_format CHECK (sha256 ~ '^[0-9a-f]{64}$')
);

CREATE INDEX managed_ingests_library_created
    ON carlina.managed_ingests (library_id, created_at DESC, idempotency_key);

COMMENT ON TABLE carlina.stores IS
    'Configured managed-blob backends identified by non-secret backend keys';
COMMENT ON TABLE carlina.libraries IS
    'Catalog and future authorization boundary with separate original and derivative stores';
COMMENT ON TABLE carlina.blobs IS
    'Opaque immutable object locators and verified content facts';
COMMENT ON TABLE carlina.assets IS
    'Logical user-visible media with a reversible catalog lifecycle';
COMMENT ON TABLE carlina.asset_revisions IS
    'Exact immutable source byte sequences and metadata-processing state';
COMMENT ON TABLE carlina.managed_ingests IS
    'Externally supplied idempotency keys bound to committed managed-original effects';
