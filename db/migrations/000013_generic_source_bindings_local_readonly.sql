-- Source bindings become the provider-neutral runtime identity.  DAV keeps its
-- historical grant ID as the binding ID; local bindings have no grant/connector.
ALTER TABLE carlina.source_bindings
    ADD COLUMN created_by uuid REFERENCES carlina.users (user_id) ON DELETE RESTRICT,
    ADD COLUMN provenance text NOT NULL DEFAULT 'migration-000013',
    ADD COLUMN authority_revision bigint NOT NULL DEFAULT 1,
    ADD COLUMN next_reconcile_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    ADD COLUMN reconcile_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN reconcile_job_id uuid REFERENCES carlina.jobs (job_id) ON DELETE SET NULL,
    ADD COLUMN root_fingerprint character(64),
    ADD COLUMN runtime_available boolean NOT NULL DEFAULT FALSE,
    ADD CONSTRAINT source_bindings_provenance_format CHECK (
        provenance = btrim(provenance) AND length(provenance) BETWEEN 1 AND 200
    ),
    ADD CONSTRAINT source_bindings_authority_revision_positive CHECK (authority_revision > 0),
    ADD CONSTRAINT source_bindings_reconcile_generation_nonnegative CHECK (reconcile_generation >= 0),
    ADD CONSTRAINT source_bindings_reconcile_job_unique UNIQUE (reconcile_job_id),
    ADD CONSTRAINT source_bindings_root_fingerprint_format CHECK (
        root_fingerprint IS NULL OR root_fingerprint ~ '^[0-9a-f]{64}$'
    );

UPDATE carlina.source_bindings AS binding
SET state = source_grant.state,
    created_by = connector.user_id,
    provenance = 'nextcloud-dav-migration-000013',
    authority_revision = source_grant.grant_revision,
    next_reconcile_at = source_grant.next_reconcile_at,
    reconcile_generation = source_grant.reconcile_generation,
    reconcile_job_id = source_grant.reconcile_job_id,
    runtime_available = TRUE
FROM carlina.source_grants AS source_grant
JOIN carlina.connector_accounts AS connector
  ON connector.connector_account_id = source_grant.connector_account_id
WHERE binding.nextcloud_source_grant_id = source_grant.source_grant_id
  AND binding.kind = 'nextcloud_dav';

-- Migration 12's active-policy FK is deferred.  The backfill above touches
-- every binding and therefore queues deferred trigger events; PostgreSQL does
-- not permit the following ALTER TABLE while those events are pending.
-- Validate them now, while the historical DAV graph is still intact.
SET CONSTRAINTS ALL IMMEDIATE;

ALTER TABLE carlina.source_bindings
    ALTER COLUMN created_by SET NOT NULL,
    DROP CONSTRAINT source_bindings_kind_shape,
    ADD CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%'
            AND root_fingerprint IS NULL
            AND runtime_available)
        OR
        (kind = 'local_readonly'
            AND nextcloud_source_grant_id IS NULL
            AND root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
            AND root_fingerprint IS NOT NULL)
    );

CREATE INDEX source_bindings_reconcile_due
    ON carlina.source_bindings (next_reconcile_at, source_binding_id)
    WHERE state = 'active';

CREATE UNIQUE INDEX source_bindings_local_root_unique
    ON carlina.source_bindings (library_id, root_reference)
    WHERE kind = 'local_readonly' AND state = 'active';

-- A scan is source-binding scoped. DAV keeps its legacy source_grant_id for
-- compatibility; local scans have a NULL grant/connector provenance.
ALTER TABLE carlina.source_scans
    ALTER COLUMN source_grant_id DROP NOT NULL,
    ALTER COLUMN grant_revision DROP NOT NULL,
    ADD COLUMN authority_revision bigint;

UPDATE carlina.source_scans AS scan
SET authority_revision = binding.authority_revision
FROM carlina.source_bindings AS binding
WHERE binding.source_binding_id = scan.source_binding_id;

ALTER TABLE carlina.source_scans
    ALTER COLUMN authority_revision SET NOT NULL,
    DROP CONSTRAINT source_scans_binding_grant_fk,
    ADD CONSTRAINT source_scans_binding_fk
        FOREIGN KEY (source_binding_id)
        REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_scans_dav_grant_fk
        FOREIGN KEY (source_grant_id)
        REFERENCES carlina.source_grants (source_grant_id) ON DELETE CASCADE,
    ADD CONSTRAINT source_scans_authority_revision_positive CHECK (authority_revision > 0),
    ADD CONSTRAINT source_scans_provider_shape CHECK (
        (source_grant_id IS NULL AND grant_revision IS NULL)
        OR (source_grant_id IS NOT NULL AND grant_revision IS NOT NULL)
    );

