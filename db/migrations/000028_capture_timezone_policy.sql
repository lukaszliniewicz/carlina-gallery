-- Library capture-timezone policy is deliberately separate from immutable
-- EXIF-original facts. A policy adds a revision-bound derived interpretation;
-- it never rewrites the inspection record or compact asset-revision columns.

CREATE TABLE carlina.capture_timezone_policy_revisions (
    policy_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Policy history intentionally prevents library deletion. A cascading
    -- delete would contradict the immutable-history trigger below.
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE RESTRICT,
    generation bigint NOT NULL,
    canonical_zone text,
    tzdata_version text,
    resolver_version text NOT NULL,
    supersedes_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users (user_id),
    created_by_session_id uuid NOT NULL REFERENCES carlina.sessions (session_id),
    request_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_timezone_policy_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT capture_timezone_policy_revisions_zone_format CHECK (
        canonical_zone IS NULL OR (
            canonical_zone = btrim(canonical_zone)
            AND octet_length(canonical_zone) BETWEEN 1 AND 128
            AND canonical_zone ~ '^[A-Za-z0-9._+-]+(/[A-Za-z0-9._+-]+)*$'
            AND canonical_zone !~ '(^|/)\.{1,2}(/|$)'
        )
    ),
    CONSTRAINT capture_timezone_policy_revisions_resolver_version_format CHECK (
        resolver_version = btrim(resolver_version)
        AND resolver_version ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT capture_timezone_policy_revisions_tzdata_version_format CHECK (
        tzdata_version IS NULL OR (
            tzdata_version = btrim(tzdata_version)
            AND tzdata_version ~ '^[0-9a-z][0-9a-z.-]{0,31}$'
        )
    ),
    CONSTRAINT capture_timezone_policy_revisions_request_id_format CHECK (
        request_id = btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128
    ),
    CONSTRAINT capture_timezone_policy_revisions_zone_shape CHECK (
        (canonical_zone IS NULL AND tzdata_version IS NULL)
        OR (canonical_zone IS NOT NULL AND tzdata_version IS NOT NULL)
    ),
    CONSTRAINT capture_timezone_policy_revisions_library_generation_unique UNIQUE (library_id, generation),
    CONSTRAINT capture_timezone_policy_revisions_library_identity_unique UNIQUE (policy_revision_id, library_id),
    CONSTRAINT capture_timezone_policy_revisions_supersedes_fk FOREIGN KEY (supersedes_revision_id, library_id)
        REFERENCES carlina.capture_timezone_policy_revisions (policy_revision_id, library_id)
        DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE carlina.capture_timezone_policy_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE RESTRICT,
    generation bigint NOT NULL,
    active_policy_revision_id uuid,
    pending_policy_revision_id uuid,
    pending_run_id uuid,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_timezone_policy_states_generation_nonnegative CHECK (generation >= 0),
    CONSTRAINT capture_timezone_policy_states_pending_shape CHECK (
        (pending_policy_revision_id IS NULL AND pending_run_id IS NULL)
        OR (pending_policy_revision_id IS NOT NULL AND pending_run_id IS NOT NULL)
    ),
    CONSTRAINT capture_timezone_policy_states_distinct_active_pending CHECK (
        active_policy_revision_id IS NULL OR active_policy_revision_id IS DISTINCT FROM pending_policy_revision_id
    ),
    CONSTRAINT capture_timezone_policy_states_active_fk FOREIGN KEY (active_policy_revision_id, library_id)
        REFERENCES carlina.capture_timezone_policy_revisions (policy_revision_id, library_id)
        DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT capture_timezone_policy_states_pending_fk FOREIGN KEY (pending_policy_revision_id, library_id)
        REFERENCES carlina.capture_timezone_policy_revisions (policy_revision_id, library_id)
        DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE carlina.capture_timezone_reprocess_runs (
    run_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE RESTRICT,
    policy_revision_id uuid NOT NULL,
    state text NOT NULL DEFAULT 'queued',
    cursor_revision_id uuid,
    eligible_count bigint NOT NULL DEFAULT 0,
    completed_count bigint NOT NULL DEFAULT 0,
    resolved_count bigint NOT NULL DEFAULT 0,
    ambiguous_count bigint NOT NULL DEFAULT 0,
    nonexistent_count bigint NOT NULL DEFAULT 0,
    root_job_id uuid,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    completed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_timezone_reprocess_runs_policy_fk FOREIGN KEY (policy_revision_id, library_id)
        REFERENCES carlina.capture_timezone_policy_revisions (policy_revision_id, library_id),
    CONSTRAINT capture_timezone_reprocess_runs_state_value CHECK (
        state IN ('queued', 'running', 'completed', 'cancelled', 'dead')
    ),
    CONSTRAINT capture_timezone_reprocess_runs_counts_nonnegative CHECK (
        eligible_count >= 0 AND completed_count >= 0 AND completed_count <= eligible_count
        AND resolved_count >= 0 AND ambiguous_count >= 0 AND nonexistent_count >= 0
        AND resolved_count + ambiguous_count + nonexistent_count = completed_count
    ),
    CONSTRAINT capture_timezone_reprocess_runs_terminal_shape CHECK (
        (state IN ('queued', 'running') AND completed_at IS NULL)
        OR (state IN ('completed', 'cancelled', 'dead') AND completed_at IS NOT NULL)
    ),
    CONSTRAINT capture_timezone_reprocess_runs_root_job_fk FOREIGN KEY (root_job_id)
        REFERENCES carlina.jobs (job_id) DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT capture_timezone_reprocess_runs_one_policy UNIQUE (policy_revision_id),
    CONSTRAINT capture_timezone_reprocess_runs_library_identity_unique UNIQUE (run_id, library_id)
);

ALTER TABLE carlina.capture_timezone_policy_states
    ADD CONSTRAINT capture_timezone_policy_states_pending_run_fk FOREIGN KEY (pending_run_id, library_id)
    REFERENCES carlina.capture_timezone_reprocess_runs (run_id, library_id)
    DEFERRABLE INITIALLY IMMEDIATE;

-- The migration-27 key is extended only to make a derived result prove its
-- exact original EXIF fact by a declarative foreign key. Existing rows are
-- untouched. It precedes the workset/result FKs that rely on it.
ALTER TABLE carlina.asset_revision_date_facts
    ADD CONSTRAINT asset_revision_date_facts_derived_identity_unique
    UNIQUE (revision_id, asset_id, library_id, source, rule_version);

-- A run freezes precisely which migration-27 facts it interprets. Facts
-- published after this snapshot never change a pending run's cursor or
-- counts; once a policy is active they are handled at inspection publication.
CREATE TABLE carlina.capture_timezone_reprocess_work_items (
    run_id uuid NOT NULL,
    fact_revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source text NOT NULL DEFAULT 'exif',
    rule_version text NOT NULL DEFAULT 'exif-original-v1',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (run_id, fact_revision_id),
    CONSTRAINT capture_timezone_reprocess_work_items_run_fk FOREIGN KEY (run_id, library_id)
        REFERENCES carlina.capture_timezone_reprocess_runs (run_id, library_id) ON DELETE RESTRICT,
    CONSTRAINT capture_timezone_reprocess_work_items_original_fact_fk FOREIGN KEY (
        fact_revision_id, asset_id, library_id, source, rule_version
    ) REFERENCES carlina.asset_revision_date_facts (
        revision_id, asset_id, library_id, source, rule_version
    ),
    CONSTRAINT capture_timezone_reprocess_work_items_source_rule CHECK (
        source = 'exif' AND rule_version = 'exif-original-v1'
    )
);

CREATE TABLE carlina.capture_timezone_policy_results (
    policy_revision_id uuid NOT NULL,
    fact_revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    source text NOT NULL DEFAULT 'exif',
    rule_version text NOT NULL DEFAULT 'exif-original-v1',
    status text NOT NULL,
    captured_local timestamp without time zone NOT NULL,
    resolved_at timestamptz,
    offset_seconds integer,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (policy_revision_id, fact_revision_id),
    CONSTRAINT capture_timezone_policy_results_policy_fk FOREIGN KEY (policy_revision_id, library_id)
        REFERENCES carlina.capture_timezone_policy_revisions (policy_revision_id, library_id),
    CONSTRAINT capture_timezone_policy_results_original_fact_fk FOREIGN KEY (
        fact_revision_id, asset_id, library_id, source, rule_version
    ) REFERENCES carlina.asset_revision_date_facts (
        revision_id, asset_id, library_id, source, rule_version
    ),
    CONSTRAINT capture_timezone_policy_results_source_rule CHECK (
        source = 'exif' AND rule_version = 'exif-original-v1'
    ),
    CONSTRAINT capture_timezone_policy_results_status_value CHECK (
        status IN ('resolved', 'ambiguous', 'nonexistent')
    ),
    CONSTRAINT capture_timezone_policy_results_offset_bounds CHECK (
        offset_seconds IS NULL OR offset_seconds BETWEEN -64800 AND 64800
    ),
    CONSTRAINT capture_timezone_policy_results_shape CHECK (
        (status = 'resolved' AND resolved_at IS NOT NULL AND offset_seconds IS NOT NULL)
        OR (status IN ('ambiguous', 'nonexistent') AND resolved_at IS NULL AND offset_seconds IS NULL)
    )
);

CREATE TABLE carlina.capture_timezone_reprocess_jobs (
    job_id uuid PRIMARY KEY REFERENCES carlina.jobs (job_id) ON DELETE RESTRICT,
    run_id uuid NOT NULL,
    library_id uuid NOT NULL,
    policy_revision_id uuid NOT NULL,
    batch_number bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_timezone_reprocess_jobs_run_fk FOREIGN KEY (run_id, library_id)
        REFERENCES carlina.capture_timezone_reprocess_runs (run_id, library_id) ON DELETE RESTRICT,
    CONSTRAINT capture_timezone_reprocess_jobs_policy_fk FOREIGN KEY (policy_revision_id, library_id)
        REFERENCES carlina.capture_timezone_policy_revisions (policy_revision_id, library_id),
    CONSTRAINT capture_timezone_reprocess_jobs_batch_positive CHECK (batch_number >= 0),
    CONSTRAINT capture_timezone_reprocess_jobs_run_batch_unique UNIQUE (run_id, batch_number)
);

CREATE INDEX capture_timezone_policy_states_pending
    ON carlina.capture_timezone_policy_states (pending_policy_revision_id)
    WHERE pending_policy_revision_id IS NOT NULL;

CREATE INDEX capture_timezone_reprocess_runs_pending
    ON carlina.capture_timezone_reprocess_runs (library_id, state, run_id)
    WHERE state IN ('queued', 'running', 'dead');

CREATE INDEX capture_timezone_policy_results_projection
    ON carlina.capture_timezone_policy_results (policy_revision_id, fact_revision_id, status);

CREATE INDEX capture_timezone_policy_results_resolved
    ON carlina.capture_timezone_policy_results (library_id, resolved_at DESC, fact_revision_id)
    WHERE status = 'resolved';

CREATE INDEX asset_revision_date_facts_capture_timezone_frontier
    ON carlina.asset_revision_date_facts (library_id, revision_id)
    WHERE source = 'exif' AND rule_version = 'exif-original-v1' AND status = 'unresolved_local';

CREATE OR REPLACE FUNCTION carlina.capture_timezone_immutable()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'capture timezone policy history is immutable' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER capture_timezone_policy_revisions_immutable
    BEFORE UPDATE OR DELETE ON carlina.capture_timezone_policy_revisions
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_timezone_immutable();

CREATE TRIGGER capture_timezone_policy_results_immutable
    BEFORE UPDATE OR DELETE ON carlina.capture_timezone_policy_results
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_timezone_immutable();

CREATE TRIGGER capture_timezone_reprocess_work_items_immutable
    BEFORE UPDATE OR DELETE ON carlina.capture_timezone_reprocess_work_items
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_timezone_immutable();

CREATE TRIGGER asset_revision_date_facts_immutable
    BEFORE UPDATE OR DELETE ON carlina.asset_revision_date_facts
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_timezone_immutable();

COMMENT ON TABLE carlina.capture_timezone_policy_revisions IS
    'Append-only per-library capture timezone choices; NULL canonical_zone is explicit unknown.';
COMMENT ON TABLE carlina.capture_timezone_policy_results IS
    'Immutable policy-derived interpretations of migration-27 EXIF unresolved local wall timestamps.';
COMMENT ON TABLE carlina.capture_timezone_reprocess_runs IS
    'Durable bounded aggregate progress for one pending capture timezone policy revision.';
COMMENT ON TABLE carlina.capture_timezone_reprocess_work_items IS
    'Immutable frozen migration-27 fact membership for one capture timezone reprocess run.';
