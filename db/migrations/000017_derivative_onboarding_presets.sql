-- Seed the immutable v1 derivative policies selectable during first-library
-- onboarding. Each definition_digest is SHA-256 over the exact UTF-8 bytes,
-- without a BOM or trailing newline, of this ASCII serialization:
--
-- derivative-policy/v1|key=<key>|version=1|name=<name>|recipes=<recipes>|formats=<formats>|variants=<variants>
--
-- Recipe fields are key:width:height:fit:allow_upscale:sort_order and format
-- fields are key:media_type:file_extension:quality:effort:lossless:progressive:sort_order.
-- The fields within each list are comma-separated and sorted by sort_order.
-- Variant fields are format_key.recipe_key:generation_mode, ordered by recipe
-- sort_order then format sort_order. Booleans are lowercase and NULL effort is
-- the literal `null`. All values above come from the fixed rows below.
INSERT INTO carlina.derivative_policies (
    policy_id, policy_key, version, name, definition_digest
)
VALUES
    ('ca710101-0000-4000-8000-000000000001', 'storage_saver', 1, 'Storage saver',
        '88bd97b1fc31a832c573b4b35c8d003489b5ddacfce9048aa3ad5c6006bfa0a4'),
    ('ca710102-0000-4000-8000-000000000001', 'jxl_first', 1, 'JXL first',
        '166eaf41ce8a597ecd32d49f7732467968bb9676cab04561fb8af78e5ac91388'),
    ('ca710103-0000-4000-8000-000000000001', 'maximum_quality', 1, 'Maximum quality',
        '3805b062da4f1f7e0d06f5c722979b2657d238a3be2800d4a064882b60a990e9');

-- Slots form deterministic UUIDs: ca7110PP-...-RRRRRRRRRRRR, where PP is
-- the policy slot and R is the named recipe's sort slot.
WITH policy_slots (policy_key, policy_slot) AS (
    VALUES
        ('storage_saver', 1),
        ('jxl_first', 2),
        ('maximum_quality', 3)
), recipe_specs (recipe_key, width, height, fit, allow_upscale, sort_order, recipe_slot) AS (
    VALUES
        ('micro',      96,   96, 'cover',   false, 10, 1),
        ('dense',      320,  320, 'cover',   false, 20, 2),
        ('catalogue',  768,  768, 'contain', false, 30, 3),
        ('tile',       768,  768, 'cover',   false, 40, 4),
        ('screen',    1440, 1440, 'contain', false, 50, 5),
        ('lightbox',  2560, 2560, 'contain', false, 60, 6),
        ('zoom',      4096, 4096, 'contain', false, 70, 7)
)
INSERT INTO carlina.derivative_recipes (
    recipe_id, policy_id, recipe_key, width, height, fit, allow_upscale, sort_order
)
SELECT
    ('ca7110' || lpad(policy_slots.policy_slot::text, 2, '0') ||
        '-0000-4000-8000-' || lpad(recipe_specs.recipe_slot::text, 12, '0'))::uuid,
    policy.policy_id,
    recipe_specs.recipe_key,
    recipe_specs.width,
    recipe_specs.height,
    recipe_specs.fit,
    recipe_specs.allow_upscale,
    recipe_specs.sort_order
FROM policy_slots
JOIN carlina.derivative_policies AS policy
  ON policy.policy_key = policy_slots.policy_key AND policy.version = 1
CROSS JOIN recipe_specs;

