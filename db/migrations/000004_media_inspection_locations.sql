ALTER TABLE carlina.asset_revisions
    ADD COLUMN source_width integer,
    ADD COLUMN source_height integer,
    ADD COLUMN orientation smallint,
    ADD COLUMN captured_local timestamp without time zone,
    ADD COLUMN captured_offset_minutes smallint,
    ADD COLUMN inspection_version text,
    ADD COLUMN inspection_error_code text,
    ADD COLUMN inspection_warnings text[] NOT NULL DEFAULT '{}'::text[],
    ADD COLUMN inspected_at timestamptz,
    ADD COLUMN inspection_job_id uuid REFERENCES carlina.jobs (job_id);

UPDATE carlina.asset_revisions AS revision
SET inspection_job_id = ingest.job_id
FROM carlina.managed_ingests AS ingest
WHERE ingest.revision_id = revision.revision_id;

-- Migration 3 exposed no public revision-insert API, but make the forward
-- migration total for operator-created rows as well. The synthesized job has a
-- terminal state when the legacy revision was already terminal.
INSERT INTO carlina.jobs (
    queue, kind, payload, state, priority, idempotency_key,
    max_attempts, result, last_error_code, finished_at
)
SELECT
    'media',
    'media.inspect',
    jsonb_build_object('revision_id', revision.revision_id::text),
    CASE revision.state
        WHEN 'ready' THEN 'succeeded'
        WHEN 'failed' THEN 'dead'
        ELSE 'queued'
    END,
    10,
    'migration4.inspect:' || revision.revision_id::text,
    5,
    CASE WHEN revision.state = 'ready' THEN '{}'::jsonb ELSE NULL END,
    CASE WHEN revision.state = 'failed' THEN 'media.legacy_failure' ELSE NULL END,
    CASE WHEN revision.state IN ('ready', 'failed') THEN clock_timestamp() ELSE NULL END
FROM carlina.asset_revisions AS revision
WHERE revision.inspection_job_id IS NULL
ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING;

UPDATE carlina.asset_revisions AS revision
SET inspection_job_id = job.job_id
FROM carlina.jobs AS job
WHERE revision.inspection_job_id IS NULL
  AND job.idempotency_key = 'migration4.inspect:' || revision.revision_id::text;

UPDATE carlina.asset_revisions
SET source_width = width,
    source_height = height,
    orientation = 1,
    inspection_version = 'legacy-v0',
    inspected_at = created_at
WHERE state = 'ready' AND width IS NOT NULL AND height IS NOT NULL;

UPDATE carlina.asset_revisions
SET state = 'failed',
    inspection_version = 'legacy-v0',
    inspection_error_code = 'media.legacy_incomplete',
    inspected_at = created_at
WHERE state = 'ready' AND (width IS NULL OR height IS NULL);

UPDATE carlina.asset_revisions
SET inspection_version = 'legacy-v0',
    inspection_error_code = COALESCE(inspection_error_code, 'media.legacy_failure'),
    inspected_at = COALESCE(inspected_at, created_at)
WHERE state = 'failed';

ALTER TABLE carlina.asset_revisions
    ALTER COLUMN inspection_job_id SET NOT NULL,
    ADD CONSTRAINT asset_revisions_inspection_job_unique
        UNIQUE (inspection_job_id),
    ADD CONSTRAINT asset_revisions_source_dimensions_shape CHECK (
        (source_width IS NULL AND source_height IS NULL)
        OR (source_width > 0 AND source_height > 0)
    ),
    ADD CONSTRAINT asset_revisions_orientation_value CHECK (
        orientation IS NULL OR orientation BETWEEN 1 AND 8
    ),
    ADD CONSTRAINT asset_revisions_capture_offset_shape CHECK (
        captured_offset_minutes IS NULL
        OR (
            captured_local IS NOT NULL
            AND captured_at IS NOT NULL
            AND captured_offset_minutes BETWEEN -840 AND 840
        )
    ),
    ADD CONSTRAINT asset_revisions_inspection_version_format CHECK (
        inspection_version IS NULL
        OR inspection_version ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    ADD CONSTRAINT asset_revisions_inspection_error_format CHECK (
        inspection_error_code IS NULL
        OR inspection_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    ADD CONSTRAINT asset_revisions_inspection_warnings_shape CHECK (
        cardinality(inspection_warnings) <= 32
    ),
    ADD CONSTRAINT asset_revisions_inspection_state_shape CHECK (
        state = 'pending_metadata'
        OR (
            inspection_version IS NOT NULL
            AND inspected_at IS NOT NULL
            AND (
                (state = 'failed' AND inspection_error_code IS NOT NULL)
                OR (
                    state = 'ready'
                    AND inspection_error_code IS NULL
                    AND source_width IS NOT NULL
                    AND source_height IS NOT NULL
                    AND width IS NOT NULL
                    AND height IS NOT NULL
                    AND orientation IS NOT NULL
                )
            )
        )
    );

CREATE TABLE carlina.asset_locations (
    revision_id uuid PRIMARY KEY,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source text NOT NULL,
    source_revision text NOT NULL,
    point geometry(Point, 4326) NOT NULL,
    altitude_m double precision,
    direction_deg double precision,
    accuracy_m double precision,
    release_policy text NOT NULL DEFAULT 'exact',
    location_revision bigint NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_locations_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT asset_locations_asset_revision_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT asset_locations_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT asset_locations_source_value CHECK (
        source IN ('exif', 'manual', 'connector')
    ),
    CONSTRAINT asset_locations_source_revision_format CHECK (
        source_revision ~ '^[a-z][a-z0-9._:-]{0,199}$'
    ),
    CONSTRAINT asset_locations_point_shape CHECK (
        NOT ST_IsEmpty(point)
        AND ST_IsValid(point)
        AND GeometryType(point) = 'POINT'
        AND ST_SRID(point) = 4326
        AND ST_X(point) BETWEEN -180.0 AND 180.0
        AND ST_Y(point) BETWEEN -90.0 AND 90.0
    ),
    CONSTRAINT asset_locations_altitude_bounds CHECK (
        altitude_m IS NULL OR altitude_m BETWEEN -20000.0 AND 100000.0
    ),
    CONSTRAINT asset_locations_direction_bounds CHECK (
        direction_deg IS NULL
        OR (direction_deg >= 0.0 AND direction_deg < 360.0)
    ),
    CONSTRAINT asset_locations_accuracy_bounds CHECK (
        accuracy_m IS NULL OR (accuracy_m >= 0.0 AND accuracy_m <= 10000000.0)
    ),
    CONSTRAINT asset_locations_release_policy_value CHECK (
        release_policy IN ('exact', 'coarse', 'hidden')
    ),
    CONSTRAINT asset_locations_revision_positive CHECK (location_revision > 0)
);

CREATE INDEX asset_locations_point_gist
    ON carlina.asset_locations USING gist (point);

CREATE INDEX asset_locations_library_updated
    ON carlina.asset_locations (library_id, updated_at DESC, revision_id);

COMMENT ON TABLE carlina.asset_locations IS
    'Authorization-sensitive normalized locations; raw EXIF GPS is never persisted';
COMMENT ON COLUMN carlina.asset_revisions.captured_local IS
    'Camera wall time retained even when EXIF has no trustworthy UTC offset';
COMMENT ON COLUMN carlina.asset_locations.release_policy IS
    'Maximum location precision eligible for release after authorization checks';
