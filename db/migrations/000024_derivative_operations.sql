-- Policy-v2 automatic rendering is one revision-scoped operation with an
-- ordered set of independently publishable derivative members. Legacy and
-- exact one-target requests retain their existing derivative/job shape.
CREATE TABLE carlina.derivative_operations (
    operation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    policy_id uuid NOT NULL,
    policy_version smallint NOT NULL,
    policy_definition_digest character(64) NOT NULL,
    plan_digest character(64) NOT NULL,
    render_contract text NOT NULL,
    source_focal_revision bigint NOT NULL,
    source_blob_id uuid NOT NULL,
    source_sha256 character(64) NOT NULL,
    generation integer NOT NULL,
    memory_mib integer NOT NULL,
    target_count smallint NOT NULL,
    job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs (job_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_operations_revision_asset_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT derivative_operations_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT derivative_operations_source_blob_library_fk
        FOREIGN KEY (source_blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT derivative_operations_policy_digest_fk
        FOREIGN KEY (policy_id, policy_definition_digest)
        REFERENCES carlina.derivative_policies (policy_id, definition_digest),
    CONSTRAINT derivative_operations_policy_v2 CHECK (policy_version = 2),
    CONSTRAINT derivative_operations_plan_digest_format CHECK (
        plan_digest ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT derivative_operations_render_contract_format CHECK (
        render_contract ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT derivative_operations_focal_revision_positive CHECK (
        source_focal_revision > 0
    ),
    CONSTRAINT derivative_operations_source_digest_format CHECK (
        source_sha256 ~ '^[0-9a-f]{64}$'
    ),
    CONSTRAINT derivative_operations_generation_positive CHECK (generation > 0),
    CONSTRAINT derivative_operations_memory_bounds CHECK (
        memory_mib BETWEEN 512 AND 2560
    ),
    CONSTRAINT derivative_operations_target_count_bounds CHECK (
        target_count BETWEEN 1 AND 21
    ),
    UNIQUE (operation_id, revision_id, asset_id, library_id),
    UNIQUE (revision_id, policy_id, plan_digest, generation)
);

ALTER TABLE carlina.derivatives
    ALTER COLUMN job_id DROP NOT NULL,
    ADD COLUMN operation_id uuid,
    ADD COLUMN ordinal smallint,
    ADD COLUMN service_level text,
    ADD CONSTRAINT derivatives_operation_identity_fk
        FOREIGN KEY (operation_id, revision_id, asset_id, library_id)
        REFERENCES carlina.derivative_operations (operation_id, revision_id, asset_id, library_id),
    ADD CONSTRAINT derivatives_operation_ordinal_unique UNIQUE (operation_id, ordinal),
    ADD CONSTRAINT derivatives_work_shape CHECK (
        (job_id IS NOT NULL
            AND operation_id IS NULL AND ordinal IS NULL AND service_level IS NULL)
        OR
        (job_id IS NULL
            AND operation_id IS NOT NULL
            AND ordinal BETWEEN 0 AND 20
            AND service_level IN ('immediate_catalogue', 'browsing', 'rich_background'))
    );

CREATE INDEX derivative_operations_revision_created
    ON carlina.derivative_operations (revision_id, created_at DESC, operation_id);

COMMENT ON TABLE carlina.derivative_operations IS
    'One v2 automatic parent job per exact ordered planned derivative set; members publish durably and independently';
