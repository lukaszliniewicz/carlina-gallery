-- Deep zoom is deliberately independent from ordinary derivatives.  A
-- pyramid represents one inspected current revision under the fixed IIIF 3
-- JPEG rendering contract; its coordinate rows are created before native
-- work begins so recovery can render only unfinished tiles.
CREATE TABLE carlina.deep_zoom_pyramids (
    pyramid_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    source_blob_id uuid NOT NULL,
    source_sha256 character(64) NOT NULL,
    representation_contract text NOT NULL,
    render_contract text NOT NULL,
    tile_size integer NOT NULL,
    tile_overlap integer NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    maximum_scale_factor integer NOT NULL,
    tile_count integer NOT NULL,
    memory_mib integer NOT NULL,
    generation integer NOT NULL,
    job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs (job_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT deep_zoom_pyramids_revision_asset_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT deep_zoom_pyramids_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT deep_zoom_pyramids_source_blob_library_fk
        FOREIGN KEY (source_blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT deep_zoom_pyramids_source_digest_format CHECK (
        source_sha256 ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT deep_zoom_pyramids_representation_contract CHECK (
        representation_contract = 'iiif3-jpeg-v1'
    ),
    CONSTRAINT deep_zoom_pyramids_render_contract CHECK (
        render_contract = 'libvips-v1'
    ),
    CONSTRAINT deep_zoom_pyramids_tile_geometry CHECK (
        tile_size = 512 AND tile_overlap = 0
    ),
    CONSTRAINT deep_zoom_pyramids_dimensions_positive CHECK (
        width > 0 AND height > 0
    ),
    CONSTRAINT deep_zoom_pyramids_scale_factor_power_of_two CHECK (
        maximum_scale_factor > 0
        AND (maximum_scale_factor & (maximum_scale_factor - 1)) = 0
    ),
    CONSTRAINT deep_zoom_pyramids_tile_count_bounds CHECK (
        tile_count BETWEEN 1 AND 4096
    ),
    CONSTRAINT deep_zoom_pyramids_memory_positive CHECK (memory_mib > 0),
    CONSTRAINT deep_zoom_pyramids_generation_positive CHECK (generation > 0),
    UNIQUE (pyramid_id, revision_id, asset_id, library_id),
    UNIQUE (revision_id, representation_contract, render_contract, generation)
);

CREATE TABLE carlina.deep_zoom_tiles (
    tile_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    pyramid_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    scale_factor integer NOT NULL,
    tile_x integer NOT NULL,
    tile_y integer NOT NULL,
    region_x integer NOT NULL,
    region_y integer NOT NULL,
    region_width integer NOT NULL,
    region_height integer NOT NULL,
    output_width integer NOT NULL,
    output_height integer NOT NULL,
    object_key text NOT NULL,
    blob_id uuid,
    published_at timestamptz,
    CONSTRAINT deep_zoom_tiles_pyramid_fk
        FOREIGN KEY (pyramid_id, revision_id, asset_id, library_id)
        REFERENCES carlina.deep_zoom_pyramids (pyramid_id, revision_id, asset_id, library_id)
        ON DELETE CASCADE,
    CONSTRAINT deep_zoom_tiles_blob_library_fk
        FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT deep_zoom_tiles_scale_factor_power_of_two CHECK (
        scale_factor > 0 AND (scale_factor & (scale_factor - 1)) = 0
    ),
    CONSTRAINT deep_zoom_tiles_coordinates_nonnegative CHECK (
        tile_x >= 0 AND tile_y >= 0 AND region_x >= 0 AND region_y >= 0
    ),
    CONSTRAINT deep_zoom_tiles_dimensions_positive CHECK (
        region_width > 0 AND region_height > 0
        AND output_width > 0 AND output_height > 0
    ),
    CONSTRAINT deep_zoom_tiles_publication_shape CHECK (
        (blob_id IS NULL AND published_at IS NULL)
        OR (blob_id IS NOT NULL AND published_at IS NOT NULL)
    ),
    UNIQUE (pyramid_id, scale_factor, tile_x, tile_y)
);

CREATE INDEX deep_zoom_pyramids_revision_created
    ON carlina.deep_zoom_pyramids (revision_id, created_at DESC, pyramid_id);

CREATE INDEX deep_zoom_tiles_unpublished
    ON carlina.deep_zoom_tiles (pyramid_id, scale_factor, tile_y, tile_x)
    WHERE blob_id IS NULL;

COMMENT ON TABLE carlina.deep_zoom_pyramids IS
    'One job-backed fixed IIIF Image API 3 Level 0 JPEG pyramid per ready revision generation';

COMMENT ON TABLE carlina.deep_zoom_tiles IS
    'Precreated exact Level 0 tile coordinates; a row is ready only when its immutable cache blob is attached';
