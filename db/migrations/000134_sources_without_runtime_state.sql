-- Whether a source can be read is a matter of every scan now. Its photos stay in
-- any case, so nothing else has to know.
UPDATE carlina.source_bindings SET state = 'active' WHERE state = 'inaccessible';
UPDATE carlina.source_grants SET state = 'active' WHERE state = 'inaccessible';
ALTER TABLE carlina.source_bindings
    DROP CONSTRAINT source_bindings_state_value,
    ADD CONSTRAINT source_bindings_state_value CHECK (state IN ('active', 'revoked')),
    DROP CONSTRAINT source_bindings_kind_shape,
    DROP COLUMN runtime_available,
    ADD CONSTRAINT source_bindings_kind_shape CHECK (
        (kind = 'nextcloud_dav'
            AND nextcloud_source_grant_id IS NOT NULL
            AND root_reference LIKE '/%'
            AND local_root_path IS NULL)
        OR
        (kind = 'local_readonly'
            AND nextcloud_source_grant_id IS NULL
            AND root_reference ~ '^[a-z][a-z0-9_-]{0,63}$'
            AND local_root_path IS NOT NULL
            AND length(local_root_path) BETWEEN 1 AND 4096
            AND local_root_path LIKE '/%'
            AND local_root_path !~ '//'
            AND local_root_path !~ '(^|/)[.][.]?($|/)')
    );
ALTER TABLE carlina.source_grants
    DROP CONSTRAINT source_grants_revocation_shape,
    ADD CONSTRAINT source_grants_revocation_shape CHECK ((state = 'revoked') = (revoked_at IS NOT NULL)),
    DROP CONSTRAINT source_grants_state_value,
    ADD CONSTRAINT source_grants_state_value CHECK (state IN ('active', 'revoked'));

