-- A source preparation is a bounded, resumable projection of one immutable
-- completed scan and the selection/authority snapshot that was active when a
-- contributor started it.  It deliberately owns no per-object workflow rows:
-- source_materializations remain the sole durable per-object lifecycle.
ALTER TABLE carlina.source_scans
    ADD CONSTRAINT source_scans_scan_binding_unique UNIQUE (scan_id, source_binding_id);

CREATE TABLE carlina.source_preparations (
    preparation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    scan_id uuid NOT NULL REFERENCES carlina.source_scans (scan_id) ON DELETE RESTRICT,
    selection_policy_id uuid NOT NULL,
    selection_generation bigint NOT NULL,
    selection_digest character(64) NOT NULL,
    authority_revision bigint NOT NULL,
    requested_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    prepare_job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs (job_id) ON DELETE RESTRICT,
    run_revision bigint NOT NULL DEFAULT 1,
    sequence bigint NOT NULL DEFAULT 1,
    cursor_source_object_id uuid,
    eligible_count bigint NOT NULL DEFAULT 0,
    processed_count bigint NOT NULL DEFAULT 0,
    enqueued_count bigint NOT NULL DEFAULT 0,
    replayed_count bigint NOT NULL DEFAULT 0,
    skipped_count bigint NOT NULL DEFAULT 0,
    state text NOT NULL DEFAULT 'queued',
    failure_code text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    completed_at timestamptz,
    CONSTRAINT source_preparations_scan_binding_fk
        FOREIGN KEY (scan_id, source_binding_id)
        REFERENCES carlina.source_scans (scan_id, source_binding_id)
        ON DELETE RESTRICT,
    CONSTRAINT source_preparations_selection_activation_fk
        FOREIGN KEY (source_binding_id, selection_generation, selection_policy_id)
        REFERENCES carlina.source_selection_activations (
            source_binding_id, generation, new_policy_id
        ) ON DELETE RESTRICT,
    CONSTRAINT source_preparations_selection_policy_digest_fk
        FOREIGN KEY (selection_policy_id, source_binding_id, selection_digest)
        REFERENCES carlina.source_selection_policies (
            policy_id, source_binding_id, definition_digest
        ) ON DELETE RESTRICT,
    CONSTRAINT source_preparations_state_value CHECK (
        state IN ('queued', 'running', 'enqueued', 'cancelled', 'failed')
    ),
    CONSTRAINT source_preparations_snapshot_values CHECK (
        selection_generation > 0 AND authority_revision > 0 AND run_revision > 0 AND sequence > 0
        AND selection_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT source_preparations_counters_nonnegative CHECK (
        eligible_count >= 0 AND processed_count >= 0 AND enqueued_count >= 0
        AND replayed_count >= 0 AND skipped_count >= 0
        AND processed_count = enqueued_count + replayed_count + skipped_count
        AND processed_count <= eligible_count
    ),
    CONSTRAINT source_preparations_failure_code_format CHECK (
        failure_code IS NULL OR failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT source_preparations_state_shape CHECK (
        (state IN ('queued', 'running') AND completed_at IS NULL AND failure_code IS NULL)
        OR (state = 'enqueued' AND completed_at IS NOT NULL AND failure_code IS NULL)
        OR (state = 'cancelled' AND completed_at IS NOT NULL AND failure_code IS NULL)
        OR (state = 'failed' AND completed_at IS NOT NULL AND failure_code IS NOT NULL)
    ),
    UNIQUE (source_binding_id, scan_id, selection_policy_id, selection_generation, selection_digest)
);

CREATE UNIQUE INDEX source_preparations_one_active_binding
    ON carlina.source_preparations (source_binding_id)
    WHERE state IN ('queued', 'running');

CREATE INDEX source_preparations_binding_created
    ON carlina.source_preparations (source_binding_id, created_at DESC, preparation_id);

CREATE INDEX source_objects_preparation_frontier
    ON carlina.source_objects (source_binding_id, seen_scan_id, source_object_id)
    WHERE state = 'active' AND is_collection = FALSE;

COMMENT ON TABLE carlina.source_preparations IS
    'Bounded scan-snapshot frontier that requests source materializations without representing gallery readiness.';
COMMENT ON COLUMN carlina.source_preparations.cursor_source_object_id IS
    'Opaque internal UUID frontier cursor; it is never serialized through the preparation status API.';
