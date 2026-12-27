ALTER TABLE carlina.assets
    ADD COLUMN focal_x double precision NOT NULL DEFAULT 0.5,
    ADD COLUMN focal_y double precision NOT NULL DEFAULT 0.5,
    ADD COLUMN focal_revision bigint NOT NULL DEFAULT 1,
    ADD CONSTRAINT assets_focal_x_bounds CHECK (focal_x >= 0 AND focal_x <= 1),
    ADD CONSTRAINT assets_focal_y_bounds CHECK (focal_y >= 0 AND focal_y <= 1),
    ADD CONSTRAINT assets_focal_revision_positive CHECK (focal_revision > 0);

CREATE TABLE carlina.derivative_policies (
    policy_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    policy_key text NOT NULL,
    version integer NOT NULL,
    name text NOT NULL,
    definition_digest character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_policies_key_format CHECK (
        policy_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT derivative_policies_version_positive CHECK (version > 0),
    CONSTRAINT derivative_policies_name_format CHECK (
        name = btrim(name) AND length(name) BETWEEN 1 AND 200
    ),
    CONSTRAINT derivative_policies_digest_format CHECK (
        definition_digest ~ '^[0-9a-f]{64}$'
    ),
    UNIQUE (policy_key, version),
    UNIQUE (definition_digest)
);

CREATE TABLE carlina.derivative_recipes (
    recipe_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    policy_id uuid NOT NULL REFERENCES carlina.derivative_policies (policy_id),
    recipe_key text NOT NULL,
    width integer NOT NULL,
    height integer NOT NULL,
    fit text NOT NULL,
    allow_upscale boolean NOT NULL DEFAULT false,
    sort_order smallint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_recipes_key_format CHECK (
        recipe_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT derivative_recipes_dimensions_bounds CHECK (
        width BETWEEN 1 AND 16384 AND height BETWEEN 1 AND 16384
    ),
    CONSTRAINT derivative_recipes_fit_value CHECK (fit IN ('contain', 'cover')),
    CONSTRAINT derivative_recipes_sort_order_bounds CHECK (sort_order BETWEEN 0 AND 32767),
    UNIQUE (policy_id, recipe_key),
    UNIQUE (recipe_id, policy_id)
);

CREATE TABLE carlina.derivative_formats (
    format_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    policy_id uuid NOT NULL REFERENCES carlina.derivative_policies (policy_id),
    format_key text NOT NULL,
    media_type text NOT NULL,
    file_extension text NOT NULL,
    quality smallint NOT NULL,
    effort smallint,
    lossless boolean NOT NULL DEFAULT false,
    progressive boolean NOT NULL DEFAULT false,
    sort_order smallint NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_formats_key_format CHECK (
        format_key ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT derivative_formats_media_type_format CHECK (
        media_type ~ '^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$'
    ),
    CONSTRAINT derivative_formats_extension_format CHECK (
        file_extension ~ '^[a-z0-9]{1,10}$'
    ),
    CONSTRAINT derivative_formats_quality_bounds CHECK (quality BETWEEN 1 AND 100),
    CONSTRAINT derivative_formats_effort_bounds CHECK (effort IS NULL OR effort BETWEEN 0 AND 10),
    CONSTRAINT derivative_formats_sort_order_bounds CHECK (sort_order BETWEEN 0 AND 32767),
    UNIQUE (policy_id, format_key),
    UNIQUE (format_id, policy_id),
    UNIQUE (policy_id, media_type)
);

CREATE TABLE carlina.derivative_variants (
    variant_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    policy_id uuid NOT NULL REFERENCES carlina.derivative_policies (policy_id),
    recipe_id uuid NOT NULL,
    format_id uuid NOT NULL,
    generation_mode text NOT NULL,
    priority smallint NOT NULL DEFAULT 0,
    generator_contract text NOT NULL DEFAULT 'libvips-v1',
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_variants_recipe_policy_fk
        FOREIGN KEY (recipe_id, policy_id)
        REFERENCES carlina.derivative_recipes (recipe_id, policy_id),
    CONSTRAINT derivative_variants_format_policy_fk
        FOREIGN KEY (format_id, policy_id)
        REFERENCES carlina.derivative_formats (format_id, policy_id),
    CONSTRAINT derivative_variants_generation_value CHECK (
        generation_mode IN ('eager', 'background', 'lazy', 'on_demand')
    ),
    CONSTRAINT derivative_variants_contract_format CHECK (
        generator_contract ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    UNIQUE (recipe_id, format_id),
    UNIQUE (variant_id, policy_id)
);

INSERT INTO carlina.derivative_policies (
    policy_id, policy_key, version, name, definition_digest
)
VALUES (
    'ca710000-0000-4000-8000-000000000001',
    'balanced',
    1,
    'Balanced',
    '75a18069511272074bdefb7d6c7462873946b9a4f27433f239ab7ed020cdaf53'
);

INSERT INTO carlina.derivative_recipes (
    recipe_id, policy_id, recipe_key, width, height, fit, allow_upscale, sort_order
)
VALUES
    ('ca710001-0000-4000-8000-000000000001', 'ca710000-0000-4000-8000-000000000001', 'micro',      96,   96, 'cover',   false, 10),
    ('ca710001-0000-4000-8000-000000000002', 'ca710000-0000-4000-8000-000000000001', 'dense',      320,  320, 'cover',   false, 20),
    ('ca710001-0000-4000-8000-000000000003', 'ca710000-0000-4000-8000-000000000001', 'catalogue',  768,  768, 'contain', false, 30),
    ('ca710001-0000-4000-8000-000000000004', 'ca710000-0000-4000-8000-000000000001', 'tile',       768,  768, 'cover',   false, 40),
    ('ca710001-0000-4000-8000-000000000005', 'ca710000-0000-4000-8000-000000000001', 'screen',    1440, 1440, 'contain', false, 50),
    ('ca710001-0000-4000-8000-000000000006', 'ca710000-0000-4000-8000-000000000001', 'lightbox',  2560, 2560, 'contain', false, 60),
    ('ca710001-0000-4000-8000-000000000007', 'ca710000-0000-4000-8000-000000000001', 'zoom',      4096, 4096, 'contain', false, 70);

INSERT INTO carlina.derivative_formats (
    format_id, policy_id, format_key, media_type, file_extension,
    quality, effort, lossless, progressive, sort_order
)
VALUES
    ('ca710002-0000-4000-8000-000000000001', 'ca710000-0000-4000-8000-000000000001', 'jxl',  'image/jxl',  'jxl', 88, 7, false, false, 10),
    ('ca710002-0000-4000-8000-000000000002', 'ca710000-0000-4000-8000-000000000001', 'avif', 'image/avif', 'avif', 55, 6, false, false, 20),
    ('ca710002-0000-4000-8000-000000000003', 'ca710000-0000-4000-8000-000000000001', 'jpeg', 'image/jpeg', 'jpg', 88, NULL, false, true, 30);

INSERT INTO carlina.derivative_variants (
    policy_id, recipe_id, format_id, generation_mode, priority
)
SELECT
    recipe.policy_id,
    recipe.recipe_id,
    format.format_id,
    CASE
        WHEN recipe.recipe_key IN ('micro', 'dense', 'catalogue') THEN 'eager'
        WHEN recipe.recipe_key = 'tile' AND format.format_key IN ('jxl', 'avif') THEN 'background'
        WHEN recipe.recipe_key IN ('screen', 'lightbox') AND format.format_key IN ('jxl', 'avif') THEN 'lazy'
        ELSE 'on_demand'
    END,
    CASE recipe.recipe_key
        WHEN 'micro' THEN 30
        WHEN 'dense' THEN 25
        WHEN 'catalogue' THEN 20
        WHEN 'tile' THEN 5
        ELSE 0
    END
FROM carlina.derivative_recipes AS recipe
CROSS JOIN carlina.derivative_formats AS format
WHERE recipe.policy_id = 'ca710000-0000-4000-8000-000000000001'
  AND format.policy_id = recipe.policy_id;

ALTER TABLE carlina.libraries
    ADD COLUMN derivative_policy_id uuid
        DEFAULT 'ca710000-0000-4000-8000-000000000001'
        REFERENCES carlina.derivative_policies (policy_id);

UPDATE carlina.libraries
SET derivative_policy_id = 'ca710000-0000-4000-8000-000000000001'
WHERE derivative_policy_id IS NULL;

ALTER TABLE carlina.libraries
    ALTER COLUMN derivative_policy_id SET NOT NULL;

CREATE TABLE carlina.derivatives (
    derivative_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    revision_id uuid NOT NULL,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    variant_id uuid NOT NULL REFERENCES carlina.derivative_variants (variant_id),
    generation integer NOT NULL DEFAULT 1,
    source_focal_revision bigint NOT NULL,
    job_id uuid NOT NULL REFERENCES carlina.jobs (job_id),
    blob_id uuid,
    output_width integer,
    output_height integer,
    encoder text,
    encoder_version text,
    color_profile_sha256 character(64),
    completed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivatives_revision_asset_fk
        FOREIGN KEY (asset_id, revision_id)
        REFERENCES carlina.asset_revisions (asset_id, revision_id),
    CONSTRAINT derivatives_revision_library_fk
        FOREIGN KEY (revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT derivatives_blob_library_fk
        FOREIGN KEY (blob_id, library_id)
        REFERENCES carlina.blobs (blob_id, library_id),
    CONSTRAINT derivatives_generation_positive CHECK (generation > 0),
    CONSTRAINT derivatives_focal_revision_positive CHECK (source_focal_revision > 0),
    CONSTRAINT derivatives_artifact_shape CHECK (
        (blob_id IS NULL
            AND output_width IS NULL AND output_height IS NULL
            AND encoder IS NULL AND encoder_version IS NULL
            AND color_profile_sha256 IS NULL AND completed_at IS NULL)
        OR
        (blob_id IS NOT NULL
            AND output_width > 0 AND output_height > 0
            AND encoder ~ '^[a-z][a-z0-9._-]{0,99}$'
            AND encoder_version = btrim(encoder_version)
            AND length(encoder_version) BETWEEN 1 AND 200
            AND color_profile_sha256 ~ '^[0-9a-f]{64}$'
            AND completed_at IS NOT NULL)
    ),
    UNIQUE (revision_id, variant_id, generation),
    UNIQUE (job_id)
);

CREATE INDEX derivatives_revision_ready
    ON carlina.derivatives (revision_id, variant_id, completed_at DESC)
    WHERE blob_id IS NOT NULL;

CREATE INDEX derivatives_library_created
    ON carlina.derivatives (library_id, created_at DESC, derivative_id);

CREATE FUNCTION carlina.reject_derivative_definition_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'derivative policy definitions are immutable; create a new policy version'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER derivative_policies_immutable
    BEFORE UPDATE OR DELETE ON carlina.derivative_policies
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();

CREATE TRIGGER derivative_recipes_immutable
    BEFORE UPDATE OR DELETE ON carlina.derivative_recipes
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();

CREATE TRIGGER derivative_formats_immutable
    BEFORE UPDATE OR DELETE ON carlina.derivative_formats
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();

CREATE TRIGGER derivative_variants_immutable
    BEFORE UPDATE OR DELETE ON carlina.derivative_variants
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();

-- Upgrade work is represented by one bounded, resumable job per configured
-- library. The worker pages current ready revisions and creates exact variant
-- jobs transactionally, avoiding an unbounded migration-time fan-out for a
-- large existing catalogue.
INSERT INTO carlina.jobs (
    queue, kind, payload, priority, idempotency_key, max_attempts
)
SELECT
    'media',
    'media.derivative_backfill',
    jsonb_build_object(
        'library_id', library.library_id::text,
        'policy_id', library.derivative_policy_id::text,
        'after_revision_id', ''
    ),
    -10,
    'media.derivative_backfill:' || library.library_id::text || ':' ||
        library.derivative_policy_id::text || ':start',
    5
FROM carlina.libraries AS library
WHERE library.derivative_store_id IS NOT NULL;

COMMENT ON TABLE carlina.derivative_policies IS
    'Immutable, versioned derivative policy roots; libraries select one version explicitly';
COMMENT ON TABLE carlina.derivative_recipes IS
    'Immutable semantic size and fit recipes with focal cover behavior and no-upscale policy';
COMMENT ON TABLE carlina.derivative_formats IS
    'Immutable typed codec settings for JPEG XL, AVIF, and JPEG output';
COMMENT ON TABLE carlina.derivative_variants IS
    'Immutable recipe/format combinations and their durable generation timing';
COMMENT ON TABLE carlina.derivatives IS
    'Durable derivative attempts; completed rows bind verified immutable blobs to exact encoder facts';
