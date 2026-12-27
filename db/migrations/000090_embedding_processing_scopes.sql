-- Approval is run-scoped and immutable. Existing vectors are intentionally left
-- alone; historical runs remain readable but cannot publish new processing.
ALTER TABLE carlina.embedding_provider_profiles
  ADD COLUMN requires_disclosure boolean NOT NULL DEFAULT true;
ALTER TABLE carlina.embedding_runs
  ADD COLUMN processing_scope_version smallint NOT NULL DEFAULT 0,
  ADD COLUMN allow_managed boolean NOT NULL DEFAULT false,
  ADD COLUMN disclosure_approved boolean NOT NULL DEFAULT false,
  ADD COLUMN processing_provider_config_digest character(64),
  ADD CONSTRAINT embedding_processing_scope_shape CHECK (
    (processing_scope_version=0 AND processing_provider_config_digest IS NULL)
    OR (processing_scope_version=1 AND processing_provider_config_digest IS NOT NULL
      AND processing_provider_config_digest ~ '^[0-9a-f]{64}$')),
  ADD CONSTRAINT embedding_runs_processing_library_unique UNIQUE(run_id,library_id);
CREATE TABLE carlina.embedding_run_source_scopes (
  run_id uuid NOT NULL,
  library_id uuid NOT NULL,
  source_binding_id uuid NOT NULL,
  authority_revision bigint NOT NULL CHECK(authority_revision>0),
  selection_policy_id uuid NOT NULL,
  selection_generation bigint NOT NULL CHECK(selection_generation>0),
  processing_generation bigint NOT NULL CHECK(processing_generation>=0),
  processing_policy_id uuid,
  captured_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(run_id,source_binding_id),
  FOREIGN KEY(run_id,library_id) REFERENCES carlina.embedding_runs(run_id,library_id),
  FOREIGN KEY(source_binding_id,library_id) REFERENCES carlina.source_bindings(source_binding_id,library_id),
  FOREIGN KEY(selection_policy_id,source_binding_id) REFERENCES carlina.source_selection_policies(policy_id,source_binding_id),
  FOREIGN KEY(processing_policy_id) REFERENCES carlina.source_processing_policies(policy_id),
  CHECK(processing_generation>0 OR processing_policy_id IS NULL)
);
CREATE FUNCTION carlina.guard_embedding_processing_scope() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='UPDATE' AND (NEW.processing_scope_version IS DISTINCT FROM OLD.processing_scope_version
    OR NEW.allow_managed IS DISTINCT FROM OLD.allow_managed
    OR NEW.disclosure_approved IS DISTINCT FROM OLD.disclosure_approved
    OR NEW.processing_provider_config_digest IS DISTINCT FROM OLD.processing_provider_config_digest) THEN
    RAISE EXCEPTION 'embedding processing approval is immutable' USING ERRCODE='55000';
  END IF;
  IF (TG_OP='INSERT' OR (TG_OP='UPDATE' AND OLD.state NOT IN ('ready','ready_partial') AND NEW.state IN ('ready','ready_partial'))) AND (NEW.processing_scope_version<>1 OR NOT EXISTS (
    SELECT 1 FROM carlina.embedding_spaces s JOIN carlina.embedding_provider_profiles p ON p.provider_id=s.provider_id
    WHERE s.space_id=NEW.space_id AND ((NOT (NEW.disclosure_approved OR p.requires_disclosure) AND TG_OP<>'INSERT') OR p.config_digest=NEW.processing_provider_config_digest)
      AND (NOT p.requires_disclosure OR NEW.disclosure_approved))) THEN
    RAISE EXCEPTION 'embedding processing requires exact destination approval' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER embedding_runs_processing_scope_guard BEFORE INSERT OR UPDATE ON carlina.embedding_runs
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_processing_scope();
CREATE TRIGGER embedding_run_source_scopes_immutable BEFORE UPDATE OR DELETE ON carlina.embedding_run_source_scopes
  FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_selection_mutation();

ALTER TABLE carlina.embedding_run_items
  ADD COLUMN source_attachment_generation bigint CHECK(source_attachment_generation>=0),
  ADD COLUMN processing_source_binding_id uuid,
  ADD COLUMN processing_eligible boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT embedding_run_item_processing_binding_fk FOREIGN KEY(run_id,processing_source_binding_id)
    REFERENCES carlina.embedding_run_source_scopes(run_id,source_binding_id);
