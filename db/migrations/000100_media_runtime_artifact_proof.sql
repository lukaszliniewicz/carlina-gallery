-- Bind the opaque native-artifact proof to current version-two validation
-- facts. Historical v1/v2 capability digests remain immutable and verifiable.

CREATE FUNCTION carlina.media_runtime_capability_digest_v3(
    profile_digest character(64),
    expected_media_stack_identity text,
    validation_contract text,
    artifact_digest text,
    release_suite_success boolean,
    jpeg_qualified boolean,
    webp_qualified boolean,
    avif_qualified boolean,
    jpeg_xl_qualified boolean,
    icc_qualified boolean,
    raw_qualified boolean
) RETURNS character(64)
LANGUAGE sql
IMMUTABLE PARALLEL SAFE
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.media-runtime-capabilities.v3' || E'\n' || profile_digest || E'\n' ||
        expected_media_stack_identity || E'\n' || validation_contract || E'\n' ||
        COALESCE(artifact_digest, '') || E'\n' ||
        release_suite_success::integer::text || E'\n' || jpeg_qualified::integer::text || E'\n' ||
        webp_qualified::integer::text || E'\n' || avif_qualified::integer::text || E'\n' ||
        jpeg_xl_qualified::integer::text || E'\n' || icc_qualified::integer::text || E'\n' ||
        raw_qualified::integer::text,
        'UTF8')), 'hex')::character(64)
$$;

ALTER TABLE carlina.media_runtime_validations
    ADD COLUMN artifact_digest text,
    ALTER COLUMN validation_contract SET DEFAULT 'media-doctor-release-v3',
    DROP CONSTRAINT media_runtime_validations_contract,
    ADD CONSTRAINT media_runtime_validations_contract CHECK (
        (profile_version = 1 AND validation_contract = 'media-doctor-release-v1' AND artifact_digest IS NULL) OR
        (profile_version = 2 AND validation_contract = 'media-doctor-release-v2' AND artifact_digest IS NULL) OR
        (profile_version = 2 AND validation_contract = 'media-doctor-release-v3' AND
            (status <> 'ok' OR artifact_digest IS NOT NULL))
    ),
    ADD CONSTRAINT media_runtime_validations_artifact_digest CHECK (
        artifact_digest IS NULL OR artifact_digest ~ '^[0-9a-f]{64}$'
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
            (profile_version = 2 AND validation_contract = 'media-doctor-release-v2' AND
                artifact_digest IS NULL AND capability_digest = carlina.media_runtime_capability_digest_v2(
                    profile_digest, expected_media_stack_identity, validation_contract,
                    release_suite_success, jpeg_qualified, webp_qualified, avif_qualified,
                    jpeg_xl_qualified, icc_qualified, raw_qualified
                ))
            OR
            (profile_version = 2 AND validation_contract = 'media-doctor-release-v3' AND
                capability_digest = carlina.media_runtime_capability_digest_v3(
                    profile_digest, expected_media_stack_identity, validation_contract, artifact_digest,
                    release_suite_success, jpeg_qualified, webp_qualified, avif_qualified,
                    jpeg_xl_qualified, icc_qualified, raw_qualified
                ))
        )
    );

ALTER TABLE carlina.media_runtime_profiles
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
            (profile_version = 2 AND maximum_native_threads_per_job IS NOT NULL AND
                maximum_native_threads_per_job BETWEEN 1 AND 64 AND
                profile_digest = carlina.media_runtime_profile_digest_v2(
                    media_stack_identity, maximum_inspection_source_bytes, maximum_source_pixels,
                    maximum_source_dimension, maximum_derivative_bytes, maximum_decode_bytes,
                    maximum_active_media_jobs, maximum_native_threads_per_job,
                    inspection_decode_reservation_bytes
                ))
        )
    );