-- Slots form deterministic UUIDs: ca7120PP-...-FFFFFFFFFFFF, where PP is
-- the policy slot and F is the codec sort slot. Maximum-quality settings are
-- deliberately bounded: JXL 95/effort 9, AVIF 70/effort 8, JPEG 95.
WITH policy_slots (policy_key, policy_slot) AS (
    VALUES
        ('storage_saver', 1),
        ('jxl_first', 2),
        ('maximum_quality', 3)
), format_specs (
    policy_key, format_key, media_type, file_extension, quality, effort,
    lossless, progressive, sort_order, format_slot
) AS (
    VALUES
        ('storage_saver', 'jxl',  'image/jxl',  'jxl', 75, 6,    false, false, 10, 1),
        ('storage_saver', 'avif', 'image/avif', 'avif', 45, 5,    false, false, 20, 2),
        ('storage_saver', 'jpeg', 'image/jpeg', 'jpg', 80, NULL, false, true,  30, 3),
        ('jxl_first', 'jxl',      'image/jxl',  'jxl', 90, 8,    false, false, 10, 1),
        ('jxl_first', 'avif',     'image/avif', 'avif', 55, 6,    false, false, 20, 2),
        ('jxl_first', 'jpeg',     'image/jpeg', 'jpg', 88, NULL, false, true,  30, 3),
        ('maximum_quality', 'jxl',  'image/jxl',  'jxl', 95, 9,    false, false, 10, 1),
        ('maximum_quality', 'avif', 'image/avif', 'avif', 70, 8,    false, false, 20, 2),
        ('maximum_quality', 'jpeg', 'image/jpeg', 'jpg', 95, NULL, false, true,  30, 3)
)
INSERT INTO carlina.derivative_formats (
    format_id, policy_id, format_key, media_type, file_extension,
    quality, effort, lossless, progressive, sort_order
)
SELECT
    ('ca7120' || lpad(policy_slots.policy_slot::text, 2, '0') ||
        '-0000-4000-8000-' || lpad(format_specs.format_slot::text, 12, '0'))::uuid,
    policy.policy_id,
    format_specs.format_key,
    format_specs.media_type,
    format_specs.file_extension,
    format_specs.quality,
    format_specs.effort,
    format_specs.lossless,
    format_specs.progressive,
    format_specs.sort_order
FROM format_specs
JOIN policy_slots ON policy_slots.policy_key = format_specs.policy_key
JOIN carlina.derivative_policies AS policy
  ON policy.policy_key = format_specs.policy_key AND policy.version = 1;

INSERT INTO carlina.derivative_variants (
    policy_id, recipe_id, format_id, generation_mode, priority
)
SELECT
    policy.policy_id,
    recipe.recipe_id,
    format.format_id,
    CASE
        WHEN policy.policy_key = 'storage_saver'
            AND recipe.recipe_key IN ('micro', 'dense', 'catalogue')
            AND format.format_key = 'jpeg' THEN 'eager'
        WHEN policy.policy_key = 'jxl_first'
            AND recipe.recipe_key IN ('micro', 'dense', 'catalogue')
            AND format.format_key IN ('jxl', 'jpeg') THEN 'eager'
        WHEN policy.policy_key = 'jxl_first'
            AND recipe.recipe_key IN ('tile', 'screen', 'lightbox')
            AND format.format_key = 'jxl' THEN 'background'
        WHEN policy.policy_key = 'maximum_quality'
            AND recipe.recipe_key IN ('micro', 'dense', 'catalogue') THEN 'eager'
        WHEN policy.policy_key = 'maximum_quality'
            AND recipe.recipe_key IN ('tile', 'screen', 'lightbox') THEN 'background'
        WHEN policy.policy_key = 'maximum_quality'
            AND recipe.recipe_key = 'zoom' THEN 'lazy'
        ELSE 'on_demand'
    END,
    CASE recipe.recipe_key
        WHEN 'micro' THEN 30
        WHEN 'dense' THEN 25
        WHEN 'catalogue' THEN 20
        WHEN 'tile' THEN 5
        ELSE 0
    END
FROM carlina.derivative_policies AS policy
JOIN carlina.derivative_recipes AS recipe ON recipe.policy_id = policy.policy_id
JOIN carlina.derivative_formats AS format ON format.policy_id = policy.policy_id
WHERE policy.version = 1
  AND policy.policy_key IN ('storage_saver', 'jxl_first', 'maximum_quality');