CREATE UNIQUE INDEX source_scans_one_running_binding
    ON carlina.source_scans (source_binding_id)
    WHERE state = 'running';

CREATE INDEX source_scans_binding_authority_created
    ON carlina.source_scans (source_binding_id, authority_revision, created_at DESC, scan_id);

-- Objects preserve DAV provenance, but local objects bind directly to a source
-- binding. Local paths are canonical root-relative NFC paths; full NFC proof is
-- enforced at the Go provider boundary because PostgreSQL has no portable NFC
-- normalizer in the required extension set.
-- Drop the dependent asset FK before replacing the DAV object identity unique
-- constraint below; it is restored as both generic and DAV-compatible FKs.
ALTER TABLE carlina.source_assets
    DROP CONSTRAINT source_assets_source_identity_fk;

ALTER TABLE carlina.source_objects
    ADD COLUMN source_binding_id uuid,
    ALTER COLUMN source_grant_id DROP NOT NULL,
    ALTER COLUMN connector_account_id DROP NOT NULL,
    DROP CONSTRAINT source_objects_materialization_identity_unique,
    DROP CONSTRAINT source_objects_grant_identity_fk,
    DROP CONSTRAINT source_objects_identity_kind_value,
    ADD CONSTRAINT source_objects_identity_kind_value CHECK (
        identity_kind IN ('fileid', 'path', 'local_statx')
    );

UPDATE carlina.source_objects AS object
SET source_binding_id = binding.source_binding_id
FROM carlina.source_bindings AS binding
WHERE binding.nextcloud_source_grant_id = object.source_grant_id;