-- The rest is as before, without the column.
CREATE OR REPLACE FUNCTION carlina.provision_nextcloud_source_selection_binding() RETURNS trigger LANGUAGE plpgsql AS $$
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
        authority_revision
    ) VALUES (
        NEW.source_grant_id, NEW.library_id, 'nextcloud_dav', NEW.source_grant_id,
        carlina.canonical_nextcloud_root_reference(NEW.root_path), NEW.state,
        default_policy_id, 1, NEW.created_at, NEW.created_at, NEW.updated_at,
        owner_user_id, 'nextcloud-dav-grant', NEW.grant_revision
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

CREATE OR REPLACE FUNCTION carlina.analysis_grant_sources_current(p_access uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS(
 SELECT 1 FROM carlina.analysis_access_grants g CROSS JOIN LATERAL jsonb_array_elements(g.approved_sources) approved
 WHERE g.access_id=p_access AND NOT EXISTS(
 SELECT 1 FROM carlina.source_bindings b WHERE b.source_binding_id=(approved->>'id')::uuid AND b.library_id=g.library_id AND b.state='active'
 AND b.active_policy_id=(approved->>'policy_id')::uuid AND b.selection_generation=(approved->>'selection')::bigint AND b.authority_revision=(approved->>'authority')::bigint AND b.kind=approved->>'kind'
 AND ((b.kind='local_readonly' AND EXISTS(SELECT 1 FROM carlina.library_memberships m WHERE m.library_id=g.library_id AND m.user_id=g.user_id AND m.state='active' AND m.role='owner'))
 OR (b.kind='nextcloud_dav' AND b.nextcloud_source_grant_id=(approved->>'grant_id')::uuid AND EXISTS(SELECT 1 FROM carlina.source_grants sg JOIN carlina.connector_accounts c ON c.connector_account_id=sg.connector_account_id WHERE sg.source_grant_id=b.nextcloud_source_grant_id AND sg.library_id=g.library_id AND sg.state='active' AND sg.grant_revision=(approved->>'grant_revision')::bigint AND c.connector_account_id=(approved->>'connector_id')::uuid AND c.state='active' AND c.user_id=g.user_id))))
 ); $$;

CREATE OR REPLACE FUNCTION carlina.require_embedding_processing_item(p_run uuid,p_asset uuid,p_revision uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE r record; i record; s record;
BEGIN
  SELECT run.*,provider.config_digest,provider.requires_disclosure INTO r
  FROM carlina.embedding_runs run JOIN carlina.embedding_spaces space ON space.space_id=run.space_id
  JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
  WHERE run.run_id=p_run;
  SELECT * INTO i FROM carlina.embedding_run_items WHERE run_id=p_run AND asset_id=p_asset AND revision_id=p_revision;
  IF r.run_id IS NULL OR r.processing_scope_version<>1 OR ((r.disclosure_approved OR r.requires_disclosure) AND r.processing_provider_config_digest IS DISTINCT FROM r.config_digest)
    OR (r.requires_disclosure AND NOT r.disclosure_approved) OR i.run_id IS NULL OR NOT i.processing_eligible
    OR i.source_attachment_generation IS NULL OR NOT EXISTS (
      SELECT 1 FROM carlina.assets a WHERE a.asset_id=p_asset AND a.library_id=r.library_id
        AND a.state='active' AND a.current_revision_id=p_revision AND a.source_attachment_generation=i.source_attachment_generation) THEN
    RAISE EXCEPTION 'embedding publication processing scope is stale' USING ERRCODE='23514';
  END IF;
  IF i.processing_source_binding_id IS NULL THEN
    IF NOT r.allow_managed OR i.source_attachment_generation<>0 OR EXISTS (
      SELECT 1 FROM carlina.source_assets a WHERE a.asset_id=p_asset AND a.library_id=r.library_id) THEN
      RAISE EXCEPTION 'embedding managed publication was not approved' USING ERRCODE='23514';
    END IF;
  ELSE
    SELECT scope.* INTO s FROM carlina.embedding_run_source_scopes scope
    JOIN carlina.source_bindings binding ON binding.source_binding_id=scope.source_binding_id AND binding.library_id=scope.library_id
    LEFT JOIN carlina.source_processing_bindings head ON head.source_binding_id=scope.source_binding_id AND head.purpose='embedding'
    WHERE scope.run_id=p_run AND scope.source_binding_id=i.processing_source_binding_id
      AND binding.state='active' AND binding.authority_revision=scope.authority_revision
      AND binding.selection_generation=scope.selection_generation AND binding.active_policy_id=scope.selection_policy_id
      AND COALESCE(head.generation,0)=scope.processing_generation AND head.active_policy_id IS NOT DISTINCT FROM scope.processing_policy_id
      AND EXISTS (SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=p_asset AND attached.library_id=r.library_id
        AND attached.source_binding_id=scope.source_binding_id)
    FOR SHARE OF binding;
    IF s.run_id IS NULL THEN RAISE EXCEPTION 'embedding source publication approval is stale' USING ERRCODE='23514'; END IF;
  END IF;
END; $$;

CREATE OR REPLACE FUNCTION carlina.guard_embedding_source_scope_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM carlina.embedding_runs run WHERE run.run_id=NEW.run_id AND run.library_id=NEW.library_id
    AND run.processing_scope_version=1 AND run.state='building' AND run.root_job_id IS NULL)
    OR (SELECT count(*) FROM carlina.embedding_run_source_scopes WHERE run_id=NEW.run_id)>=256
    OR NOT EXISTS (
      SELECT 1 FROM carlina.source_bindings binding
      LEFT JOIN carlina.source_processing_bindings head ON head.source_binding_id=binding.source_binding_id AND head.purpose='embedding'
      WHERE binding.source_binding_id=NEW.source_binding_id AND binding.library_id=NEW.library_id AND binding.state='active'
        AND binding.authority_revision=NEW.authority_revision AND binding.selection_generation=NEW.selection_generation
        AND binding.active_policy_id=NEW.selection_policy_id AND COALESCE(head.generation,0)=NEW.processing_generation
        AND head.active_policy_id IS NOT DISTINCT FROM NEW.processing_policy_id
        AND (NEW.processing_policy_id IS NULL OR EXISTS(SELECT 1 FROM carlina.source_processing_policies policy
          WHERE policy.policy_id=NEW.processing_policy_id AND policy.source_binding_id=NEW.source_binding_id AND policy.purpose='embedding'))
      FOR SHARE OF binding) THEN
    RAISE EXCEPTION 'embedding source enrollment requires exact initial approval' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
