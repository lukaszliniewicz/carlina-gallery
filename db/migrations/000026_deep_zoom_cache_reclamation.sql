-- Deep-zoom tiles are reconstructible cache artifacts, but cache reclamation
-- cannot be a best-effort row delete: an object-store delete is outside the
-- database transaction.  The parent row fences one request/job per pyramid;
-- child rows retain the catalog-owned object key and a bounded cursor while a
-- worker crosses that external boundary.
CREATE TABLE carlina.deep_zoom_evictions (
    eviction_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    pyramid_id uuid NOT NULL UNIQUE,
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs (job_id),
    state text NOT NULL DEFAULT 'queued',
    scan_after_tile_id uuid,
    scan_completed_at timestamptz,
    active_blob_id uuid,
    next_blob_id uuid,
    last_error_code text,
    last_error_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    CONSTRAINT deep_zoom_evictions_pyramid_fk
        FOREIGN KEY (pyramid_id, revision_id, asset_id, library_id)
        REFERENCES carlina.deep_zoom_pyramids (pyramid_id, revision_id, asset_id, library_id),
    CONSTRAINT deep_zoom_evictions_state_value CHECK (
        state IN ('queued', 'deleting', 'completed', 'failed')
    ),
    CONSTRAINT deep_zoom_evictions_error_code_format CHECK (
        last_error_code IS NULL
        OR last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT deep_zoom_evictions_completion_shape CHECK (
        (state = 'completed' AND completed_at IS NOT NULL)
        OR (state <> 'completed' AND completed_at IS NULL)
    )
);

CREATE TABLE carlina.deep_zoom_eviction_blobs (
    eviction_id uuid NOT NULL REFERENCES carlina.deep_zoom_evictions (eviction_id) ON DELETE CASCADE,
    blob_id uuid NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    backend_key text NOT NULL,
    object_key text NOT NULL,
    state text NOT NULL DEFAULT 'pending',
    detach_after_tile_id uuid,
    external_deleted_at timestamptz,
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (eviction_id, blob_id),
    CONSTRAINT deep_zoom_eviction_blobs_backend_key_format CHECK (
        backend_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT deep_zoom_eviction_blobs_object_key_format CHECK (
        length(object_key) BETWEEN 1 AND 1024
        AND object_key = btrim(object_key)
        AND object_key !~ '(^|/)[.]{1,2}(/|$)'
        AND object_key !~ '^/'
        AND position(E'\\' in object_key) = 0
    ),
    CONSTRAINT deep_zoom_eviction_blobs_state_value CHECK (
        state IN ('pending', 'deleting', 'deleted', 'shared', 'completed')
    ),
    CONSTRAINT deep_zoom_eviction_blobs_deleted_shape CHECK (
        (state = 'deleted' AND external_deleted_at IS NOT NULL)
        OR (state IN ('pending', 'deleting', 'shared') AND external_deleted_at IS NULL)
        OR state = 'completed'
    )
);

CREATE INDEX deep_zoom_evictions_asset_active
    ON carlina.deep_zoom_evictions (asset_id, state, created_at, eviction_id)
    WHERE state IN ('queued', 'deleting', 'failed');

CREATE INDEX deep_zoom_eviction_blobs_pending
    ON carlina.deep_zoom_eviction_blobs (eviction_id, state, blob_id);

CREATE INDEX deep_zoom_pyramids_asset_generation
    ON carlina.deep_zoom_pyramids (asset_id, revision_id, generation DESC, pyramid_id);

CREATE INDEX deep_zoom_tiles_pyramid_tile
    ON carlina.deep_zoom_tiles (pyramid_id, tile_id);

CREATE INDEX deep_zoom_tiles_pyramid_blob
    ON carlina.deep_zoom_tiles (pyramid_id, blob_id, tile_id)
    WHERE blob_id IS NOT NULL;

-- Reclamation's cross-pyramid reference witness starts from the retained
-- cache blob, while detachment above remains pyramid-local. Keep both access
-- paths bounded; neither is a substitute for the other.
CREATE INDEX deep_zoom_tiles_blob_pyramid
    ON carlina.deep_zoom_tiles (blob_id, pyramid_id, tile_id)
    WHERE blob_id IS NOT NULL;

CREATE INDEX source_materializations_cache_blob
    ON carlina.source_materializations (cache_blob_id)
    WHERE cache_blob_id IS NOT NULL;

CREATE INDEX asset_revisions_blob
    ON carlina.asset_revisions (blob_id);

CREATE INDEX derivatives_blob
    ON carlina.derivatives (blob_id)
    WHERE blob_id IS NOT NULL;

CREATE INDEX deep_zoom_pyramids_source_blob
    ON carlina.deep_zoom_pyramids (source_blob_id);

CREATE INDEX derivative_operations_source_blob
    ON carlina.derivative_operations (source_blob_id);

COMMENT ON TABLE carlina.deep_zoom_evictions IS
    'One fenced durable deep-zoom cache reclamation checkpoint per pyramid';

COMMENT ON TABLE carlina.deep_zoom_eviction_blobs IS
    'Bounded external-delete and tile-detachment ledger using retained blob object keys';