ALTER TABLE carlina.source_objects
    ALTER COLUMN source_binding_id SET NOT NULL,
    ADD CONSTRAINT source_objects_binding_library_fk
        FOREIGN KEY (source_binding_id, library_id)
        REFERENCES carlina.source_bindings (source_binding_id, library_id)
        ON DELETE CASCADE,
    ADD CONSTRAINT source_objects_binding_identity_unique
        UNIQUE (source_object_id, source_binding_id, library_id),
    ADD CONSTRAINT source_objects_dav_materialization_identity_unique
        UNIQUE (source_object_id, source_grant_id, connector_account_id, library_id),
    ADD CONSTRAINT source_objects_binding_external_identity_unique
        UNIQUE (source_binding_id, external_id),
    ADD CONSTRAINT source_objects_dav_grant_identity_fk
        FOREIGN KEY (source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_grants (source_grant_id, connector_account_id, library_id)
        ON DELETE CASCADE;

CREATE UNIQUE INDEX source_objects_active_binding_path
    ON carlina.source_objects (source_binding_id, path)
    WHERE state = 'active';

CREATE INDEX source_objects_binding_active
    ON carlina.source_objects (source_binding_id, state, source_object_id);

ALTER TABLE carlina.source_assets
    ADD COLUMN source_binding_id uuid,
    ALTER COLUMN source_grant_id DROP NOT NULL,
    ALTER COLUMN connector_account_id DROP NOT NULL;

UPDATE carlina.source_assets AS asset
SET source_binding_id = object.source_binding_id
FROM carlina.source_objects AS object
WHERE object.source_object_id = asset.source_object_id;

ALTER TABLE carlina.source_assets
    ALTER COLUMN source_binding_id SET NOT NULL,
    ADD CONSTRAINT source_assets_source_binding_identity_fk
        FOREIGN KEY (source_object_id, source_binding_id, library_id)
        REFERENCES carlina.source_objects (source_object_id, source_binding_id, library_id)
        ON DELETE CASCADE,
    ADD CONSTRAINT source_assets_dav_source_identity_fk
        FOREIGN KEY (source_object_id, source_grant_id, connector_account_id, library_id)
        REFERENCES carlina.source_objects (
            source_object_id, source_grant_id, connector_account_id, library_id
        ) ON DELETE CASCADE;

CREATE INDEX source_assets_binding_asset
    ON carlina.source_assets (source_binding_id, asset_id);

-- Provider identity and operator-root provenance are established exactly once.
-- State, authority and schedules are deliberately mutable; changing any of
-- these identity facts would make a previously approved source mean something
-- different without a new binding.
CREATE FUNCTION carlina.reject_source_binding_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.created_by IS DISTINCT FROM OLD.created_by
        OR NEW.provenance IS DISTINCT FROM OLD.provenance
        OR NEW.root_reference IS DISTINCT FROM OLD.root_reference
        OR NEW.root_fingerprint IS DISTINCT FROM OLD.root_fingerprint
        OR NEW.kind IS DISTINCT FROM OLD.kind
        OR NEW.library_id IS DISTINCT FROM OLD.library_id
        OR NEW.nextcloud_source_grant_id IS DISTINCT FROM OLD.nextcloud_source_grant_id THEN
        RAISE EXCEPTION 'source binding identity and provenance are immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER source_bindings_reject_identity_mutation
    BEFORE UPDATE OF created_by, provenance, root_reference, root_fingerprint, kind,
        library_id, nextcloud_source_grant_id ON carlina.source_bindings
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_binding_identity_mutation();

CREATE FUNCTION carlina.enforce_source_asset_provider_shape()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    binding_kind text;
    binding_library_id uuid;
    binding_grant_id uuid;
    object_binding_id uuid;
    object_library_id uuid;
    object_grant_id uuid;
    object_connector_id uuid;
BEGIN
    SELECT binding.kind, binding.library_id, binding.nextcloud_source_grant_id,
        object.source_binding_id, object.library_id, object.source_grant_id,
        object.connector_account_id
    INTO binding_kind, binding_library_id, binding_grant_id, object_binding_id,
        object_library_id, object_grant_id, object_connector_id
    FROM carlina.source_objects AS object
    JOIN carlina.source_bindings AS binding ON binding.source_binding_id = object.source_binding_id
    WHERE object.source_object_id = NEW.source_object_id;
    IF binding_kind IS NULL OR binding_library_id <> NEW.library_id
        OR object_binding_id <> NEW.source_binding_id OR object_library_id <> NEW.library_id THEN
        RAISE EXCEPTION 'source asset does not match its object binding' USING ERRCODE = '23503';
    END IF;
    IF binding_kind = 'nextcloud_dav' THEN
        IF NEW.source_grant_id IS NULL OR NEW.connector_account_id IS NULL
            OR NEW.source_grant_id <> binding_grant_id
            OR NEW.source_grant_id <> object_grant_id
            OR NEW.connector_account_id <> object_connector_id THEN
            RAISE EXCEPTION 'DAV source asset provenance does not match its binding' USING ERRCODE = '23514';
        END IF;
    ELSIF binding_kind = 'local_readonly' THEN
        IF NEW.source_grant_id IS NOT NULL OR NEW.connector_account_id IS NOT NULL
            OR object_grant_id IS NOT NULL OR object_connector_id IS NOT NULL THEN
            RAISE EXCEPTION 'local source asset must not carry DAV provenance' USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'source asset binding kind is invalid' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER source_assets_enforce_provider_shape
    BEFORE INSERT OR UPDATE OF source_object_id, source_binding_id, source_grant_id,
        connector_account_id, library_id ON carlina.source_assets
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_source_asset_provider_shape();

CREATE FUNCTION carlina.enforce_source_object_provider_shape()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    binding_kind text;
    binding_library_id uuid;
    binding_grant_id uuid;
BEGIN
    SELECT kind, library_id, nextcloud_source_grant_id
    INTO binding_kind, binding_library_id, binding_grant_id
    FROM carlina.source_bindings
    WHERE source_binding_id = NEW.source_binding_id;

    IF binding_kind IS NULL OR binding_library_id <> NEW.library_id THEN
        RAISE EXCEPTION 'source object binding is not live for its library' USING ERRCODE = '23503';
    END IF;
    IF binding_kind = 'nextcloud_dav' THEN
        IF NEW.source_grant_id IS NULL OR NEW.connector_account_id IS NULL
            OR NEW.source_grant_id <> binding_grant_id
            OR NEW.identity_kind NOT IN ('fileid', 'path') THEN
            RAISE EXCEPTION 'DAV source object provenance does not match its binding' USING ERRCODE = '23514';
        END IF;
    ELSIF binding_kind = 'local_readonly' THEN
        IF NEW.source_grant_id IS NOT NULL OR NEW.connector_account_id IS NOT NULL
            OR NEW.identity_kind <> 'local_statx'
            OR NEW.path !~ '^/([^/]+/)*[^/]+$'
            OR NEW.path LIKE '%//%' OR NEW.path LIKE '%\\%'
            OR NEW.path ~ '[[:cntrl:]]' OR NEW.path ~ E'(^|/)(\\.{1,2})(/|$)' THEN
            RAISE EXCEPTION 'local source object provenance or path is invalid' USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'source object binding kind is invalid' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER source_objects_enforce_provider_shape
    BEFORE INSERT OR UPDATE OF source_binding_id, source_grant_id, connector_account_id,
        library_id, identity_kind, path ON carlina.source_objects
    FOR EACH ROW EXECUTE FUNCTION carlina.enforce_source_object_provider_shape();

-- Rebind selection snapshots and automatic default decisions to the generic
-- binding, preserving the old DAV root-relative semantics.
CREATE OR REPLACE FUNCTION carlina.seed_default_source_selection_decision()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    binding_id uuid;
    binding_kind text;
    active_policy_id uuid;
    root_path text;
    relative_path text;
BEGIN
    SELECT binding.source_binding_id, binding.kind, policy.policy_id, binding.root_reference
    INTO binding_id, binding_kind, active_policy_id, root_path
    FROM carlina.source_bindings AS binding
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE binding.source_binding_id = NEW.source_binding_id
      AND policy.default_action = 'include'
      AND NOT EXISTS (
          SELECT 1 FROM carlina.source_selection_rules AS rule
          WHERE rule.policy_id = policy.policy_id
      );
    IF binding_id IS NULL THEN
        RETURN NEW;
    END IF;
    IF binding_kind = 'local_readonly' THEN
        relative_path := NEW.path;
    ELSIF root_path = '/' THEN
        relative_path := NEW.path;
    ELSIF NEW.path = root_path THEN
        relative_path := '/';
    ELSIF left(NEW.path, length(root_path) + 1) = root_path || '/' THEN
        relative_path := substr(NEW.path, length(root_path) + 1);
    ELSE
        RAISE EXCEPTION 'source object path is outside its source binding root' USING ERRCODE = '23514';
    END IF;
    INSERT INTO carlina.source_selection_decisions (
        source_object_id, policy_id, source_binding_id, normalized_path,
        action, winning_rule_ordinal, evaluated_at
    ) VALUES (NEW.source_object_id, active_policy_id, binding_id, relative_path,
        'include', NULL, clock_timestamp())
    ON CONFLICT (source_object_id, policy_id) DO UPDATE
    SET source_binding_id = EXCLUDED.source_binding_id,
        normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
        winning_rule_ordinal = EXCLUDED.winning_rule_ordinal,
        evaluated_at = EXCLUDED.evaluated_at;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.populate_source_scan_selection_snapshot()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    expected_policy_id uuid;
    expected_generation bigint;
    expected_digest character(64);
    expected_kind text;
    expected_grant_id uuid;
BEGIN
    SELECT policy.policy_id, binding.selection_generation, policy.definition_digest,
        binding.kind, binding.nextcloud_source_grant_id
    INTO expected_policy_id, expected_generation, expected_digest, expected_kind, expected_grant_id
    FROM carlina.source_bindings AS binding
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE binding.source_binding_id = NEW.source_binding_id AND binding.state = 'active';
    IF expected_policy_id IS NULL THEN
        RAISE EXCEPTION 'source scan has no active source selection binding' USING ERRCODE = '23503';
    END IF;
    IF (expected_kind = 'nextcloud_dav' AND NEW.source_grant_id IS DISTINCT FROM expected_grant_id)
        OR (expected_kind = 'local_readonly' AND NEW.source_grant_id IS NOT NULL) THEN
        RAISE EXCEPTION 'source scan provider provenance does not match its binding' USING ERRCODE = '23514';
    END IF;
    IF NEW.selection_policy_id IS NULL AND NEW.selection_generation IS NULL AND NEW.selection_digest IS NULL THEN
        NEW.selection_policy_id := expected_policy_id;
        NEW.selection_generation := expected_generation;
        NEW.selection_digest := expected_digest;
    ELSIF NEW.selection_policy_id IS NULL OR NEW.selection_generation IS NULL OR NEW.selection_digest IS NULL
        OR NEW.selection_policy_id <> expected_policy_id OR NEW.selection_generation <> expected_generation
        OR NEW.selection_digest <> expected_digest THEN
        RAISE EXCEPTION 'source scan selection snapshot does not match its active selection' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.populate_source_materialization_selection_snapshot()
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
      ON binding.source_binding_id = object.source_binding_id
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE object.source_object_id = NEW.source_object_id;
    IF expected_binding_id IS NULL THEN
        RAISE EXCEPTION 'source materialization object has no active source selection binding' USING ERRCODE = '23503';
    END IF;
    IF NEW.source_binding_id IS NULL AND NEW.selection_policy_id IS NULL
        AND NEW.selection_generation IS NULL AND NEW.selection_digest IS NULL THEN
        NEW.source_binding_id := expected_binding_id;
        NEW.selection_policy_id := expected_policy_id;
        NEW.selection_generation := expected_generation;
        NEW.selection_digest := expected_digest;
    ELSIF NEW.source_binding_id IS NULL OR NEW.selection_policy_id IS NULL
        OR NEW.selection_generation IS NULL OR NEW.selection_digest IS NULL
        OR NEW.source_binding_id <> expected_binding_id OR NEW.selection_policy_id <> expected_policy_id
        OR NEW.selection_generation <> expected_generation OR NEW.selection_digest <> expected_digest THEN
        RAISE EXCEPTION 'source materialization selection snapshot does not match its active selection' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER source_objects_seed_default_selection_decision ON carlina.source_objects;
CREATE TRIGGER source_objects_seed_default_selection_decision
    AFTER INSERT OR UPDATE OF path, source_grant_id, source_binding_id ON carlina.source_objects
    FOR EACH ROW EXECUTE FUNCTION carlina.seed_default_source_selection_decision();

-- Migration 12's DAV provisioning trigger predates mandatory binding
-- provenance and generic scheduling fields, so replace it rather than leaving
-- future DAV grants unable to create their compatibility bindings.
CREATE OR REPLACE FUNCTION carlina.provision_nextcloud_source_selection_binding()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    default_policy_id uuid := gen_random_uuid();
    owner_user_id uuid;
BEGIN
    SELECT connector.user_id INTO owner_user_id
    FROM carlina.connector_accounts AS connector
    WHERE connector.connector_account_id = NEW.connector_account_id;
    IF owner_user_id IS NULL THEN
        RAISE EXCEPTION 'source grant has no connector owner' USING ERRCODE = '23503';
    END IF;
    INSERT INTO carlina.source_bindings (
        source_binding_id, library_id, kind, nextcloud_source_grant_id,
        root_reference, state, active_policy_id, selection_generation,
        activated_at, created_at, updated_at, created_by, provenance,
        authority_revision, next_reconcile_at, reconcile_generation, reconcile_job_id,
        runtime_available
    ) VALUES (
        NEW.source_grant_id, NEW.library_id, 'nextcloud_dav', NEW.source_grant_id,
        carlina.canonical_nextcloud_root_reference(NEW.root_path), NEW.state,
        default_policy_id, 1, NEW.created_at, NEW.created_at, NEW.updated_at,
        owner_user_id, 'nextcloud-dav-grant', NEW.grant_revision,
        NEW.next_reconcile_at, NEW.reconcile_generation, NEW.reconcile_job_id, TRUE
    ) ON CONFLICT (nextcloud_source_grant_id) DO NOTHING;
    IF FOUND THEN
        INSERT INTO carlina.source_selection_policies (
            policy_id, source_binding_id, version, name, default_action, case_mode,
            definition_digest, created_by, created_at
        ) VALUES (
            default_policy_id, NEW.source_grant_id, 1, 'All folders', 'include', 'sensitive',
            'e546332b72dbb9c048b90c8b99e22f228607fab3f96ac288c6925b69a80387ff', owner_user_id, NEW.created_at
        );
        INSERT INTO carlina.source_selection_activations (
            source_binding_id, previous_policy_id, new_policy_id, generation, activated_by, request_id, created_at
        ) VALUES (NEW.source_grant_id, NULL, default_policy_id, 1, owner_user_id, 'source-grant-initial', NEW.created_at);
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON COLUMN carlina.source_bindings.root_reference IS
    'DAV: canonical DAV root. Local: operator manifest root ID; never a host path.';
COMMENT ON COLUMN carlina.source_bindings.root_fingerprint IS
    'Local source root identity calculated from root ID and opened canonical directory identity.';
COMMENT ON COLUMN carlina.source_bindings.runtime_available IS
    'Local binding is available only while the process-start manifest has the matching root identity; DAV is always true.';
COMMENT ON COLUMN carlina.source_objects.path IS
    'DAV: absolute canonical DAV path. Local: canonical NFC root-relative path with one leading slash.';
