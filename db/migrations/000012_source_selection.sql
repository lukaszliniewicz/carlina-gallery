CREATE FUNCTION carlina.canonical_nextcloud_root_reference(value text)
RETURNS text
LANGUAGE sql
IMMUTABLE
STRICT
PARALLEL SAFE
AS $$
    SELECT CASE
        WHEN rtrim(value, '/') = '' THEN '/'
        ELSE rtrim(value, '/')
    END
$$;

CREATE TABLE carlina.source_bindings (
    source_binding_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    kind text NOT NULL,
    nextcloud_source_grant_id uuid UNIQUE REFERENCES carlina.source_grants (source_grant_id) ON DELETE CASCADE,
    root_reference text NOT NULL,
    state text NOT NULL DEFAULT 'active',
    active_policy_id uuid,
    selection_generation bigint NOT NULL DEFAULT 1,
    activated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_bindings_kind_value CHECK (
        kind IN ('nextcloud_dav', 'local_readonly')
    ),
    CONSTRAINT source_bindings_root_reference_format CHECK (
        root_reference = btrim(root_reference)
        AND length(root_reference) BETWEEN 1 AND 4096
    ),
    CONSTRAINT source_bindings_state_value CHECK (
        state IN ('active', 'revoked')
    ),
    CONSTRAINT source_bindings_selection_generation_positive CHECK (
        selection_generation > 0
    ),
    CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%')
        OR
        (kind = 'local_readonly' AND nextcloud_source_grant_id IS NULL)
    ),
    UNIQUE (source_binding_id, library_id),
    UNIQUE (source_binding_id, nextcloud_source_grant_id)
);

INSERT INTO carlina.source_bindings (
    source_binding_id, library_id, kind, nextcloud_source_grant_id,
    root_reference, state, selection_generation, activated_at, created_at, updated_at
)
SELECT
    source_grant.source_grant_id,
    source_grant.library_id,
    'nextcloud_dav',
    source_grant.source_grant_id,
    carlina.canonical_nextcloud_root_reference(source_grant.root_path),
    source_grant.state,
    1,
    source_grant.created_at,
    source_grant.created_at,
    source_grant.updated_at
FROM carlina.source_grants AS source_grant;

