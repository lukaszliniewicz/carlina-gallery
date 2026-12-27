-- Schema 79: temporary DAV access denial preserves inventory and root identity.
ALTER TABLE carlina.source_grants DROP CONSTRAINT source_grants_state_value;
ALTER TABLE carlina.source_grants ADD CONSTRAINT source_grants_state_value CHECK (state IN ('active', 'inaccessible', 'revoked'));
ALTER TABLE carlina.source_grants DROP CONSTRAINT source_grants_revocation_shape;
ALTER TABLE carlina.source_grants ADD CONSTRAINT source_grants_revocation_shape CHECK (
    (state IN ('active', 'inaccessible') AND revoked_at IS NULL)
    OR (state = 'revoked' AND revoked_at IS NOT NULL)
);
ALTER TABLE carlina.source_bindings DROP CONSTRAINT source_bindings_state_value;
ALTER TABLE carlina.source_bindings ADD CONSTRAINT source_bindings_state_value CHECK (
    state IN ('active', 'revoked') OR (state = 'inaccessible' AND kind = 'nextcloud_dav')
);

ALTER TABLE carlina.source_scans ADD COLUMN connector_updated_at timestamptz;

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
    expected_connector_updated_at timestamptz;
BEGIN
    SELECT policy.policy_id, binding.selection_generation, policy.definition_digest,
        binding.kind, binding.nextcloud_source_grant_id
    INTO expected_policy_id, expected_generation, expected_digest, expected_kind, expected_grant_id
    FROM carlina.source_bindings AS binding
    JOIN carlina.source_selection_policies AS policy
      ON policy.policy_id = binding.active_policy_id
     AND policy.source_binding_id = binding.source_binding_id
    WHERE binding.source_binding_id = NEW.source_binding_id AND (binding.state = 'active' OR (binding.kind = 'nextcloud_dav' AND binding.state = 'inaccessible'));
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
    IF expected_kind = 'nextcloud_dav' THEN
        SELECT connector.updated_at INTO expected_connector_updated_at
        FROM carlina.source_grants source_grant
        JOIN carlina.connector_accounts connector ON connector.connector_account_id = source_grant.connector_account_id
        WHERE source_grant.source_grant_id = expected_grant_id;
        IF expected_connector_updated_at IS NULL THEN
            RAISE EXCEPTION 'DAV scan has no current connector witness' USING ERRCODE = '23503';
        END IF;
        IF NEW.connector_updated_at IS NOT NULL AND NEW.connector_updated_at IS DISTINCT FROM expected_connector_updated_at THEN
            RAISE EXCEPTION 'DAV scan connector witness does not match current authority' USING ERRCODE = '23514';
        END IF;
        NEW.connector_updated_at := expected_connector_updated_at;
    ELSIF NEW.connector_updated_at IS NOT NULL THEN
        RAISE EXCEPTION 'local scan cannot carry a DAV connector witness' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION carlina.reject_source_scan_connector_witness_mutation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.connector_updated_at IS DISTINCT FROM OLD.connector_updated_at THEN
        RAISE EXCEPTION 'source scan connector witness is immutable' USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER source_scans_connector_witness_immutable
BEFORE UPDATE OF connector_updated_at ON carlina.source_scans
FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_scan_connector_witness_mutation();

CREATE OR REPLACE FUNCTION carlina.nextcloud_origin_retirement_blocked_v1(target uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM carlina.external_identities i WHERE i.origin_revision_id=target AND i.provider='nextcloud' AND i.state='linked')
 OR EXISTS(SELECT 1 FROM carlina.connector_accounts a WHERE a.origin_revision_id=target AND a.provider='nextcloud' AND a.state IN ('active','reauthorization_required'))
 OR EXISTS(SELECT 1 FROM carlina.source_grants g JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id LEFT JOIN carlina.source_bindings b ON b.nextcloud_source_grant_id=g.source_grant_id WHERE a.origin_revision_id=target AND (g.state IN ('active','inaccessible') OR b.state IN ('active','inaccessible')))
 OR EXISTS(SELECT 1 FROM carlina.source_scans s JOIN carlina.source_grants g ON g.source_grant_id=s.source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=target AND s.state='running')
 OR EXISTS(SELECT 1 FROM carlina.source_preparations p JOIN carlina.source_bindings b ON b.source_binding_id=p.source_binding_id JOIN carlina.source_grants g ON g.source_grant_id=b.nextcloud_source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=target AND p.state IN ('queued','running'))
 OR EXISTS(SELECT 1 FROM carlina.source_materializations m JOIN carlina.source_objects o ON o.source_object_id=m.source_object_id JOIN carlina.connector_accounts a ON a.connector_account_id=o.connector_account_id WHERE a.origin_revision_id=target AND m.state='requested')
 OR EXISTS(SELECT 1 FROM carlina.upload_intents u JOIN carlina.source_bindings b ON b.source_binding_id=u.source_binding_id JOIN carlina.source_grants g ON g.source_grant_id=b.nextcloud_source_grant_id JOIN carlina.connector_accounts a ON a.connector_account_id=g.connector_account_id WHERE a.origin_revision_id=target AND (u.state IN ('receiving','publishing','inspecting','reconciling') OR u.remote_outcome='pending'))
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_targets t JOIN carlina.connector_accounts a ON a.connector_account_id=t.connector_account_id LEFT JOIN carlina.nextcloud_mutation_credential_holds h ON h.mutation_id=t.mutation_id LEFT JOIN carlina.nextcloud_mutation_remote_states r ON r.mutation_id=t.mutation_id WHERE a.origin_revision_id=target AND ((h.mutation_id IS NOT NULL AND h.released_at IS NULL) OR r.state IN ('request_started','reconcile_required')))
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_origin_validation_attempts v WHERE v.origin_revision_id=target AND v.state IN ('starting','pending','ready_succeeded','ready_failed'))
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_credential_cleanups c WHERE c.origin_revision_id=target AND c.state='pending')
 OR EXISTS(SELECT 1 FROM carlina.nextcloud_login_flows f WHERE f.origin_revision_id=target AND f.state='pending')
 OR EXISTS(SELECT 1 FROM carlina.installation i JOIN carlina.nextcloud_runtime_revisions s ON s.revision_id=i.nextcloud_runtime_revision_id WHERE i.singleton AND s.origin_revision_id=target AND i.nextcloud_runtime_generation>0)
$$;