CREATE FUNCTION carlina.guard_embedding_item_processing_tuple() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.library_id IS DISTINCT FROM OLD.library_id
    OR NEW.space_id IS DISTINCT FROM OLD.space_id OR NEW.generation_token IS DISTINCT FROM OLD.generation_token
    OR NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.revision_id IS DISTINCT FROM OLD.revision_id
    OR NEW.source_attachment_generation IS DISTINCT FROM OLD.source_attachment_generation
    OR NEW.processing_source_binding_id IS DISTINCT FROM OLD.processing_source_binding_id
    OR (OLD.processing_eligible AND NOT NEW.processing_eligible) THEN
    RAISE EXCEPTION 'embedding processing item tuple is immutable' USING ERRCODE='55000';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER embedding_items_processing_tuple_immutable BEFORE UPDATE ON carlina.embedding_run_items
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_item_processing_tuple();

-- This is a publication backstop, not a SQL implementation of folder rules.
-- Go evaluates the shared immutable policy matcher under these binding locks.
CREATE FUNCTION carlina.require_embedding_processing_item(p_run uuid,p_asset uuid,p_revision uuid) RETURNS void LANGUAGE plpgsql AS $$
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
      AND (binding.kind<>'local_readonly' OR binding.runtime_available)
      AND EXISTS (SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=p_asset AND attached.library_id=r.library_id
        AND attached.source_binding_id=scope.source_binding_id)
    FOR SHARE OF binding;
    IF s.run_id IS NULL THEN RAISE EXCEPTION 'embedding source publication approval is stale' USING ERRCODE='23514'; END IF;
  END IF;
END; $$;
CREATE FUNCTION carlina.guard_embedding_processing_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME='asset_embeddings' THEN
    PERFORM carlina.require_embedding_processing_item(NEW.run_id,NEW.asset_id,NEW.revision_id);
  ELSIF NEW.state='succeeded' AND OLD.state<>'succeeded' THEN
    PERFORM carlina.require_embedding_processing_item(NEW.run_id,NEW.asset_id,NEW.revision_id);
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER asset_embeddings_processing_publication_guard BEFORE INSERT ON carlina.asset_embeddings
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_processing_publication();
CREATE TRIGGER embedding_items_processing_publication_guard BEFORE UPDATE OF state ON carlina.embedding_run_items
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_processing_publication();

CREATE FUNCTION carlina.guard_embedding_source_scope_insert() RETURNS trigger LANGUAGE plpgsql AS $$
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
        AND (binding.kind<>'local_readonly' OR binding.runtime_available)
        AND (NEW.processing_policy_id IS NULL OR EXISTS(SELECT 1 FROM carlina.source_processing_policies policy
          WHERE policy.policy_id=NEW.processing_policy_id AND policy.source_binding_id=NEW.source_binding_id AND policy.purpose='embedding'))
      FOR SHARE OF binding) THEN
    RAISE EXCEPTION 'embedding source enrollment requires exact initial approval' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER embedding_source_scopes_insert_guard BEFORE INSERT ON carlina.embedding_run_source_scopes
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_source_scope_insert();

-- Queue success is the final publication acknowledgement. Keep schema55's
-- exact lease/vector witness guard and add the processing envelope as well.
CREATE FUNCTION carlina.guard_embedding_processing_job_publication() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE item_row record;
BEGIN
  IF NEW.state='succeeded' AND OLD.state<>'succeeded' AND NEW.queue='embedding'
    AND NEW.kind='embedding.asset' AND COALESCE(NEW.result->>'embedded','false')='true' THEN
    SELECT run_id,asset_id,revision_id INTO item_row FROM carlina.embedding_run_items
      WHERE job_id=NEW.job_id AND state='succeeded';
    IF item_row.run_id IS NULL THEN
      RAISE EXCEPTION 'embedding job requires processing publication witness' USING ERRCODE='23514';
    END IF;
    PERFORM carlina.require_embedding_processing_item(item_row.run_id,item_row.asset_id,item_row.revision_id);
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER jobs_embedding_processing_scope_success_guard BEFORE UPDATE OF state ON carlina.jobs
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_processing_job_publication();
