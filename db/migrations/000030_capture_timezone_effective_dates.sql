-- Capture-timezone interpretation scope is immutable policy authority.  The
-- migration-28 rows stay exactly EXIF-only; all subsequently created policy
-- revisions explicitly opt into the frozen EXIF-plus-filename workset.
ALTER TABLE carlina.capture_timezone_policy_revisions
    ADD COLUMN interpretation_scope text NOT NULL DEFAULT 'exif-only-v1';

ALTER TABLE carlina.capture_timezone_policy_revisions
    ALTER COLUMN interpretation_scope DROP DEFAULT,
    ADD CONSTRAINT capture_timezone_policy_revisions_interpretation_scope_value CHECK (
        interpretation_scope IN ('exif-only-v1', 'exif-filename-v2')
    );

COMMENT ON COLUMN carlina.capture_timezone_policy_revisions.interpretation_scope IS
    'Immutable frozen unresolved-fact scope: migration-28 rows are exif-only-v1; new policies use exif-filename-v2';

-- A work/result identity is the exact immutable date fact, not merely the
-- asset revision.  A v2 policy may therefore contain EXIF and filename facts
-- for the same revision without cursor loss or result collision.
ALTER TABLE carlina.capture_timezone_reprocess_runs
    ADD COLUMN cursor_source text,
    ADD COLUMN cursor_rule_version text;

UPDATE carlina.capture_timezone_reprocess_runs
SET cursor_source = 'exif', cursor_rule_version = 'exif-original-v1'
WHERE cursor_revision_id IS NOT NULL;

ALTER TABLE carlina.capture_timezone_reprocess_runs
    ADD CONSTRAINT capture_timezone_reprocess_runs_cursor_shape CHECK (
        (cursor_revision_id IS NULL AND cursor_source IS NULL AND cursor_rule_version IS NULL)
        OR (
            cursor_revision_id IS NOT NULL
            AND (
                (cursor_source = 'exif' AND cursor_rule_version = 'exif-original-v1')
                OR (cursor_source = 'filename' AND cursor_rule_version = 'filename-date-v1')
            )
        )
    );

ALTER TABLE carlina.capture_timezone_reprocess_work_items
    DROP CONSTRAINT capture_timezone_reprocess_work_items_pkey,
    DROP CONSTRAINT capture_timezone_reprocess_work_items_source_rule,
    ALTER COLUMN source DROP DEFAULT,
    ALTER COLUMN rule_version DROP DEFAULT,
    ADD PRIMARY KEY (run_id, fact_revision_id, source, rule_version),
    ADD CONSTRAINT capture_timezone_reprocess_work_items_source_rule CHECK (
        (source = 'exif' AND rule_version = 'exif-original-v1')
        OR (source = 'filename' AND rule_version = 'filename-date-v1')
    );

ALTER TABLE carlina.capture_timezone_policy_results
    DROP CONSTRAINT capture_timezone_policy_results_pkey,
    DROP CONSTRAINT capture_timezone_policy_results_source_rule,
    ALTER COLUMN source DROP DEFAULT,
    ALTER COLUMN rule_version DROP DEFAULT,
    ADD PRIMARY KEY (policy_revision_id, fact_revision_id, source, rule_version),
    ADD CONSTRAINT capture_timezone_policy_results_source_rule CHECK (
        (source = 'exif' AND rule_version = 'exif-original-v1')
        OR (source = 'filename' AND rule_version = 'filename-date-v1')
    );

DROP INDEX carlina.capture_timezone_policy_results_projection;
CREATE INDEX capture_timezone_policy_results_projection
    ON carlina.capture_timezone_policy_results (policy_revision_id, fact_revision_id, source, rule_version, status);

DROP INDEX carlina.capture_timezone_policy_results_resolved;
CREATE INDEX capture_timezone_policy_results_resolved
    ON carlina.capture_timezone_policy_results (library_id, resolved_at DESC, fact_revision_id, source, rule_version)
    WHERE status = 'resolved';

CREATE INDEX capture_timezone_reprocess_work_items_cursor
    ON carlina.capture_timezone_reprocess_work_items (run_id, fact_revision_id, source, rule_version);

COMMENT ON TABLE carlina.capture_timezone_reprocess_work_items IS
    'Immutable frozen unresolved EXIF-only-v1 or EXIF-plus-filename-v2 fact membership for one policy run.';
COMMENT ON TABLE carlina.capture_timezone_policy_results IS
    'Immutable policy-derived interpretations of exact EXIF or filename unresolved local date facts.';
