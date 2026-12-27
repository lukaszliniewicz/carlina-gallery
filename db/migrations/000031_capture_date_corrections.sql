-- Per-photo capture-date corrections are a separate append-only authority.
-- They survive replacement of the current media revision while retaining the
-- exact revision that was observed when a correction was made.
CREATE TABLE carlina.capture_date_correction_library_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id),
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_correction_library_states_generation_nonnegative CHECK (generation >= 0)
);

CREATE TABLE carlina.capture_date_correction_revisions (
    correction_revision_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    observed_revision_id uuid NOT NULL,
    captured_local timestamp without time zone,
    resolved_at timestamptz,
    offset_minutes smallint,
    authority text NOT NULL DEFAULT 'user correction',
    rule_version text NOT NULL DEFAULT 'capture-date-correction-v1',
    supersedes_revision_id uuid,
    restores_revision_id uuid,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users (user_id),
    created_by_session_id uuid NOT NULL REFERENCES carlina.sessions (session_id),
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_correction_revisions_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT capture_date_correction_revisions_observed_revision_fk
        FOREIGN KEY (observed_revision_id, library_id)
        REFERENCES carlina.asset_revisions (revision_id, library_id),
    CONSTRAINT capture_date_correction_revisions_observed_asset_fk
        FOREIGN KEY (observed_revision_id, asset_id)
        REFERENCES carlina.asset_revisions (revision_id, asset_id),
    CONSTRAINT capture_date_correction_revisions_generation_positive CHECK (generation > 0),
    CONSTRAINT capture_date_correction_revisions_operation_value CHECK (operation IN ('set', 'clear', 'restore')),
    CONSTRAINT capture_date_correction_revisions_authority_value CHECK (authority = 'user correction'),
    CONSTRAINT capture_date_correction_revisions_rule_value CHECK (rule_version = 'capture-date-correction-v1'),
    CONSTRAINT capture_date_correction_revisions_offset_bounds CHECK (
        offset_minutes IS NULL OR offset_minutes BETWEEN -840 AND 840
    ),
    CONSTRAINT capture_date_correction_revisions_request_format CHECK (
        request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 128
    ),
    CONSTRAINT capture_date_correction_revisions_idempotency_format CHECK (
        length(idempotency_key) BETWEEN 1 AND 512
        AND idempotency_key = btrim(idempotency_key)
        AND idempotency_key !~ '[[:cntrl:]]'
    ),
    CONSTRAINT capture_date_correction_revisions_digest_format CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT capture_date_correction_revisions_shape CHECK (
        (
            operation IN ('set', 'restore')
            AND captured_local IS NOT NULL
            AND resolved_at IS NOT NULL
            AND offset_minutes IS NOT NULL
            AND (
                (operation = 'set' AND restores_revision_id IS NULL)
                OR (operation = 'restore' AND restores_revision_id IS NOT NULL)
            )
        )
        OR (
            operation = 'clear'
            AND captured_local IS NULL
            AND resolved_at IS NULL
            AND offset_minutes IS NULL
            AND restores_revision_id IS NULL
        )
    ),
    CONSTRAINT capture_date_correction_revisions_utc_derivation CHECK (
        resolved_at = ((captured_local - make_interval(mins => offset_minutes)) AT TIME ZONE 'UTC')
        OR operation = 'clear'
    ),
    CONSTRAINT capture_date_correction_revisions_revision_identity_unique
        UNIQUE (correction_revision_id, asset_id, library_id),
    CONSTRAINT capture_date_correction_revisions_generation_unique
        UNIQUE (asset_id, generation),
    CONSTRAINT capture_date_correction_revisions_supersedes_fk
        FOREIGN KEY (supersedes_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions (correction_revision_id, asset_id, library_id),
    CONSTRAINT capture_date_correction_revisions_restores_fk
        FOREIGN KEY (restores_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions (correction_revision_id, asset_id, library_id)
);

CREATE UNIQUE INDEX capture_date_correction_revisions_replay
    ON carlina.capture_date_correction_revisions (created_by_user_id, asset_id, idempotency_key);

CREATE INDEX capture_date_correction_revisions_asset_history
    ON carlina.capture_date_correction_revisions (asset_id, generation DESC, correction_revision_id DESC);

CREATE INDEX capture_date_correction_revisions_library_created
    ON carlina.capture_date_correction_revisions (library_id, created_at DESC, correction_revision_id DESC);

CREATE FUNCTION carlina.validate_capture_date_correction_revision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    prior_generation bigint;
    source_operation text;
    source_local timestamp without time zone;
    source_resolved timestamptz;
    source_offset smallint;
BEGIN
	IF NEW.generation = 1 THEN
		IF NEW.supersedes_revision_id IS NOT NULL THEN
			RAISE EXCEPTION 'first capture date correction cannot supersede history'
				USING ERRCODE = '23514';
		END IF;
	ELSE
		SELECT generation INTO prior_generation
		FROM carlina.capture_date_correction_revisions
		WHERE correction_revision_id = NEW.supersedes_revision_id
		  AND asset_id = NEW.asset_id
		  AND library_id = NEW.library_id;
		IF prior_generation IS NULL OR prior_generation <> NEW.generation - 1 THEN
			RAISE EXCEPTION 'capture date correction predecessor generation mismatch'
				USING ERRCODE = '23514';
		END IF;
	END IF;
    IF NEW.operation = 'restore' THEN
        SELECT operation, captured_local, resolved_at, offset_minutes
        INTO source_operation, source_local, source_resolved, source_offset
        FROM carlina.capture_date_correction_revisions
        WHERE correction_revision_id = NEW.restores_revision_id
          AND asset_id = NEW.asset_id
          AND library_id = NEW.library_id;
        IF source_operation IS NULL OR source_operation NOT IN ('set', 'restore') THEN
            RAISE EXCEPTION 'capture date correction restore source is not active date authority'
                USING ERRCODE = '23514';
        END IF;
		IF NEW.captured_local IS DISTINCT FROM source_local
			OR NEW.resolved_at IS DISTINCT FROM source_resolved
			OR NEW.offset_minutes IS DISTINCT FROM source_offset THEN
			RAISE EXCEPTION 'capture date correction restore must clone its source'
				USING ERRCODE = '23514';
		END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER capture_date_correction_revisions_valid
BEFORE INSERT ON carlina.capture_date_correction_revisions
FOR EACH ROW EXECUTE FUNCTION carlina.validate_capture_date_correction_revision();

CREATE TABLE carlina.capture_date_correction_states (
    asset_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    generation bigint NOT NULL DEFAULT 0,
    head_correction_revision_id uuid,
    active_correction_revision_id uuid,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT capture_date_correction_states_asset_library_fk
        FOREIGN KEY (asset_id, library_id)
        REFERENCES carlina.assets (asset_id, library_id),
    CONSTRAINT capture_date_correction_states_generation_nonnegative CHECK (generation >= 0),
    CONSTRAINT capture_date_correction_states_head_fk
        FOREIGN KEY (head_correction_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions (correction_revision_id, asset_id, library_id),
    CONSTRAINT capture_date_correction_states_active_fk
        FOREIGN KEY (active_correction_revision_id, asset_id, library_id)
        REFERENCES carlina.capture_date_correction_revisions (correction_revision_id, asset_id, library_id),
    CONSTRAINT capture_date_correction_states_shape CHECK (
        (generation = 0 AND head_correction_revision_id IS NULL AND active_correction_revision_id IS NULL)
        OR (generation > 0 AND head_correction_revision_id IS NOT NULL)
    ),
    CONSTRAINT capture_date_correction_states_identity_unique UNIQUE (asset_id, library_id)
);

CREATE INDEX capture_date_correction_states_library_active
    ON carlina.capture_date_correction_states (library_id, asset_id)
    WHERE active_correction_revision_id IS NOT NULL;

CREATE FUNCTION carlina.validate_capture_date_correction_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    head_generation bigint;
    head_operation text;
BEGIN
    IF NEW.head_correction_revision_id IS NOT NULL THEN
		SELECT generation, operation INTO head_generation, head_operation
        FROM carlina.capture_date_correction_revisions
        WHERE correction_revision_id = NEW.head_correction_revision_id
          AND asset_id = NEW.asset_id
          AND library_id = NEW.library_id;
        IF head_generation IS NULL OR head_generation <> NEW.generation THEN
            RAISE EXCEPTION 'capture date correction state head generation mismatch'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.active_correction_revision_id IS NOT NULL THEN
		IF NEW.active_correction_revision_id IS DISTINCT FROM NEW.head_correction_revision_id
			OR head_operation IS NULL OR head_operation NOT IN ('set', 'restore') THEN
            RAISE EXCEPTION 'capture date correction state active revision is not a set'
                USING ERRCODE = '23514';
        END IF;
	ELSIF NEW.generation > 0 AND head_operation IS DISTINCT FROM 'clear' THEN
		RAISE EXCEPTION 'capture date correction state can be inactive only after clear'
			USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE CONSTRAINT TRIGGER capture_date_correction_states_valid
AFTER INSERT OR UPDATE ON carlina.capture_date_correction_states
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION carlina.validate_capture_date_correction_state();

CREATE FUNCTION carlina.reject_capture_date_correction_revision_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'capture date correction revisions are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER capture_date_correction_revisions_immutable
BEFORE UPDATE OR DELETE ON carlina.capture_date_correction_revisions
FOR EACH ROW EXECUTE FUNCTION carlina.reject_capture_date_correction_revision_mutation();

COMMENT ON TABLE carlina.capture_date_correction_revisions IS
    'Append-only per-asset user capture-date corrections; raw metadata and source paths never enter this table';
COMMENT ON COLUMN carlina.capture_date_correction_revisions.captured_local IS
    'Explicit local civil timestamp entered by a reviewer; it has no implicit timezone';
COMMENT ON COLUMN carlina.capture_date_correction_revisions.resolved_at IS
    'UTC instant derived by the server from captured_local and offset_minutes';
