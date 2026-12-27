-- Date facts retain the provenance and resolution state that the compact
-- asset_revisions capture columns cannot express. They contain normalized
-- timestamps only: raw EXIF strings and arbitrary metadata never enter the
-- catalog.
CREATE TABLE carlina.asset_revision_date_facts (
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source text NOT NULL,
    rule_version text NOT NULL,
    status text NOT NULL,
    confidence text NOT NULL,
    captured_local timestamp without time zone,
    resolved_at timestamptz,
    offset_minutes smallint,
    rejection_code text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (revision_id, source, rule_version),
    CONSTRAINT asset_revision_date_facts_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT asset_revision_date_facts_asset_revision_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT asset_revision_date_facts_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT asset_revision_date_facts_source_value CHECK (
        source IN ('exif', 'legacy')
    ),
    CONSTRAINT asset_revision_date_facts_rule_value CHECK (
        (source = 'exif' AND rule_version = 'exif-original-v1' AND confidence = 'camera_reported')
        OR (source = 'legacy' AND rule_version = 'legacy-capture-v1' AND confidence = 'legacy_unknown')
    ),
    CONSTRAINT asset_revision_date_facts_status_value CHECK (
        status IN ('resolved', 'unresolved_local', 'rejected')
    ),
    CONSTRAINT asset_revision_date_facts_offset_bounds CHECK (
        offset_minutes IS NULL OR offset_minutes BETWEEN -840 AND 840
    ),
    CONSTRAINT asset_revision_date_facts_rejection_code_format CHECK (
        rejection_code IS NULL
        OR rejection_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT asset_revision_date_facts_shape CHECK (
        (
            source = 'exif' AND status = 'resolved'
            AND captured_local IS NOT NULL AND resolved_at IS NOT NULL
            AND offset_minutes IS NOT NULL AND rejection_code IS NULL
        )
        OR (
            source = 'exif' AND status = 'unresolved_local'
            AND captured_local IS NOT NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL
            AND (rejection_code IS NULL OR rejection_code = 'capture_offset_invalid')
        )
        OR (
            source = 'exif' AND status = 'rejected'
            AND captured_local IS NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL AND rejection_code = 'capture_datetime_invalid'
        )
        OR (
            source = 'legacy' AND status = 'resolved'
            AND resolved_at IS NOT NULL AND rejection_code IS NULL
            AND (offset_minutes IS NULL OR captured_local IS NOT NULL)
        )
        OR (
            source = 'legacy' AND status = 'unresolved_local'
            AND captured_local IS NOT NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL AND rejection_code IS NULL
        )
    )
);

CREATE INDEX asset_revision_date_facts_library_resolved
    ON carlina.asset_revision_date_facts (library_id, resolved_at DESC, revision_id)
    WHERE status = 'resolved' AND resolved_at IS NOT NULL;

CREATE INDEX asset_revision_date_facts_asset_revision
    ON carlina.asset_revision_date_facts (asset_id, revision_id, source, rule_version);

-- Existing compact columns predate recorded provenance. Preserve their exact
-- normalized values as legacy facts without claiming an EXIF origin.
INSERT INTO carlina.asset_revision_date_facts (
    revision_id, asset_id, library_id, source, rule_version, status,
    confidence, captured_local, resolved_at, offset_minutes
)
SELECT
    revision.revision_id, revision.asset_id, revision.library_id,
    'legacy', 'legacy-capture-v1',
    CASE WHEN revision.captured_at IS NOT NULL THEN 'resolved' ELSE 'unresolved_local' END,
    'legacy_unknown', revision.captured_local, revision.captured_at,
    revision.captured_offset_minutes
FROM carlina.asset_revisions AS revision
WHERE revision.captured_at IS NOT NULL OR revision.captured_local IS NOT NULL
ON CONFLICT (revision_id, source, rule_version) DO UPDATE
SET asset_id = EXCLUDED.asset_id,
    library_id = EXCLUDED.library_id,
    status = EXCLUDED.status,
    confidence = EXCLUDED.confidence,
    captured_local = EXCLUDED.captured_local,
    resolved_at = EXCLUDED.resolved_at,
    offset_minutes = EXCLUDED.offset_minutes,
    rejection_code = NULL,
    updated_at = clock_timestamp();

COMMENT ON TABLE carlina.asset_revision_date_facts IS
    'Versioned normalized capture-date facts; raw EXIF values are never persisted';
COMMENT ON COLUMN carlina.asset_revision_date_facts.captured_local IS
    'Camera wall time without an implied timezone or UTC conversion';
COMMENT ON COLUMN carlina.asset_revision_date_facts.resolved_at IS
    'UTC instant only when the originating date fact carried a valid offset';
COMMENT ON COLUMN carlina.asset_revision_date_facts.rejection_code IS
    'Bounded parser rejection reason, never a raw metadata value';
