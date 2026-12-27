CREATE TABLE carlina.jobs (
    job_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    queue text NOT NULL,
    kind text NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    state text NOT NULL DEFAULT 'queued',
    priority smallint NOT NULL DEFAULT 0,
    idempotency_key text,
    max_attempts smallint NOT NULL DEFAULT 5,
    attempt_count smallint NOT NULL DEFAULT 0,
    available_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_owner text,
    lease_token uuid,
    lease_expires_at timestamptz,
    cancel_requested_at timestamptz,
    progress jsonb NOT NULL DEFAULT '{}'::jsonb,
    result jsonb,
    last_error_code text,
    last_error_message text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    started_at timestamptz,
    finished_at timestamptz,
    CONSTRAINT jobs_queue_format CHECK (queue ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT jobs_kind_format CHECK (kind ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT jobs_payload_object CHECK (
        jsonb_typeof(payload) = 'object' AND octet_length(payload::text) <= 1048576
    ),
    CONSTRAINT jobs_state_value CHECK (
        state IN ('queued', 'running', 'succeeded', 'cancelled', 'dead')
    ),
    CONSTRAINT jobs_idempotency_key_format CHECK (
        idempotency_key IS NULL OR (
            idempotency_key = btrim(idempotency_key)
            AND length(idempotency_key) BETWEEN 1 AND 512
        )
    ),
    CONSTRAINT jobs_attempt_bounds CHECK (
        max_attempts BETWEEN 1 AND 100
        AND attempt_count BETWEEN 0 AND max_attempts
    ),
    CONSTRAINT jobs_lease_shape CHECK (
        (state = 'running'
            AND lease_owner IS NOT NULL
            AND lease_token IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND finished_at IS NULL)
        OR
        (state = 'queued'
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND finished_at IS NULL)
        OR
        (state IN ('succeeded', 'cancelled', 'dead')
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND finished_at IS NOT NULL)
    ),
    CONSTRAINT jobs_cancellation_shape CHECK (
        cancel_requested_at IS NULL OR state IN ('running', 'cancelled')
    ),
    CONSTRAINT jobs_progress_object CHECK (
        jsonb_typeof(progress) = 'object' AND octet_length(progress::text) <= 65536
    ),
    CONSTRAINT jobs_result_document CHECK (
        result IS NULL OR octet_length(result::text) <= 1048576
    ),
    CONSTRAINT jobs_error_code_format CHECK (
        last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT jobs_error_message_size CHECK (
        last_error_message IS NULL OR length(last_error_message) <= 2048
    )
);

CREATE UNIQUE INDEX jobs_idempotency_key_unique
    ON carlina.jobs (idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE INDEX jobs_claim_order
    ON carlina.jobs (queue, priority DESC, available_at, created_at, job_id)
    WHERE state = 'queued';

CREATE INDEX jobs_expired_leases
    ON carlina.jobs (lease_expires_at, job_id)
    WHERE state = 'running';

CREATE INDEX jobs_state_updated
    ON carlina.jobs (state, updated_at DESC, job_id);

CREATE TABLE carlina.job_attempts (
    job_id uuid NOT NULL REFERENCES carlina.jobs (job_id) ON DELETE CASCADE,
    attempt_number smallint NOT NULL,
    worker_id text NOT NULL,
    lease_token uuid NOT NULL,
    status text NOT NULL DEFAULT 'running',
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_heartbeat_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    error_code text,
    error_message text,
    PRIMARY KEY (job_id, attempt_number),
    UNIQUE (lease_token),
    CONSTRAINT job_attempts_number_positive CHECK (attempt_number BETWEEN 1 AND 100),
    CONSTRAINT job_attempts_worker_format CHECK (
        worker_id = btrim(worker_id) AND length(worker_id) BETWEEN 1 AND 200
    ),
    CONSTRAINT job_attempts_status_value CHECK (
        status IN ('running', 'succeeded', 'retryable', 'failed', 'cancelled', 'lease_expired')
    ),
    CONSTRAINT job_attempts_status_shape CHECK (
        (status = 'running' AND finished_at IS NULL)
        OR (status <> 'running' AND finished_at IS NOT NULL)
    ),
    CONSTRAINT job_attempts_error_code_format CHECK (
        error_code IS NULL OR error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT job_attempts_error_message_size CHECK (
        error_message IS NULL OR length(error_message) <= 2048
    )
);

CREATE INDEX job_attempts_status_started
    ON carlina.job_attempts (status, started_at, job_id);

CREATE TABLE carlina.outbox (
    event_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    topic text NOT NULL,
    aggregate_type text NOT NULL,
    aggregate_id text NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    idempotency_key text,
    state text NOT NULL DEFAULT 'pending',
    max_attempts smallint NOT NULL DEFAULT 10,
    attempt_count smallint NOT NULL DEFAULT 0,
    available_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_owner text,
    lease_token uuid,
    lease_expires_at timestamptz,
    last_error_code text,
    last_error_message text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    published_at timestamptz,
    dead_at timestamptz,
    CONSTRAINT outbox_topic_format CHECK (topic ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT outbox_aggregate_type_format CHECK (
        aggregate_type ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT outbox_aggregate_id_format CHECK (
        aggregate_id = btrim(aggregate_id) AND length(aggregate_id) BETWEEN 1 AND 512
    ),
    CONSTRAINT outbox_payload_object CHECK (
        jsonb_typeof(payload) = 'object' AND octet_length(payload::text) <= 1048576
    ),
    CONSTRAINT outbox_idempotency_key_format CHECK (
        idempotency_key IS NULL OR (
            idempotency_key = btrim(idempotency_key)
            AND length(idempotency_key) BETWEEN 1 AND 512
        )
    ),
    CONSTRAINT outbox_state_value CHECK (
        state IN ('pending', 'leased', 'published', 'dead')
    ),
    CONSTRAINT outbox_attempt_bounds CHECK (
        max_attempts BETWEEN 1 AND 100
        AND attempt_count BETWEEN 0 AND max_attempts
    ),
    CONSTRAINT outbox_lease_shape CHECK (
        (state = 'leased'
            AND lease_owner IS NOT NULL
            AND lease_token IS NOT NULL
            AND lease_expires_at IS NOT NULL
            AND published_at IS NULL
            AND dead_at IS NULL)
        OR
        (state = 'pending'
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND published_at IS NULL
            AND dead_at IS NULL)
        OR
        (state = 'published'
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND published_at IS NOT NULL
            AND dead_at IS NULL)
        OR
        (state = 'dead'
            AND lease_owner IS NULL
            AND lease_token IS NULL
            AND lease_expires_at IS NULL
            AND published_at IS NULL
            AND dead_at IS NOT NULL)
    ),
    CONSTRAINT outbox_error_code_format CHECK (
        last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT outbox_error_message_size CHECK (
        last_error_message IS NULL OR length(last_error_message) <= 2048
    )
);

CREATE UNIQUE INDEX outbox_idempotency_key_unique
    ON carlina.outbox (idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE INDEX outbox_dispatch_order
    ON carlina.outbox (available_at, created_at, event_id)
    WHERE state = 'pending';

CREATE INDEX outbox_expired_leases
    ON carlina.outbox (lease_expires_at, event_id)
    WHERE state = 'leased';

CREATE INDEX outbox_state_updated
    ON carlina.outbox (state, updated_at DESC, event_id);

COMMENT ON TABLE carlina.jobs IS
    'Durable PostgreSQL work queue with fenced leases, cancellation, and bounded retries';
COMMENT ON TABLE carlina.job_attempts IS
    'Immutable attempt identities and terminal facts for durable jobs';
COMMENT ON TABLE carlina.outbox IS
    'Transactional events awaiting leased publication to internal or external consumers';
