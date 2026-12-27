-- Historical capture-date candidate backfill is a durable, bounded aggregate.
-- It snapshots only normalized witnesses already held by a revision: raw
-- filenames, paths, DAV metadata, and source-object data never enter the run.

CREATE TABLE carlina.capture_date_candidate_backfill_library_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE RESTRICT,
    generation bigint NOT NULL DEFAULT 0,
    cursor_epoch bigint NOT NULL DEFAULT 0,
    current_run_id uuid,
    latest_run_id uuid,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_candidate_backfill_library_states_generation_nonnegative
        CHECK (generation >= 0),
    CONSTRAINT capture_date_candidate_backfill_library_states_epoch_nonnegative
        CHECK (cursor_epoch >= 0),
    CONSTRAINT capture_date_candidate_backfill_library_states_run_shape
        CHECK (current_run_id IS NULL OR current_run_id = latest_run_id)
);

CREATE TABLE carlina.capture_date_candidate_backfill_runs (
    run_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE RESTRICT,
    state text NOT NULL DEFAULT 'queued',
    cutoff_created_at timestamptz,
    cutoff_revision_id uuid,
    freeze_cursor_created_at timestamptz,
    freeze_cursor_revision_id uuid,
    publish_cursor_revision_id uuid,
    freeze_scanned_count bigint NOT NULL DEFAULT 0,
    frozen_count bigint NOT NULL DEFAULT 0,
    processed_count bigint NOT NULL DEFAULT 0,
    changed_item_count bigint NOT NULL DEFAULT 0,
    stale_item_count bigint NOT NULL DEFAULT 0,
    unchanged_item_count bigint NOT NULL DEFAULT 0,
    filename_appended_count bigint NOT NULL DEFAULT 0,
    source_appended_count bigint NOT NULL DEFAULT 0,
    root_job_id uuid,
    current_job_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    created_by_session_id uuid NOT NULL REFERENCES carlina.sessions (session_id) ON DELETE RESTRICT,
    request_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    freeze_completed_at timestamptz,
    completed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_candidate_backfill_runs_state_value CHECK (
        state IN ('queued', 'freezing', 'publishing', 'cancel_requested', 'completed', 'cancelled', 'dead')
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_cutoff_shape CHECK (
        (cutoff_created_at IS NULL AND cutoff_revision_id IS NULL)
        OR (cutoff_created_at IS NOT NULL AND cutoff_revision_id IS NOT NULL)
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_freeze_cursor_shape CHECK (
        (freeze_cursor_created_at IS NULL AND freeze_cursor_revision_id IS NULL)
        OR (freeze_cursor_created_at IS NOT NULL AND freeze_cursor_revision_id IS NOT NULL)
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_counts_nonnegative CHECK (
        freeze_scanned_count >= 0 AND frozen_count >= 0 AND processed_count >= 0
        AND freeze_scanned_count >= frozen_count AND processed_count <= frozen_count
        AND changed_item_count >= 0 AND stale_item_count >= 0 AND unchanged_item_count >= 0
        AND filename_appended_count >= 0 AND source_appended_count >= 0
        AND processed_count = changed_item_count + stale_item_count + unchanged_item_count
        AND filename_appended_count <= changed_item_count
        AND source_appended_count <= changed_item_count
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_completion_proof CHECK (
        state <> 'completed' OR (
            freeze_completed_at IS NOT NULL AND completed_at IS NOT NULL
            AND processed_count = frozen_count
        )
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_terminal_shape CHECK (
        (state IN ('completed', 'cancelled', 'dead') AND completed_at IS NOT NULL)
        OR (state NOT IN ('completed', 'cancelled', 'dead') AND completed_at IS NULL)
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_request_id_format CHECK (
        request_id = btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128
    ),
    CONSTRAINT capture_date_candidate_backfill_runs_identity_unique UNIQUE (run_id, library_id),
    CONSTRAINT capture_date_candidate_backfill_runs_root_job_fk FOREIGN KEY (root_job_id)
        REFERENCES carlina.jobs (job_id) DEFERRABLE INITIALLY IMMEDIATE,
    CONSTRAINT capture_date_candidate_backfill_runs_current_job_fk FOREIGN KEY (current_job_id)
        REFERENCES carlina.jobs (job_id) DEFERRABLE INITIALLY IMMEDIATE
);

ALTER TABLE carlina.capture_date_candidate_backfill_library_states
    ADD CONSTRAINT capture_date_candidate_backfill_library_states_current_run_fk
    FOREIGN KEY (current_run_id, library_id)
    REFERENCES carlina.capture_date_candidate_backfill_runs (run_id, library_id)
    DEFERRABLE INITIALLY IMMEDIATE,
    ADD CONSTRAINT capture_date_candidate_backfill_library_states_latest_run_fk
    FOREIGN KEY (latest_run_id, library_id)
    REFERENCES carlina.capture_date_candidate_backfill_runs (run_id, library_id)
    DEFERRABLE INITIALLY IMMEDIATE;

CREATE UNIQUE INDEX capture_date_candidate_backfill_runs_one_nonterminal
    ON carlina.capture_date_candidate_backfill_runs (library_id)
    WHERE state IN ('queued', 'freezing', 'publishing', 'cancel_requested');

CREATE INDEX capture_date_candidate_backfill_runs_library_created
    ON carlina.capture_date_candidate_backfill_runs (library_id, created_at DESC, run_id DESC);

-- Start reads the newest cutoff and freeze walks stable oldest-first pages.
-- Every freeze job first materializes at most 250 revisions from this index,
-- then evaluates current authority and missing facts inside that fixed page.
CREATE INDEX asset_revisions_candidate_backfill_frontier
    ON carlina.asset_revisions (library_id, created_at, revision_id);

CREATE TABLE carlina.capture_date_candidate_backfill_work_items (
    run_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    filename_captured_local timestamp without time zone,
    filename_precision text,
    source_modified_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (run_id, revision_id),
    CONSTRAINT capture_date_candidate_backfill_work_items_run_fk FOREIGN KEY (run_id, library_id)
        REFERENCES carlina.capture_date_candidate_backfill_runs (run_id, library_id) ON DELETE RESTRICT,
    CONSTRAINT capture_date_candidate_backfill_work_items_revision_library_fk FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT capture_date_candidate_backfill_work_items_asset_revision_fk FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT capture_date_candidate_backfill_work_items_filename_shape CHECK (
        (filename_captured_local IS NULL AND filename_precision IS NULL)
        OR (filename_captured_local IS NOT NULL AND filename_precision IN ('day', 'second'))
    ),
    CONSTRAINT capture_date_candidate_backfill_work_items_witness_shape CHECK (
        filename_captured_local IS NOT NULL OR source_modified_at IS NOT NULL
    ),
    CONSTRAINT capture_date_candidate_backfill_work_items_source_second CHECK (
        source_modified_at IS NULL OR source_modified_at = date_trunc('second', source_modified_at)
    )
);

CREATE INDEX capture_date_candidate_backfill_work_items_publish
    ON carlina.capture_date_candidate_backfill_work_items (run_id, revision_id);

CREATE TABLE carlina.capture_date_candidate_backfill_commands (
    command_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE RESTRICT,
    run_id uuid NOT NULL,
    command text NOT NULL,
    command_sha256 text NOT NULL,
    expected_generation bigint NOT NULL,
    resulting_generation bigint NOT NULL,
    actor_user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    actor_session_id uuid NOT NULL REFERENCES carlina.sessions (session_id) ON DELETE RESTRICT,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_candidate_backfill_commands_kind CHECK (command IN ('start', 'cancel', 'retry')),
    CONSTRAINT capture_date_candidate_backfill_commands_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT capture_date_candidate_backfill_commands_generation_shape CHECK (
        expected_generation >= 0 AND resulting_generation = expected_generation + 1
    ),
    CONSTRAINT capture_date_candidate_backfill_commands_request_id_format CHECK (
        request_id = btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128
    ),
    CONSTRAINT capture_date_candidate_backfill_commands_key_format CHECK (
        idempotency_key = btrim(idempotency_key) AND octet_length(idempotency_key) BETWEEN 1 AND 200
    ),
    CONSTRAINT capture_date_candidate_backfill_commands_replay UNIQUE (actor_user_id, library_id, idempotency_key),
    CONSTRAINT capture_date_candidate_backfill_commands_run_fk FOREIGN KEY (run_id, library_id)
        REFERENCES carlina.capture_date_candidate_backfill_runs (run_id, library_id) ON DELETE RESTRICT
);

CREATE TABLE carlina.capture_date_candidate_backfill_jobs (
    job_id uuid PRIMARY KEY REFERENCES carlina.jobs (job_id) ON DELETE RESTRICT,
    run_id uuid NOT NULL,
    library_id uuid NOT NULL,
    batch_number bigint NOT NULL,
    sequence_number bigint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_candidate_backfill_jobs_run_fk FOREIGN KEY (run_id, library_id)
        REFERENCES carlina.capture_date_candidate_backfill_runs (run_id, library_id) ON DELETE RESTRICT,
    CONSTRAINT capture_date_candidate_backfill_jobs_batch_nonnegative CHECK (batch_number >= 0),
    CONSTRAINT capture_date_candidate_backfill_jobs_sequence_nonnegative CHECK (sequence_number >= 0),
    CONSTRAINT capture_date_candidate_backfill_jobs_run_batch_unique UNIQUE (run_id, batch_number),
    CONSTRAINT capture_date_candidate_backfill_jobs_run_sequence_unique UNIQUE (run_id, sequence_number)
);

CREATE OR REPLACE FUNCTION carlina.capture_date_candidate_backfill_immutable()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'capture date candidate backfill history is immutable' USING ERRCODE = '55000';
END;
$$;

CREATE FUNCTION carlina.validate_capture_date_candidate_backfill_work_item()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    run_state text;
    freeze_done timestamptz;
BEGIN
    SELECT state, freeze_completed_at INTO run_state, freeze_done
    FROM carlina.capture_date_candidate_backfill_runs
    WHERE run_id = NEW.run_id AND library_id = NEW.library_id
    FOR UPDATE;
    IF run_state IS NULL OR freeze_done IS NOT NULL OR run_state NOT IN ('queued', 'freezing') THEN
        RAISE EXCEPTION 'capture date candidate backfill workset is closed' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER capture_date_candidate_backfill_work_items_valid
    BEFORE INSERT ON carlina.capture_date_candidate_backfill_work_items
    FOR EACH ROW EXECUTE FUNCTION carlina.validate_capture_date_candidate_backfill_work_item();

CREATE TRIGGER capture_date_candidate_backfill_work_items_immutable
    BEFORE UPDATE OR DELETE ON carlina.capture_date_candidate_backfill_work_items
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_date_candidate_backfill_immutable();

CREATE TRIGGER capture_date_candidate_backfill_commands_immutable
    BEFORE UPDATE OR DELETE ON carlina.capture_date_candidate_backfill_commands
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_date_candidate_backfill_immutable();

CREATE TRIGGER capture_date_candidate_backfill_jobs_immutable
    BEFORE UPDATE OR DELETE ON carlina.capture_date_candidate_backfill_jobs
    FOR EACH ROW EXECUTE FUNCTION carlina.capture_date_candidate_backfill_immutable();

COMMENT ON TABLE carlina.capture_date_candidate_backfill_work_items IS
    'Immutable normalized candidate witnesses for historical revisions; never raw filenames, paths, or source metadata.';
COMMENT ON TABLE carlina.capture_date_candidate_backfill_commands IS
    'Append-only idempotent start/cancel/retry provenance for historical capture-date candidate backfill.';
