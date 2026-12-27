CREATE TABLE carlina.source_input_budgets (
    store_id uuid PRIMARY KEY REFERENCES carlina.stores (store_id),
    byte_limit bigint NOT NULL,
    object_limit integer NOT NULL,
    idle_seconds integer NOT NULL,
    CONSTRAINT source_input_budgets_byte_limit_positive CHECK (byte_limit > 0),
    CONSTRAINT source_input_budgets_object_limit_bounds CHECK (object_limit BETWEEN 1 AND 256),
    CONSTRAINT source_input_budgets_idle_seconds_bounds CHECK (idle_seconds BETWEEN 1 AND 600)
);

CREATE TABLE carlina.source_input_reservations (
    input_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    store_id uuid NOT NULL REFERENCES carlina.source_input_budgets (store_id),
    producer_job_id uuid NOT NULL REFERENCES carlina.jobs (job_id),
    producer_lease_token uuid NOT NULL,
    producer_lease_owner text NOT NULL,
    reserved_bytes bigint NOT NULL,
    object_key text NOT NULL,
    state text NOT NULL DEFAULT 'staging',
    sha256 text,
    ready_at timestamptz,
    last_used_at timestamptz,
    reclaim_token uuid,
    reclaim_expires_at timestamptz,
    CONSTRAINT source_input_reservations_producer_unique
        UNIQUE (producer_job_id, producer_lease_token),
    CONSTRAINT source_input_reservations_store_key_unique
        UNIQUE (store_id, object_key),
    CONSTRAINT source_input_reservations_owner_format CHECK (
        producer_lease_owner = btrim(producer_lease_owner)
        AND length(producer_lease_owner) BETWEEN 1 AND 200
    ),
    CONSTRAINT source_input_reservations_bytes_positive CHECK (reserved_bytes > 0),
    CONSTRAINT source_input_reservations_object_key_canonical CHECK (
        object_key = 'inputs/' || input_id::text || '/original'
    ),
    CONSTRAINT source_input_reservations_state_value CHECK (
        state IN ('staging', 'ready', 'reclaiming')
    ),
    CONSTRAINT source_input_reservations_sha256_format CHECK (
        sha256 IS NULL OR sha256 ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT source_input_reservations_reclaim_shape CHECK (
        (state = 'reclaiming' AND reclaim_token IS NOT NULL AND reclaim_expires_at IS NOT NULL)
        OR (state <> 'reclaiming' AND reclaim_token IS NULL AND reclaim_expires_at IS NULL)
    ),
    CONSTRAINT source_input_reservations_content_shape CHECK (
        (
            state = 'staging'
            AND sha256 IS NULL AND ready_at IS NULL AND last_used_at IS NULL
        )
        OR (
            state = 'ready'
            AND sha256 IS NOT NULL AND ready_at IS NOT NULL
        )
        OR (
            state = 'reclaiming'
            AND (
                (sha256 IS NULL AND ready_at IS NULL AND last_used_at IS NULL)
                OR (sha256 IS NOT NULL AND ready_at IS NOT NULL)
            )
        )
    )
);

CREATE INDEX source_input_reservations_store_state_ready
    ON carlina.source_input_reservations (store_id, state, ready_at, last_used_at, input_id);

CREATE INDEX source_input_reservations_reclaim_expiry
    ON carlina.source_input_reservations (store_id, reclaim_expires_at, input_id)
    WHERE state = 'reclaiming';

CREATE TABLE carlina.source_input_holds (
    hold_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    input_id uuid NOT NULL REFERENCES carlina.source_input_reservations (input_id) ON DELETE CASCADE,
    job_id uuid NOT NULL REFERENCES carlina.jobs (job_id),
    lease_token uuid NOT NULL,
    lease_owner text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_input_holds_identity_unique UNIQUE (input_id, job_id, lease_token),
    CONSTRAINT source_input_holds_owner_format CHECK (
        lease_owner = btrim(lease_owner) AND length(lease_owner) BETWEEN 1 AND 200
    )
);

COMMENT ON TABLE carlina.source_input_budgets IS
    'Immutable first-use finite byte, object, and idle bounds for one local source-input store';
COMMENT ON TABLE carlina.source_input_reservations IS
    'Lease-owned temporary source inputs; capacity remains charged through exact external deletion';
COMMENT ON TABLE carlina.source_input_holds IS
    'Lease-owned active consumers of ready temporary source inputs';
