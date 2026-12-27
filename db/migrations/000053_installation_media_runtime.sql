-- Installation-wide native-media runtime authority. This is deliberately
-- independent of library derivative-policy selection: an installation starts
-- inactive and no existing policy is activated or backfilled here.

CREATE FUNCTION carlina.media_runtime_profile_digest(
    stack_identity text,
    maximum_inspection_source_bytes bigint,
    maximum_source_pixels bigint,
    maximum_source_dimension integer,
    maximum_derivative_bytes bigint,
    maximum_decode_bytes bigint,
    maximum_active_media_jobs integer,
    inspection_decode_reservation_bytes bigint
) RETURNS character(64)
LANGUAGE sql
IMMUTABLE STRICT PARALLEL SAFE
AS $$
    SELECT encode(sha256(convert_to(
        'carlina.media-runtime-profile.v1' || E'\n' || stack_identity || E'\n' ||
        maximum_inspection_source_bytes::text || E'\n' || maximum_source_pixels::text || E'\n' ||
        maximum_source_dimension::text || E'\n' || maximum_derivative_bytes::text || E'\n' ||
        maximum_decode_bytes::text || E'\n' || maximum_active_media_jobs::text || E'\n' ||
        inspection_decode_reservation_bytes::text,
        'UTF8')), 'hex')::character(64)
$$;

CREATE FUNCTION carlina.media_runtime_capability_digest(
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
        'carlina.media-runtime-capabilities.v1' || E'\n' || profile_digest || E'\n' ||
        expected_media_stack_identity || E'\n' || validation_contract || E'\n' ||
        release_suite_success::integer::text || E'\n' || jpeg_qualified::integer::text || E'\n' ||
        webp_qualified::integer::text || E'\n' || avif_qualified::integer::text || E'\n' ||
        jpeg_xl_qualified::integer::text || E'\n' || icc_qualified::integer::text || E'\n' ||
        raw_qualified::integer::text,
        'UTF8')), 'hex')::character(64)
$$;