CREATE TABLE carlina.source_selection_policies (
    policy_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    version integer NOT NULL,
    name text NOT NULL,
    default_action text NOT NULL,
    case_mode text NOT NULL,
    definition_digest character(64) NOT NULL,
    created_by uuid NOT NULL REFERENCES carlina.users (user_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_selection_policies_version_positive CHECK (version > 0),
    CONSTRAINT source_selection_policies_name_format CHECK (
        name = btrim(name) AND length(name) BETWEEN 1 AND 200
    ),
    CONSTRAINT source_selection_policies_default_action_value CHECK (
        default_action IN ('include', 'exclude')
    ),
    CONSTRAINT source_selection_policies_case_mode_value CHECK (
        case_mode IN ('sensitive', 'folded')
    ),
    CONSTRAINT source_selection_policies_digest_format CHECK (
        definition_digest ~ '^[0-9a-f]{64}$'
    ),
    UNIQUE (source_binding_id, version),
    UNIQUE (source_binding_id, definition_digest),
    UNIQUE (policy_id, source_binding_id),
    UNIQUE (policy_id, source_binding_id, definition_digest)
);

CREATE TABLE carlina.source_selection_rules (
    rule_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    policy_id uuid NOT NULL,
    source_binding_id uuid NOT NULL,
    ordinal smallint NOT NULL,
    action text NOT NULL,
    matcher text NOT NULL,
    pattern text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_selection_rules_policy_binding_fk
        FOREIGN KEY (policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies (policy_id, source_binding_id)
        ON DELETE CASCADE,
    CONSTRAINT source_selection_rules_ordinal_bounds CHECK (
        ordinal BETWEEN 0 AND 127
    ),
    CONSTRAINT source_selection_rules_action_value CHECK (
        action IN ('include', 'exclude')
    ),
    CONSTRAINT source_selection_rules_matcher_value CHECK (
        matcher IN ('exact', 'prefix', 'glob', 'regex')
    ),
    CONSTRAINT source_selection_rules_pattern_format CHECK (
        octet_length(pattern) BETWEEN 1 AND 1024
    ),
    UNIQUE (policy_id, ordinal),
    UNIQUE (rule_id, policy_id, source_binding_id)
);

CREATE FUNCTION carlina.reject_source_selection_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'source selection definitions and activation audit rows are immutable; create a new policy version'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER source_selection_policies_immutable
    BEFORE UPDATE OR DELETE ON carlina.source_selection_policies
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_selection_mutation();

CREATE TRIGGER source_selection_rules_immutable
    BEFORE UPDATE OR DELETE ON carlina.source_selection_rules
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_selection_mutation();

INSERT INTO carlina.source_selection_policies (
    source_binding_id, version, name, default_action, case_mode,
    definition_digest, created_by, created_at
)
SELECT
    binding.source_binding_id,
    1,
    'All folders',
    'include',
    'sensitive',
    'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff',
    connector.user_id,
    binding.created_at
FROM carlina.source_bindings AS binding
JOIN carlina.source_grants AS source_grant
  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
JOIN carlina.connector_accounts AS connector
  ON connector.connector_account_id = source_grant.connector_account_id;

UPDATE carlina.source_bindings AS binding
SET active_policy_id = policy.policy_id,
    activated_at = binding.created_at
FROM carlina.source_selection_policies AS policy
WHERE policy.source_binding_id = binding.source_binding_id
  AND policy.version = 1;

ALTER TABLE carlina.source_bindings
    ADD CONSTRAINT source_bindings_active_policy_binding_fk
    FOREIGN KEY (active_policy_id, source_binding_id)
    REFERENCES carlina.source_selection_policies (policy_id, source_binding_id)
    DEFERRABLE INITIALLY DEFERRED,
    ALTER COLUMN active_policy_id SET NOT NULL;

DO $$
DECLARE
    invalid_object record;
BEGIN
    SELECT object.source_object_id, object.path, source_grant.source_grant_id, source_grant.root_path
    INTO invalid_object
    FROM carlina.source_objects AS object
    JOIN carlina.source_grants AS source_grant
      ON source_grant.source_grant_id = object.source_grant_id
    CROSS JOIN LATERAL (
        SELECT carlina.canonical_nextcloud_root_reference(source_grant.root_path) AS root_path
    ) AS root
    WHERE NOT (
        root.root_path = '/'
        OR (
            left(object.path, length(root.root_path)) = root.root_path
            AND (
                length(object.path) = length(root.root_path)
                OR substr(object.path, length(root.root_path) + 1, 1) = '/'
            )
        )
    )
    LIMIT 1;

    IF FOUND THEN
        RAISE EXCEPTION 'source object % path % is outside source grant % root %',
            invalid_object.source_object_id,
            invalid_object.path,
            invalid_object.source_grant_id,
            invalid_object.root_path
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE TABLE carlina.source_selection_decisions (
    source_object_id uuid NOT NULL REFERENCES carlina.source_objects (source_object_id) ON DELETE CASCADE,
    policy_id uuid NOT NULL,
    source_binding_id uuid NOT NULL,
    normalized_path text NOT NULL,
    action text NOT NULL,
    winning_rule_ordinal smallint,
    evaluated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (source_object_id, policy_id),
    CONSTRAINT source_selection_decisions_policy_binding_fk
        FOREIGN KEY (policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies (policy_id, source_binding_id)
        ON DELETE CASCADE,
    CONSTRAINT source_selection_decisions_winning_rule_fk
        FOREIGN KEY (policy_id, winning_rule_ordinal)
        REFERENCES carlina.source_selection_rules (policy_id, ordinal),
    CONSTRAINT source_selection_decisions_normalized_path_format CHECK (
        octet_length(normalized_path) BETWEEN 1 AND 4096
        AND normalized_path LIKE '/%'
        AND position(E'\\' IN normalized_path) = 0
        AND normalized_path !~ '//'
        AND normalized_path !~ E'(^|/)(\\.{1,2})(/|$)'
    ),
    CONSTRAINT source_selection_decisions_action_value CHECK (
        action IN ('include', 'exclude')
    ),
    CONSTRAINT source_selection_decisions_winning_rule_ordinal_bounds CHECK (
        winning_rule_ordinal IS NULL OR winning_rule_ordinal BETWEEN 0 AND 127
    )
);

INSERT INTO carlina.source_selection_decisions (
    source_object_id, policy_id, source_binding_id, normalized_path,
    action, winning_rule_ordinal, evaluated_at
)
SELECT
    object.source_object_id,
    policy.policy_id,
    binding.source_binding_id,
    CASE
        WHEN binding.root_reference = '/' THEN object.path
        WHEN object.path = binding.root_reference THEN '/'
        ELSE substr(object.path, length(binding.root_reference) + 1)
    END,
    'include',
    NULL,
    clock_timestamp()
FROM carlina.source_objects AS object
JOIN carlina.source_bindings AS binding
  ON binding.nextcloud_source_grant_id = object.source_grant_id
JOIN carlina.source_selection_policies AS policy
  ON policy.policy_id = binding.active_policy_id
 AND policy.source_binding_id = binding.source_binding_id;

CREATE TABLE carlina.source_selection_activations (
    activation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    previous_policy_id uuid,
    new_policy_id uuid NOT NULL,
    generation bigint NOT NULL,
    activated_by uuid NOT NULL REFERENCES carlina.users (user_id),
    request_id text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_selection_activations_previous_policy_fk
        FOREIGN KEY (previous_policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies (policy_id, source_binding_id)
        ON DELETE CASCADE,
    CONSTRAINT source_selection_activations_new_policy_fk
        FOREIGN KEY (new_policy_id, source_binding_id)
        REFERENCES carlina.source_selection_policies (policy_id, source_binding_id)
        ON DELETE CASCADE,
    CONSTRAINT source_selection_activations_generation_positive CHECK (generation > 0),
    CONSTRAINT source_selection_activations_request_id_format CHECK (
        request_id = btrim(request_id) AND length(request_id) BETWEEN 1 AND 200
    ),
    UNIQUE (source_binding_id, generation),
    UNIQUE (source_binding_id, generation, new_policy_id)
);

CREATE TRIGGER source_selection_activations_immutable
    BEFORE UPDATE OR DELETE ON carlina.source_selection_activations
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_selection_mutation();

INSERT INTO carlina.source_selection_activations (
    source_binding_id, previous_policy_id, new_policy_id, generation,
    activated_by, request_id, created_at
)
SELECT
    binding.source_binding_id,
    NULL,
    binding.active_policy_id,
    binding.selection_generation,
    connector.user_id,
    'migration-000012-initial',
    binding.activated_at
FROM carlina.source_bindings AS binding
JOIN carlina.source_grants AS source_grant
  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
JOIN carlina.connector_accounts AS connector
  ON connector.connector_account_id = source_grant.connector_account_id;

ALTER TABLE carlina.source_bindings
    ADD CONSTRAINT source_bindings_active_selection_fk
    FOREIGN KEY (source_binding_id, selection_generation, active_policy_id)
    REFERENCES carlina.source_selection_activations (
        source_binding_id, generation, new_policy_id
    )
    DEFERRABLE INITIALLY DEFERRED;

ALTER TABLE carlina.source_scans
    ADD COLUMN source_binding_id uuid,
    ADD COLUMN selection_policy_id uuid,
    ADD COLUMN selection_generation bigint,
    ADD COLUMN selection_digest character(64);

UPDATE carlina.source_scans AS scan
SET source_binding_id = binding.source_binding_id,
    selection_policy_id = policy.policy_id,
    selection_generation = binding.selection_generation,
    selection_digest = policy.definition_digest
FROM carlina.source_bindings AS binding
JOIN carlina.source_selection_policies AS policy
  ON policy.policy_id = binding.active_policy_id
 AND policy.source_binding_id = binding.source_binding_id
WHERE binding.nextcloud_source_grant_id = scan.source_grant_id;

ALTER TABLE carlina.source_scans
    ALTER COLUMN source_binding_id SET NOT NULL,
    ALTER COLUMN selection_policy_id SET NOT NULL,
    ALTER COLUMN selection_generation SET NOT NULL,
    ALTER COLUMN selection_digest SET NOT NULL,
    ADD CONSTRAINT source_scans_binding_grant_fk
    FOREIGN KEY (source_binding_id, source_grant_id)
    REFERENCES carlina.source_bindings (source_binding_id, nextcloud_source_grant_id)
    ON DELETE CASCADE,
    ADD CONSTRAINT source_scans_selection_activation_fk
    FOREIGN KEY (source_binding_id, selection_generation, selection_policy_id)
    REFERENCES carlina.source_selection_activations (
        source_binding_id, generation, new_policy_id
    ) ON DELETE CASCADE,
    ADD CONSTRAINT source_scans_selection_policy_digest_fk
    FOREIGN KEY (selection_policy_id, source_binding_id, selection_digest)
    REFERENCES carlina.source_selection_policies (
        policy_id, source_binding_id, definition_digest
    ) ON DELETE CASCADE,
    ADD CONSTRAINT source_scans_selection_generation_positive CHECK (
        selection_generation > 0
    ),
    ADD CONSTRAINT source_scans_selection_digest_format CHECK (
        selection_digest ~ '^[0-9a-f]{64}$'
    );

ALTER TABLE carlina.source_materializations
    ADD COLUMN source_binding_id uuid,
    ADD COLUMN selection_policy_id uuid,
    ADD COLUMN selection_generation bigint,
    ADD COLUMN selection_digest character(64);

UPDATE carlina.source_materializations AS materialization
SET source_binding_id = binding.source_binding_id,
    selection_policy_id = policy.policy_id,
    selection_generation = binding.selection_generation,
    selection_digest = policy.definition_digest
FROM carlina.source_objects AS object
JOIN carlina.source_bindings AS binding
  ON binding.nextcloud_source_grant_id = object.source_grant_id
JOIN carlina.source_selection_policies AS policy
  ON policy.policy_id = binding.active_policy_id
 AND policy.source_binding_id = binding.source_binding_id
WHERE object.source_object_id = materialization.source_object_id;

ALTER TABLE carlina.source_materializations
    ALTER COLUMN source_binding_id SET NOT NULL,
    ALTER COLUMN selection_policy_id SET NOT NULL,
    ALTER COLUMN selection_generation SET NOT NULL,
    ALTER COLUMN selection_digest SET NOT NULL,
    ADD CONSTRAINT source_materializations_selection_activation_fk
    FOREIGN KEY (source_binding_id, selection_generation, selection_policy_id)
    REFERENCES carlina.source_selection_activations (
        source_binding_id, generation, new_policy_id
    ) ON DELETE CASCADE,
    ADD CONSTRAINT source_materializations_selection_policy_digest_fk
    FOREIGN KEY (selection_policy_id, source_binding_id, selection_digest)
    REFERENCES carlina.source_selection_policies (
        policy_id, source_binding_id, definition_digest
    ) ON DELETE CASCADE,
    ADD CONSTRAINT source_materializations_selection_decision_fk
    FOREIGN KEY (source_object_id, selection_policy_id)
    REFERENCES carlina.source_selection_decisions (source_object_id, policy_id)
    ON DELETE CASCADE,
    ADD CONSTRAINT source_materializations_selection_generation_positive CHECK (
        selection_generation > 0
    ),
    ADD CONSTRAINT source_materializations_selection_digest_format CHECK (
        selection_digest ~ '^[0-9a-f]{64}$'
    );

CREATE INDEX source_bindings_active_library
    ON carlina.source_bindings (library_id, kind, source_binding_id)
    WHERE state = 'active';

CREATE INDEX source_bindings_active_nextcloud_grant
    ON carlina.source_bindings (nextcloud_source_grant_id, source_binding_id)
    WHERE state = 'active' AND nextcloud_source_grant_id IS NOT NULL;

CREATE INDEX source_selection_decisions_binding_policy_action
    ON carlina.source_selection_decisions (
        source_binding_id, policy_id, action, source_object_id
    );

CREATE INDEX source_scans_binding_policy_created
    ON carlina.source_scans (
        source_binding_id, selection_policy_id, created_at DESC, scan_id
    );

CREATE INDEX source_materializations_selection_created
    ON carlina.source_materializations (
        source_binding_id, selection_policy_id, created_at DESC, materialization_id
    );

CREATE FUNCTION carlina.provision_nextcloud_source_selection_binding()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    default_policy_id uuid := gen_random_uuid();
    owner_user_id uuid;
    existing_binding_id uuid;
BEGIN
    SELECT connector.user_id
    INTO owner_user_id
    FROM carlina.connector_accounts AS connector
    WHERE connector.connector_account_id = NEW.connector_account_id;

    IF owner_user_id IS NULL THEN
        RAISE EXCEPTION 'source grant % has no connector owner', NEW.source_grant_id
            USING ERRCODE = '23503';
    END IF;

    INSERT INTO carlina.source_bindings (
        source_binding_id, library_id, kind, nextcloud_source_grant_id,
        root_reference, state, active_policy_id, selection_generation,
        activated_at, created_at, updated_at
    ) VALUES (
        NEW.source_grant_id,
        NEW.library_id,
        'nextcloud_dav',
        NEW.source_grant_id,
        carlina.canonical_nextcloud_root_reference(NEW.root_path),
        NEW.state,
        default_policy_id,
        1,
        NEW.created_at,
        NEW.created_at,
        NEW.updated_at
    )
    ON CONFLICT (nextcloud_source_grant_id) DO NOTHING;

    IF NOT FOUND THEN
        SELECT binding.source_binding_id
        INTO existing_binding_id
        FROM carlina.source_bindings AS binding
        WHERE binding.nextcloud_source_grant_id = NEW.source_grant_id
          AND binding.source_binding_id = NEW.source_grant_id
          AND binding.kind = 'nextcloud_dav'
          AND binding.library_id = NEW.library_id
          AND binding.root_reference = carlina.canonical_nextcloud_root_reference(NEW.root_path)
          AND binding.state = NEW.state;
        IF existing_binding_id IS NULL THEN
            RAISE EXCEPTION 'source grant % conflicts with a non-canonical source binding', NEW.source_grant_id
                USING ERRCODE = '23505';
        END IF;
        RETURN NEW;
    END IF;

    INSERT INTO carlina.source_selection_policies (
        policy_id, source_binding_id, version, name, default_action, case_mode,
        definition_digest, created_by, created_at
    ) VALUES (
        default_policy_id,
        NEW.source_grant_id,
        1,
        'All folders',
        'include',
        'sensitive',
        'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff',
        owner_user_id,
        NEW.created_at
    );

    INSERT INTO carlina.source_selection_activations (
        source_binding_id, previous_policy_id, new_policy_id, generation,
        activated_by, request_id, created_at
    ) VALUES (
        NEW.source_grant_id,
        NULL,
        default_policy_id,
        1,
        owner_user_id,
        'source-grant-initial',
        NEW.created_at
    );

    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.synchronize_nextcloud_source_selection_binding()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    binding_id uuid;
BEGIN
    IF OLD.root_path IS DISTINCT FROM NEW.root_path
        OR OLD.library_id IS DISTINCT FROM NEW.library_id THEN
        RAISE EXCEPTION 'source grant % root path and library are immutable after binding activation',
            NEW.source_grant_id
            USING ERRCODE = '55000';
    END IF;

    UPDATE carlina.source_bindings AS binding
    SET state = NEW.state,
        updated_at = clock_timestamp()
    WHERE binding.nextcloud_source_grant_id = NEW.source_grant_id
      AND binding.kind = 'nextcloud_dav'
    RETURNING binding.source_binding_id INTO binding_id;

    IF binding_id IS NULL OR binding_id <> NEW.source_grant_id THEN
        RAISE EXCEPTION 'source grant % does not have its canonical source binding', NEW.source_grant_id
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.seed_default_source_selection_decision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    binding_id uuid;
    active_policy_id uuid;
    root_path text;
    relative_path text;
BEGIN
    SELECT binding.source_binding_id, policy.policy_id, binding.root_reference
    INTO binding_id, active_policy_id, root_path
    FROM carlina.source_bindings AS binding
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE binding.nextcloud_source_grant_id = NEW.source_grant_id
      AND policy.default_action = 'include'
      AND NOT EXISTS (
          SELECT 1
          FROM carlina.source_selection_rules AS rule
          WHERE rule.policy_id = policy.policy_id
      );

    IF binding_id IS NULL THEN
        RETURN NEW;
    END IF;
    IF NOT (
        root_path = '/'
        OR (
            left(NEW.path, length(root_path)) = root_path
            AND (
                length(NEW.path) = length(root_path)
                OR substr(NEW.path, length(root_path) + 1, 1) = '/'
            )
        )
    ) THEN
        RAISE EXCEPTION 'source object % path % is outside its source binding root %',
            NEW.source_object_id, NEW.path, root_path
            USING ERRCODE = '23514';
    END IF;

    relative_path := CASE
        WHEN root_path = '/' THEN NEW.path
        WHEN NEW.path = root_path THEN '/'
        ELSE substr(NEW.path, length(root_path) + 1)
    END;

    INSERT INTO carlina.source_selection_decisions (
        source_object_id, policy_id, source_binding_id, normalized_path,
        action, winning_rule_ordinal, evaluated_at
    ) VALUES (
        NEW.source_object_id,
        active_policy_id,
        binding_id,
        relative_path,
        'include',
        NULL,
        clock_timestamp()
    )
    ON CONFLICT (source_object_id, policy_id) DO UPDATE
    SET source_binding_id = EXCLUDED.source_binding_id,
        normalized_path = EXCLUDED.normalized_path,
        action = EXCLUDED.action,
        winning_rule_ordinal = EXCLUDED.winning_rule_ordinal,
        evaluated_at = EXCLUDED.evaluated_at;

    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.populate_source_scan_selection_snapshot()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    expected_binding_id uuid;
    expected_policy_id uuid;
    expected_generation bigint;
    expected_digest character(64);
BEGIN
    SELECT binding.source_binding_id, policy.policy_id,
        binding.selection_generation, policy.definition_digest
    INTO expected_binding_id, expected_policy_id, expected_generation, expected_digest
    FROM carlina.source_bindings AS binding
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE binding.nextcloud_source_grant_id = NEW.source_grant_id;

    IF expected_binding_id IS NULL THEN
        RAISE EXCEPTION 'source scan grant % has no active source selection binding', NEW.source_grant_id
            USING ERRCODE = '23503';
    END IF;
    IF NEW.source_binding_id IS NULL AND NEW.selection_policy_id IS NULL
        AND NEW.selection_generation IS NULL AND NEW.selection_digest IS NULL THEN
        NEW.source_binding_id := expected_binding_id;
        NEW.selection_policy_id := expected_policy_id;
        NEW.selection_generation := expected_generation;
        NEW.selection_digest := expected_digest;
    ELSIF NEW.source_binding_id IS NULL OR NEW.selection_policy_id IS NULL
        OR NEW.selection_generation IS NULL OR NEW.selection_digest IS NULL THEN
        RAISE EXCEPTION 'source scan selection snapshot values must be omitted together'
            USING ERRCODE = '23514';
    ELSIF NEW.source_binding_id <> expected_binding_id
        OR NEW.selection_policy_id <> expected_policy_id
        OR NEW.selection_generation <> expected_generation
        OR NEW.selection_digest <> expected_digest THEN
        RAISE EXCEPTION 'source scan selection snapshot does not match grant % active selection', NEW.source_grant_id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.populate_source_materialization_selection_snapshot()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    expected_binding_id uuid;
    expected_policy_id uuid;
    expected_generation bigint;
    expected_digest character(64);
BEGIN
    SELECT binding.source_binding_id, policy.policy_id,
        binding.selection_generation, policy.definition_digest
    INTO expected_binding_id, expected_policy_id, expected_generation, expected_digest
    FROM carlina.source_objects AS object
    JOIN carlina.source_bindings AS binding
      ON binding.nextcloud_source_grant_id = object.source_grant_id
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE object.source_object_id = NEW.source_object_id;

    IF expected_binding_id IS NULL THEN
        RAISE EXCEPTION 'source materialization object % has no active source selection binding', NEW.source_object_id
            USING ERRCODE = '23503';
    END IF;
    IF NEW.source_binding_id IS NULL AND NEW.selection_policy_id IS NULL
        AND NEW.selection_generation IS NULL AND NEW.selection_digest IS NULL THEN
        NEW.source_binding_id := expected_binding_id;
        NEW.selection_policy_id := expected_policy_id;
        NEW.selection_generation := expected_generation;
        NEW.selection_digest := expected_digest;
    ELSIF NEW.source_binding_id IS NULL OR NEW.selection_policy_id IS NULL
        OR NEW.selection_generation IS NULL OR NEW.selection_digest IS NULL THEN
        RAISE EXCEPTION 'source materialization selection snapshot values must be omitted together'
            USING ERRCODE = '23514';
    ELSIF NEW.source_binding_id <> expected_binding_id
        OR NEW.selection_policy_id <> expected_policy_id
        OR NEW.selection_generation <> expected_generation
        OR NEW.selection_digest <> expected_digest THEN
        RAISE EXCEPTION 'source materialization selection snapshot does not match object % active selection', NEW.source_object_id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER source_grants_provision_selection_binding
    AFTER INSERT ON carlina.source_grants
    FOR EACH ROW EXECUTE FUNCTION carlina.provision_nextcloud_source_selection_binding();

CREATE TRIGGER source_grants_synchronize_selection_binding
    AFTER UPDATE OF state, root_path, library_id ON carlina.source_grants
    FOR EACH ROW
    WHEN (
        OLD.state IS DISTINCT FROM NEW.state
        OR OLD.root_path IS DISTINCT FROM NEW.root_path
        OR OLD.library_id IS DISTINCT FROM NEW.library_id
    )
    EXECUTE FUNCTION carlina.synchronize_nextcloud_source_selection_binding();

CREATE TRIGGER source_objects_seed_default_selection_decision
    AFTER INSERT OR UPDATE OF path, source_grant_id ON carlina.source_objects
    FOR EACH ROW EXECUTE FUNCTION carlina.seed_default_source_selection_decision();

CREATE TRIGGER source_scans_populate_selection_snapshot
    BEFORE INSERT ON carlina.source_scans
    FOR EACH ROW EXECUTE FUNCTION carlina.populate_source_scan_selection_snapshot();

CREATE TRIGGER source_materializations_populate_selection_snapshot
    BEFORE INSERT ON carlina.source_materializations
    FOR EACH ROW EXECUTE FUNCTION carlina.populate_source_materialization_selection_snapshot();

COMMENT ON TABLE carlina.source_bindings IS
    'Generic source roots; existing Nextcloud grants remain one concrete binding kind.';
COMMENT ON TABLE carlina.source_selection_policies IS
    'Immutable versioned relational include/exclude policy definitions without opaque policy JSON.';
COMMENT ON TABLE carlina.source_selection_rules IS
    'Ordered immutable exact, prefix, glob, and regex matchers for one source selection policy.';
COMMENT ON TABLE carlina.source_selection_decisions IS
    'Per-object evaluated selection facts keyed by immutable policy identity.';
COMMENT ON TABLE carlina.source_selection_activations IS
    'Append-only source selection activation audit; migration seeds request_id migration-000012-initial.';
