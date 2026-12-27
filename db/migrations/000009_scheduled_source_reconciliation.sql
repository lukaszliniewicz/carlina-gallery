ALTER TABLE carlina.source_grants
    ADD COLUMN next_reconcile_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    ADD COLUMN reconcile_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN reconcile_job_id uuid REFERENCES carlina.jobs (job_id) ON DELETE SET NULL,
    ADD CONSTRAINT source_grants_reconcile_generation_nonnegative CHECK (
        reconcile_generation >= 0
    ),
    ADD CONSTRAINT source_grants_reconcile_job_unique UNIQUE (reconcile_job_id);

ALTER TABLE carlina.source_scans
    ADD COLUMN reconcile_job_id uuid REFERENCES carlina.jobs (job_id) ON DELETE SET NULL,
    ADD CONSTRAINT source_scans_reconcile_job_unique UNIQUE (reconcile_job_id);

CREATE INDEX source_grants_reconcile_due
    ON carlina.source_grants (next_reconcile_at, source_grant_id)
    WHERE state = 'active';

COMMENT ON COLUMN carlina.source_grants.next_reconcile_at IS
    'Earliest scheduler time for the next bounded full DAV reconciliation';
COMMENT ON COLUMN carlina.source_grants.reconcile_generation IS
    'Monotonic per-grant identity used to make scheduled reconciliation jobs idempotent';
COMMENT ON COLUMN carlina.source_scans.reconcile_job_id IS
    'Durable source.reconcile job whose retries resume or observe this exact scan';
