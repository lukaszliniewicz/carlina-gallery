-- Candidate date provenance is append-only. Source modified time is frozen on
-- the revision at materialization publication; it is never looked up again
-- during inspection, so a later source rescan cannot revise prior evidence.
ALTER TABLE carlina.asset_revisions
    ADD COLUMN source_modified_at timestamptz;

COMMENT ON COLUMN carlina.asset_revisions.source_modified_at IS
    'Nullable source-object modified instant snapshotted when a source revision is materialized; managed uploads remain NULL';

-- Migration 27 facts are immutable as of migration 28. Preserve every old row
-- verbatim while allowing two additional closed candidate rules and an explicit
-- candidate precision. NULL remains the historical precision for EXIF/legacy
-- records, avoiding any rewrite of immutable released facts.
ALTER TABLE carlina.asset_revision_date_facts
    ADD COLUMN precision text;

ALTER TABLE carlina.asset_revision_date_facts
    ADD CONSTRAINT asset_revision_date_facts_precision_value CHECK (
        precision IS NULL OR precision IN ('day', 'second')
    );

ALTER TABLE carlina.asset_revision_date_facts
    DROP CONSTRAINT asset_revision_date_facts_source_value,
    DROP CONSTRAINT asset_revision_date_facts_rule_value,
    DROP CONSTRAINT asset_revision_date_facts_shape;

ALTER TABLE carlina.asset_revision_date_facts
    ADD CONSTRAINT asset_revision_date_facts_source_value CHECK (
        source IN ('exif', 'legacy', 'filename', 'source')
    ),
    ADD CONSTRAINT asset_revision_date_facts_rule_value CHECK (
        (source = 'exif' AND rule_version = 'exif-original-v1' AND confidence = 'camera_reported')
        OR (source = 'legacy' AND rule_version = 'legacy-capture-v1' AND confidence = 'legacy_unknown')
        OR (source = 'filename' AND rule_version = 'filename-date-v1' AND confidence = 'filename_structured')
        OR (source = 'source' AND rule_version = 'source-modified-v1' AND confidence = 'source_reported')
    ),
    ADD CONSTRAINT asset_revision_date_facts_shape CHECK (
        (
            source = 'exif' AND status = 'resolved'
            AND captured_local IS NOT NULL AND resolved_at IS NOT NULL
            AND offset_minutes IS NOT NULL AND rejection_code IS NULL AND precision IS NULL
        )
        OR (
            source = 'exif' AND status = 'unresolved_local'
            AND captured_local IS NOT NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL
            AND (rejection_code IS NULL OR rejection_code = 'capture_offset_invalid') AND precision IS NULL
        )
        OR (
            source = 'exif' AND status = 'rejected'
            AND captured_local IS NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL AND rejection_code = 'capture_datetime_invalid' AND precision IS NULL
        )
        OR (
            source = 'legacy' AND status = 'resolved'
            AND resolved_at IS NOT NULL AND rejection_code IS NULL
            AND (offset_minutes IS NULL OR captured_local IS NOT NULL) AND precision IS NULL
        )
        OR (
            source = 'legacy' AND status = 'unresolved_local'
            AND captured_local IS NOT NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL AND rejection_code IS NULL AND precision IS NULL
        )
        OR (
            source = 'filename' AND status = 'unresolved_local'
            AND captured_local IS NOT NULL AND resolved_at IS NULL
            AND offset_minutes IS NULL AND rejection_code IS NULL
            AND precision IN ('day', 'second')
        )
        OR (
            source = 'source' AND status = 'resolved'
            AND captured_local IS NULL AND resolved_at IS NOT NULL
            AND offset_minutes IS NULL AND rejection_code IS NULL AND precision = 'second'
        )
    );

COMMENT ON COLUMN carlina.asset_revision_date_facts.precision IS
    'NULL for migration-27 EXIF/legacy facts; day or second only for closed filename/source candidate rules';
