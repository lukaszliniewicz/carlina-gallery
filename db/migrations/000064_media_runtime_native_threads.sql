-- Seal libvips' per-process native thread pool into the immutable media
-- runtime profile. Version-one facts remain historical and self-verifying;
-- only version two is accepted by the current worker and validation command.

CREATE FUNCTION carlina.media_runtime_profile_digest_v2(
    stack_identity text,
    maximum_inspection_source_bytes bigint,
    maximum_source_pixels bigint,
    maximum_source_dimension integer,
    maximum_derivative_bytes bigint,
    maximum_decode_bytes bigint,
    maximum_active_media_jobs integer,
    maximum_native_threads_per_job integer,
    inspection_decode_reservation_bytes bigint
) RETURNS character(64)
LANGUAGE sql
IMMUTABLE STRICT PARALLEL SAFE
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.media-runtime-profile.v2' || E'\n' || stack_identity || E'\n' ||
        maximum_inspection_source_bytes::text || E'\n' || maximum_source_pixels::text || E'\n' ||
        maximum_source_dimension::text || E'\n' || maximum_derivative_bytes::text || E'\n' ||
        maximum_decode_bytes::text || E'\n' || maximum_active_media_jobs::text || E'\n' ||
        maximum_native_threads_per_job::text || E'\n' || inspection_decode_reservation_bytes::text,
        'UTF8')), 'hex')::character(64)
$$;

CREATE FUNCTION carlina.media_runtime_capability_digest_v2(
    profile_digest character(64),
    expected_media_stack_identity text,
    validation_contract text,
    release_suite_success boolean,
    jpeg_qualified boolean,
    webp_qualified boolean,
    avif_qualified boolean,
    jpeg_xl_qualified boolean,
    icc_qualified boolean,
    raw_qualified boolean
) RETURNS character(64)
LANGUAGE sql
IMMUTABLE STRICT PARALLEL SAFE
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.media-runtime-capabilities.v2' || E'\n' || profile_digest || E'\n' ||
        expected_media_stack_identity || E'\n' || validation_contract || E'\n' ||
        release_suite_success::integer::text || E'\n' || jpeg_qualified::integer::text || E'\n' ||
        webp_qualified::integer::text || E'\n' || avif_qualified::integer::text || E'\n' ||
        jpeg_xl_qualified::integer::text || E'\n' || icc_qualified::integer::text || E'\n' ||
        raw_qualified::integer::text,
        'UTF8')), 'hex')::character(64)
$$;

ALTER TABLE carlina.media_runtime_profiles
    ADD COLUMN maximum_native_threads_per_job integer,
    ALTER COLUMN profile_version SET DEFAULT 2,
    DROP CONSTRAINT media_runtime_profiles_version_one,
    ADD CONSTRAINT media_runtime_profiles_supported_versions CHECK (profile_version IN (1, 2)),
    DROP CONSTRAINT media_runtime_profiles_digest_shape,
    ADD CONSTRAINT media_runtime_profiles_digest_shape CHECK (
        profile_digest ~ '^[0-9a-f]{64}$' AND (
            (profile_version = 1 AND maximum_native_threads_per_job IS NULL AND
                profile_digest = carlina.media_runtime_profile_digest(
                    media_stack_identity, maximum_inspection_source_bytes, maximum_source_pixels,
                    maximum_source_dimension, maximum_derivative_bytes, maximum_decode_bytes,
                    maximum_active_media_jobs, inspection_decode_reservation_bytes
                ))
            OR
            (profile_version = 2 AND maximum_native_threads_per_job BETWEEN 1 AND 64 AND
                profile_digest = carlina.media_runtime_profile_digest_v2(
                    media_stack_identity, maximum_inspection_source_bytes, maximum_source_pixels,
                    maximum_source_dimension, maximum_derivative_bytes, maximum_decode_bytes,
                    maximum_active_media_jobs, maximum_native_threads_per_job,
                    inspection_decode_reservation_bytes
                ))
        )
    );

ALTER TABLE carlina.media_runtime_validations
    ALTER COLUMN profile_version SET DEFAULT 2,
    ALTER COLUMN validation_contract SET DEFAULT 'media-doctor-release-v2',
    DROP CONSTRAINT media_runtime_validations_contract,
    ADD CONSTRAINT media_runtime_validations_contract CHECK (
        (profile_version = 1 AND validation_contract = 'media-doctor-release-v1') OR
        (profile_version = 2 AND validation_contract = 'media-doctor-release-v2')
    ),
    DROP CONSTRAINT media_runtime_validations_capability_digest,
    ADD CONSTRAINT media_runtime_validations_capability_digest CHECK (
        capability_digest ~ '^[0-9a-f]{64}$' AND (
            (profile_version = 1 AND capability_digest = carlina.media_runtime_capability_digest(
                profile_digest, expected_media_stack_identity, validation_contract,
                release_suite_success, jpeg_qualified, webp_qualified, avif_qualified,
                jpeg_xl_qualified, icc_qualified, raw_qualified
            ))
            OR
            (profile_version = 2 AND capability_digest = carlina.media_runtime_capability_digest_v2(
                profile_digest, expected_media_stack_identity, validation_contract,
                release_suite_success, jpeg_qualified, webp_qualified, avif_qualified,
                jpeg_xl_qualified, icc_qualified, raw_qualified
            ))
        )
    );

ALTER TABLE carlina.installation
    DROP CONSTRAINT installation_media_runtime_head_shape,
    ADD CONSTRAINT installation_media_runtime_head_shape CHECK (
        (media_runtime_activation_generation = 0 AND media_runtime_profile_id IS NULL
            AND media_runtime_profile_version IS NULL AND media_runtime_profile_digest IS NULL
            AND media_runtime_validation_id IS NULL AND media_runtime_capability_digest IS NULL)
        OR
        (media_runtime_activation_generation > 0 AND media_runtime_profile_id IS NOT NULL
            AND media_runtime_profile_version IN (1, 2) AND media_runtime_profile_digest ~ '^[0-9a-f]{64}$'
            AND media_runtime_validation_id IS NOT NULL AND media_runtime_capability_digest ~ '^[0-9a-f]{64}$')
    );

ALTER TABLE carlina.library_derivative_policy_bindings
    DROP CONSTRAINT library_derivative_policy_bindings_runtime_shape,
    ADD CONSTRAINT library_derivative_policy_bindings_runtime_shape CHECK (
      (origin IN ('migration', 'initial') AND activation_validation_state='unvalidated'
       AND predecessor_binding_id IS NULL AND runtime_activation_generation IS NULL
       AND runtime_profile_id IS NULL AND runtime_profile_version IS NULL
       AND runtime_profile_digest IS NULL AND runtime_validation_id IS NULL
       AND runtime_capability_digest IS NULL AND request_id IS NULL
       AND idempotency_key IS NULL AND command_sha256 IS NULL)
      OR
      (origin='activation' AND activation_validation_state='validated'
       AND predecessor_binding_id IS NOT NULL AND runtime_activation_generation > 0
       AND runtime_profile_id IS NOT NULL AND runtime_profile_version IN (1, 2)
       AND runtime_profile_digest ~ '^[0-9a-f]{64}$' AND runtime_validation_id IS NOT NULL
       AND runtime_capability_digest ~ '^[0-9a-f]{64}$'
       AND request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'
       AND idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'
       AND command_sha256 ~ '^[0-9a-f]{64}$')
    );

COMMENT ON COLUMN carlina.media_runtime_profiles.maximum_native_threads_per_job IS
    'Version-two exact libvips --vips-concurrency limit for each active media job; null only for historical version one.';