CREATE TABLE carlina.media_runtime_profiles (
    profile_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    profile_version integer NOT NULL DEFAULT 1,
    profile_digest character(64) NOT NULL,
    media_stack_identity text NOT NULL,
    maximum_inspection_source_bytes bigint NOT NULL,
    maximum_source_pixels bigint NOT NULL,
    maximum_source_dimension integer NOT NULL,
    maximum_derivative_bytes bigint NOT NULL,
    maximum_decode_bytes bigint NOT NULL,
    maximum_active_media_jobs integer NOT NULL,
    inspection_decode_reservation_bytes bigint NOT NULL DEFAULT 1610612736,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions (session_id) ON DELETE RESTRICT,
    audit_event_id bigint NOT NULL REFERENCES carlina.audit_events (event_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT media_runtime_profiles_version_one CHECK (profile_version = 1),
    CONSTRAINT media_runtime_profiles_digest_shape CHECK (
        profile_digest ~ '^[0-9a-f]{64}$' AND
        profile_digest = carlina.media_runtime_profile_digest(
            media_stack_identity, maximum_inspection_source_bytes, maximum_source_pixels,
            maximum_source_dimension, maximum_derivative_bytes, maximum_decode_bytes,
            maximum_active_media_jobs, inspection_decode_reservation_bytes
        )
    ),
    CONSTRAINT media_runtime_profiles_stack_identity_shape CHECK (
        media_stack_identity = btrim(media_stack_identity) AND
        media_stack_identity ~ '^[a-z0-9][a-z0-9._:+-]{0,199}$'
    ),
    CONSTRAINT media_runtime_profiles_inspection_source_bound CHECK (
        maximum_inspection_source_bytes BETWEEN 1 AND 1099511627776
    ),
    CONSTRAINT media_runtime_profiles_pixels_bound CHECK (maximum_source_pixels BETWEEN 1 AND 2000000000),
    CONSTRAINT media_runtime_profiles_dimension_bound CHECK (maximum_source_dimension BETWEEN 1 AND 1000000),
    CONSTRAINT media_runtime_profiles_derivative_bound CHECK (maximum_derivative_bytes BETWEEN 1 AND 2147483648),
    CONSTRAINT media_runtime_profiles_decode_bound CHECK (maximum_decode_bytes BETWEEN 536870912 AND 5368709120),
    CONSTRAINT media_runtime_profiles_active_jobs_bound CHECK (maximum_active_media_jobs BETWEEN 1 AND 8),
    CONSTRAINT media_runtime_profiles_inspection_reservation_fixed CHECK (
        inspection_decode_reservation_bytes = 1610612736
    ),
    CONSTRAINT media_runtime_profiles_concurrent_decode_headroom CHECK (
        maximum_active_media_jobs < 2 OR maximum_decode_bytes >= 2147483648
    ),
    CONSTRAINT media_runtime_profiles_actor_session_fk FOREIGN KEY (actor_session_id, created_by)
        REFERENCES carlina.sessions (session_id, user_id) ON DELETE RESTRICT,
    UNIQUE (profile_id, profile_version, profile_digest, media_stack_identity),
    UNIQUE (profile_digest)
);

CREATE TABLE carlina.media_runtime_validations (
    validation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    profile_id uuid NOT NULL,
    profile_version integer NOT NULL DEFAULT 1,
    profile_digest character(64) NOT NULL,
    expected_media_stack_identity text NOT NULL,
    status text NOT NULL,
    validation_contract text NOT NULL DEFAULT 'media-doctor-release-v1',
    capability_digest character(64) NOT NULL,
    release_suite_success boolean NOT NULL,
    jpeg_qualified boolean NOT NULL,
    webp_qualified boolean NOT NULL,
    avif_qualified boolean NOT NULL,
    jpeg_xl_qualified boolean NOT NULL,
    icc_qualified boolean NOT NULL,
    raw_qualified boolean NOT NULL,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions (session_id) ON DELETE RESTRICT,
    audit_event_id bigint NOT NULL REFERENCES carlina.audit_events (event_id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT media_runtime_validations_profile_fk FOREIGN KEY (
        profile_id, profile_version, profile_digest, expected_media_stack_identity
    ) REFERENCES carlina.media_runtime_profiles (
        profile_id, profile_version, profile_digest, media_stack_identity
    ) ON DELETE RESTRICT,
    CONSTRAINT media_runtime_validations_status CHECK (status IN ('ok', 'error')),
    CONSTRAINT media_runtime_validations_contract CHECK (validation_contract = 'media-doctor-release-v1'),
    CONSTRAINT media_runtime_validations_capability_digest CHECK (
        capability_digest ~ '^[0-9a-f]{64}$' AND
        capability_digest = carlina.media_runtime_capability_digest(
            profile_digest, expected_media_stack_identity, validation_contract,
            release_suite_success, jpeg_qualified, webp_qualified, avif_qualified,
            jpeg_xl_qualified, icc_qualified, raw_qualified
        )
    ),
    CONSTRAINT media_runtime_validations_success_complete CHECK (
        status <> 'ok' OR (
            release_suite_success AND jpeg_qualified AND webp_qualified AND avif_qualified AND
            jpeg_xl_qualified AND icc_qualified AND raw_qualified
        )
    ),
    CONSTRAINT media_runtime_validations_actor_session_fk FOREIGN KEY (actor_session_id, created_by)
        REFERENCES carlina.sessions (session_id, user_id) ON DELETE RESTRICT,
    UNIQUE (validation_id, profile_id, profile_version, profile_digest, capability_digest, status)
);

CREATE TABLE carlina.media_runtime_activations (
    activation_id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    activation_generation bigint NOT NULL UNIQUE,
    validation_id bigint NOT NULL,
    validation_status text NOT NULL DEFAULT 'ok',
    profile_id uuid NOT NULL,
    profile_version integer NOT NULL,
    profile_digest character(64) NOT NULL,
    capability_digest character(64) NOT NULL,
    actor_user_id uuid NOT NULL REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    actor_session_id uuid REFERENCES carlina.sessions (session_id) ON DELETE RESTRICT,
    audit_event_id bigint NOT NULL REFERENCES carlina.audit_events (event_id) ON DELETE RESTRICT,
    reason text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT media_runtime_activations_generation_positive CHECK (activation_generation > 0),
    CONSTRAINT media_runtime_activations_validation_ok CHECK (validation_status = 'ok'),
    CONSTRAINT media_runtime_activations_validation_fk FOREIGN KEY (
        validation_id, profile_id, profile_version, profile_digest, capability_digest, validation_status
    ) REFERENCES carlina.media_runtime_validations (
        validation_id, profile_id, profile_version, profile_digest, capability_digest, status
    ) ON DELETE RESTRICT,
    CONSTRAINT media_runtime_activations_actor_session_fk FOREIGN KEY (actor_session_id, actor_user_id)
        REFERENCES carlina.sessions (session_id, user_id) ON DELETE RESTRICT,
    CONSTRAINT media_runtime_activations_reason_shape CHECK (
        reason IS NULL OR (reason = btrim(reason) AND length(reason) BETWEEN 1 AND 300 AND reason !~ '[[:cntrl:]]')
    ),
    UNIQUE (activation_generation, profile_id, profile_version, profile_digest, validation_id, capability_digest)
);

ALTER TABLE carlina.installation
    ADD COLUMN media_runtime_activation_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN media_runtime_profile_id uuid,
    ADD COLUMN media_runtime_profile_version integer,
    ADD COLUMN media_runtime_profile_digest character(64),
    ADD COLUMN media_runtime_validation_id bigint,
    ADD COLUMN media_runtime_capability_digest character(64),
    ADD CONSTRAINT installation_media_runtime_head_shape CHECK (
        (media_runtime_activation_generation = 0 AND media_runtime_profile_id IS NULL
            AND media_runtime_profile_version IS NULL AND media_runtime_profile_digest IS NULL
            AND media_runtime_validation_id IS NULL AND media_runtime_capability_digest IS NULL)
        OR
        (media_runtime_activation_generation > 0 AND media_runtime_profile_id IS NOT NULL
            AND media_runtime_profile_version = 1 AND media_runtime_profile_digest ~ '^[0-9a-f]{64}$'
            AND media_runtime_validation_id IS NOT NULL AND media_runtime_capability_digest ~ '^[0-9a-f]{64}$')
    ),
    ADD CONSTRAINT installation_media_runtime_activation_fk FOREIGN KEY (
        media_runtime_activation_generation, media_runtime_profile_id, media_runtime_profile_version,
        media_runtime_profile_digest, media_runtime_validation_id, media_runtime_capability_digest
    ) REFERENCES carlina.media_runtime_activations (
        activation_generation, profile_id, profile_version, profile_digest, validation_id, capability_digest
    ) ON DELETE RESTRICT;

CREATE INDEX media_runtime_validations_profile_created
    ON carlina.media_runtime_validations (profile_id, created_at DESC, validation_id DESC);
CREATE INDEX media_runtime_activations_created
    ON carlina.media_runtime_activations (activation_generation DESC, activation_id DESC);

CREATE FUNCTION carlina.reject_media_runtime_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'media runtime facts are append-only' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.reject_media_runtime_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'media runtime authority cannot be truncated' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.guard_media_runtime_installation_head() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.media_runtime_activation_generation = OLD.media_runtime_activation_generation
       AND NEW.media_runtime_profile_id IS NOT DISTINCT FROM OLD.media_runtime_profile_id
       AND NEW.media_runtime_profile_version IS NOT DISTINCT FROM OLD.media_runtime_profile_version
       AND NEW.media_runtime_profile_digest IS NOT DISTINCT FROM OLD.media_runtime_profile_digest
       AND NEW.media_runtime_validation_id IS NOT DISTINCT FROM OLD.media_runtime_validation_id
       AND NEW.media_runtime_capability_digest IS NOT DISTINCT FROM OLD.media_runtime_capability_digest THEN
        RETURN NEW;
    END IF;
    IF NEW.media_runtime_activation_generation <> OLD.media_runtime_activation_generation + 1 THEN
        RAISE EXCEPTION 'media runtime activation generation must advance exactly once' USING ERRCODE='23514';
    END IF;
    IF NEW.media_runtime_profile_id IS NULL OR NEW.media_runtime_validation_id IS NULL THEN
        RAISE EXCEPTION 'media runtime activation head requires an exact activation' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.validate_media_runtime_actor_audit(
    p_audit_id bigint, p_actor_id uuid, p_session_id uuid, p_event_name text, p_profile_id uuid
) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    IF p_session_id IS NOT NULL THEN
        PERFORM 1 FROM carlina.sessions AS session
        JOIN carlina.users AS actor ON actor.user_id = session.user_id
        WHERE session.session_id = p_session_id AND session.user_id = p_actor_id
          AND session.revoked_at IS NULL AND session.auth_revision = actor.auth_revision
          AND session.idle_expires_at > clock_timestamp() AND session.absolute_expires_at > clock_timestamp()
          AND actor.state = 'active' AND actor.system_role = 'admin'
        FOR SHARE OF session, actor;
    ELSE
        PERFORM 1 FROM carlina.users AS actor
        WHERE actor.user_id = p_actor_id AND actor.state = 'active' AND actor.system_role = 'admin'
        FOR SHARE;
    END IF;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'media runtime publication requires current system administrator authority' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM carlina.audit_events AS audit
        WHERE audit.event_id = p_audit_id AND audit.actor_user_id = p_actor_id
          AND audit.actor_session_id IS NOT DISTINCT FROM p_session_id
          AND audit.event_type = p_event_name AND audit.subject_type = 'installation_media_runtime'
          AND audit.subject_id = p_profile_id::text AND audit.outcome = 'success'
          AND audit.xmin::text::xid8 = pg_current_xact_id()
    ) THEN
        RAISE EXCEPTION 'media runtime publication requires a matching same-transaction audit witness' USING ERRCODE='23514';
    END IF;
END;
$$;

CREATE FUNCTION carlina.validate_media_runtime_profile() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM carlina.validate_media_runtime_actor_audit(
        NEW.audit_event_id, NEW.created_by, NEW.actor_session_id, 'media_runtime.profile_staged', NEW.profile_id
    );
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_media_runtime_validation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM carlina.validate_media_runtime_actor_audit(
        NEW.audit_event_id, NEW.created_by, NEW.actor_session_id, 'media_runtime.validation_recorded', NEW.profile_id
    );
    RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_media_runtime_activation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Establish the activation lock order even for direct SQL: installation,
    -- exact validated profile, then actor/session authority. The reverse head
    -- link below also makes an orphan activation impossible to commit.
    PERFORM 1 FROM carlina.installation AS installation
    WHERE installation.singleton
      AND installation.media_runtime_activation_generation = NEW.activation_generation
      AND installation.media_runtime_profile_id = NEW.profile_id
      AND installation.media_runtime_profile_version = NEW.profile_version
      AND installation.media_runtime_profile_digest = NEW.profile_digest
      AND installation.media_runtime_validation_id = NEW.validation_id
      AND installation.media_runtime_capability_digest = NEW.capability_digest
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'media runtime activation requires the exact installation head publication' USING ERRCODE='23514';
    END IF;
    PERFORM 1 FROM carlina.media_runtime_profiles AS profile
    JOIN carlina.media_runtime_validations AS validation
      ON validation.profile_id = profile.profile_id
     AND validation.profile_version = profile.profile_version
     AND validation.profile_digest = profile.profile_digest
    WHERE profile.profile_id = NEW.profile_id
      AND profile.profile_version = NEW.profile_version
      AND profile.profile_digest = NEW.profile_digest
      AND validation.validation_id = NEW.validation_id
      AND validation.capability_digest = NEW.capability_digest
      AND validation.status = 'ok'
    FOR SHARE OF profile, validation;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'media runtime activation requires one exact successful validation' USING ERRCODE='23514';
    END IF;
    PERFORM carlina.validate_media_runtime_actor_audit(
        NEW.audit_event_id, NEW.actor_user_id, NEW.actor_session_id, 'media_runtime.activated', NEW.profile_id
    );
    RETURN NULL;
END;
$$;

CREATE TRIGGER media_runtime_profiles_immutable
    BEFORE UPDATE OR DELETE ON carlina.media_runtime_profiles
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_media_runtime_rewrite();
CREATE TRIGGER media_runtime_validations_immutable
    BEFORE UPDATE OR DELETE ON carlina.media_runtime_validations
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_media_runtime_rewrite();
CREATE TRIGGER media_runtime_activations_immutable
    BEFORE UPDATE OR DELETE ON carlina.media_runtime_activations
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_media_runtime_rewrite();
CREATE TRIGGER media_runtime_profiles_truncate_guard
    BEFORE TRUNCATE ON carlina.media_runtime_profiles
    EXECUTE FUNCTION carlina.reject_media_runtime_truncate();
CREATE TRIGGER media_runtime_validations_truncate_guard
    BEFORE TRUNCATE ON carlina.media_runtime_validations
    EXECUTE FUNCTION carlina.reject_media_runtime_truncate();
CREATE TRIGGER media_runtime_activations_truncate_guard
    BEFORE TRUNCATE ON carlina.media_runtime_activations
    EXECUTE FUNCTION carlina.reject_media_runtime_truncate();
CREATE TRIGGER installation_media_runtime_head_guard
    BEFORE UPDATE OF media_runtime_activation_generation, media_runtime_profile_id,
        media_runtime_profile_version, media_runtime_profile_digest,
        media_runtime_validation_id, media_runtime_capability_digest ON carlina.installation
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_media_runtime_installation_head();

CREATE CONSTRAINT TRIGGER media_runtime_profiles_authority_valid
    AFTER INSERT ON carlina.media_runtime_profiles DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION carlina.validate_media_runtime_profile();
CREATE CONSTRAINT TRIGGER media_runtime_validations_authority_valid
    AFTER INSERT ON carlina.media_runtime_validations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION carlina.validate_media_runtime_validation();
CREATE CONSTRAINT TRIGGER media_runtime_activations_authority_valid
    AFTER INSERT ON carlina.media_runtime_activations DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION carlina.validate_media_runtime_activation();

COMMENT ON TABLE carlina.media_runtime_profiles IS
    'Immutable installation-wide native-media resource profiles. Inspection source bytes are not universal source admission.';
COMMENT ON TABLE carlina.media_runtime_validations IS
    'Append-only redacted release-suite facts; no doctor output, paths, commands, timings, or sample details.';
COMMENT ON TABLE carlina.media_runtime_activations IS
    'Append-only successful media-runtime activations; reactivation always receives a new generation.';
