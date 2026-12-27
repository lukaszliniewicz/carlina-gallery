-- Keep v2 planner semantics beside the released v1 rows. This sidecar is one
-- immutable, typed definition per policy root; it does not reinterpret or
-- mutate any installed v1 policy.
ALTER TABLE carlina.derivative_policies
    ADD CONSTRAINT derivative_policies_policy_digest_unique UNIQUE (policy_id, definition_digest);

CREATE TABLE carlina.derivative_policy_v2_definitions (
    policy_id uuid PRIMARY KEY REFERENCES carlina.derivative_policies (policy_id),
    selection_mode text NOT NULL,
    preferred_format text NOT NULL,
    catalogue_format text NOT NULL,
    jpeg_compatibility text NOT NULL,
    prewarm_browsing boolean NOT NULL,
    prewarm_full_screen boolean NOT NULL,
    fallback_formats text NOT NULL,
    quality text NOT NULL,
    definition jsonb NOT NULL,
    canonical_definition text NOT NULL,
    definition_digest character(64) NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_policy_v2_mode_value CHECK (
        selection_mode IN ('recommended', 'advanced')
    ),
    CONSTRAINT derivative_policy_v2_preferred_format_value CHECK (
        preferred_format IN ('jxl', 'avif', 'jpeg')
    ),
    CONSTRAINT derivative_policy_v2_catalogue_format_value CHECK (
        catalogue_format IN ('jxl', 'avif', 'jpeg')
    ),
    CONSTRAINT derivative_policy_v2_jpeg_compatibility_value CHECK (
        jpeg_compatibility IN ('catalogue', 'on_demand')
    ),
    CONSTRAINT derivative_policy_v2_fallbacks_canonical CHECK (
        fallback_formats IN ('', 'jxl', 'avif', 'jpeg', 'jxl,avif', 'jxl,jpeg', 'avif,jpeg')
    ),
    CONSTRAINT derivative_policy_v2_quality_value CHECK (
        quality IN ('balanced', 'maximum')
    ),
    CONSTRAINT derivative_policy_v2_fullscreen_requires_browsing CHECK (
        NOT prewarm_full_screen OR prewarm_browsing
    ),
    CONSTRAINT derivative_policy_v2_recommended_shape CHECK (
        selection_mode <> 'recommended' OR (
            preferred_format = 'avif' AND catalogue_format = 'jpeg' AND
            jpeg_compatibility = 'catalogue' AND prewarm_browsing AND
            NOT prewarm_full_screen AND fallback_formats = 'jpeg' AND quality = 'balanced'
        )
    ),
    CONSTRAINT derivative_policy_v2_advanced_catalogue_shape CHECK (
        selection_mode <> 'advanced' OR catalogue_format = preferred_format
    ),
    CONSTRAINT derivative_policy_v2_non_jpeg_fallback CHECK (
        preferred_format = 'jpeg' OR fallback_formats IN ('jpeg', 'jxl,jpeg', 'avif,jpeg')
    ),
    CONSTRAINT derivative_policy_v2_definition_size CHECK (
        length(canonical_definition) BETWEEN 1 AND 16384
    ),
    CONSTRAINT derivative_policy_v2_root_digest_fk
        FOREIGN KEY (policy_id, definition_digest)
        REFERENCES carlina.derivative_policies (policy_id, definition_digest),
    CONSTRAINT derivative_policy_v2_definition_json CHECK (
        definition = canonical_definition::jsonb
    ),
    CONSTRAINT derivative_policy_v2_definition_version CHECK (
        definition ->> 'version' = '2'
    ),
    CONSTRAINT derivative_policy_v2_render_contract CHECK (
        definition ->> 'render_contract' = 'libvips-v1'
    ),
    CONSTRAINT derivative_policy_v2_definition_fields CHECK (
        definition ->> 'mode' = selection_mode AND
        definition ->> 'preferred_format' = preferred_format AND
        definition ->> 'catalogue_format' = catalogue_format AND
        definition ->> 'jpeg_compatibility' = jpeg_compatibility AND
        definition ->> 'prewarm_browsing' = prewarm_browsing::text AND
        definition ->> 'prewarm_full_screen' = prewarm_full_screen::text AND
        definition ->> 'quality' = quality AND
        jsonb_typeof(definition -> 'recipes') = 'array' AND
        jsonb_typeof(definition -> 'formats') = 'array' AND
        jsonb_typeof(definition -> 'variants') = 'array' AND
        jsonb_array_length(definition -> 'recipes') = 7 AND
        jsonb_array_length(definition -> 'formats') = 3 AND
        jsonb_array_length(definition -> 'variants') = 21 AND
        definition -> 'fallback_formats' = CASE fallback_formats
            WHEN '' THEN '[]'::jsonb
            WHEN 'jxl' THEN '["jxl"]'::jsonb
            WHEN 'avif' THEN '["avif"]'::jsonb
            WHEN 'jpeg' THEN '["jpeg"]'::jsonb
            WHEN 'jxl,avif' THEN '["jxl", "avif"]'::jsonb
            WHEN 'jxl,jpeg' THEN '["jxl", "jpeg"]'::jsonb
            ELSE '["avif", "jpeg"]'::jsonb
        END
    )
);

CREATE TRIGGER derivative_policy_v2_definitions_immutable
    BEFORE UPDATE OR DELETE ON carlina.derivative_policy_v2_definitions
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();

COMMENT ON TABLE carlina.derivative_policy_v2_definitions IS
    'Immutable typed source-aware derivative-policy v2 sidecars; v1 roots remain unchanged';
