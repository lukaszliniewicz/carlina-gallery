-- Current-version baseline only. Preview embeddings cannot be retroactively
-- promoted to proven immutable facts. Rebuild this disposable embedding state.
DO $$ BEGIN
  IF EXISTS(SELECT 1 FROM carlina.embedding_runs) OR EXISTS(SELECT 1 FROM carlina.asset_embeddings) THEN
    RAISE EXCEPTION 'shared embedding facts require a current-version rebuild of nonempty embedding state' USING ERRCODE='55000';
  END IF;
END; $$;

CREATE TABLE carlina.embedding_facts (
  fact_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  library_id uuid NOT NULL REFERENCES carlina.libraries(library_id),
  space_id uuid NOT NULL,
  asset_id uuid NOT NULL,
  revision_id uuid NOT NULL,
  dimension integer NOT NULL,
  embedding vector NOT NULL,
  input_sha256 character(64) NOT NULL CHECK(input_sha256 ~ '^[0-9a-f]{64}$'),
  input_byte_length bigint NOT NULL CHECK(input_byte_length>0),
  origin_focal_revision bigint NOT NULL CHECK(origin_focal_revision>=0),
  origin_run_id uuid NOT NULL,
  origin_job_id uuid NOT NULL,
  origin_lease_token uuid NOT NULL,
  origin_runtime_generation bigint NOT NULL CHECK(origin_runtime_generation>=0),
  origin_actor_id uuid NOT NULL,
  origin_processing_scope jsonb NOT NULL CHECK(jsonb_typeof(origin_processing_scope)='object' AND octet_length(origin_processing_scope::text)<=4096),
  provider_config_digest character(64) NOT NULL CHECK(provider_config_digest ~ '^[0-9a-f]{64}$'),
  derivative_policy_id uuid NOT NULL,
  derivative_policy_binding_id uuid NOT NULL,
  derivative_policy_binding_generation bigint NOT NULL CHECK(derivative_policy_binding_generation>0),
  derivative_policy_definition_digest character(64) NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY(space_id,dimension) REFERENCES carlina.embedding_spaces(space_id,dimension),
  FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id),
  FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
  FOREIGN KEY(derivative_policy_binding_id,library_id,derivative_policy_binding_generation,derivative_policy_id,derivative_policy_definition_digest)
    REFERENCES carlina.library_derivative_policy_bindings(binding_id,library_id,generation,policy_id,policy_definition_digest),
  CHECK(vector_dims(embedding)=dimension),
  UNIQUE(fact_id,library_id,space_id,asset_id,revision_id,dimension,input_sha256,input_byte_length)
);
CREATE INDEX embedding_facts_exact_input ON carlina.embedding_facts(library_id,space_id,asset_id,revision_id,input_sha256,input_byte_length);
CREATE INDEX embedding_facts_origin_run ON carlina.embedding_facts(origin_run_id,fact_id);

ALTER TABLE carlina.asset_embeddings
  DROP COLUMN embedding;
ALTER TABLE carlina.asset_embeddings RENAME COLUMN embedding_job_id TO publication_job_id;
ALTER TABLE carlina.asset_embeddings RENAME COLUMN embedding_lease_token TO publication_lease_token;
ALTER TABLE carlina.asset_embeddings
  ADD COLUMN fact_id uuid NOT NULL,
  ADD COLUMN publication_runtime_generation bigint NOT NULL CHECK(publication_runtime_generation>=0),
  ALTER COLUMN publication_job_id SET NOT NULL,
  ALTER COLUMN publication_lease_token SET NOT NULL,
  ALTER COLUMN input_sha256 SET NOT NULL,
  ALTER COLUMN input_byte_length SET NOT NULL,
  ALTER COLUMN input_focal_revision SET NOT NULL,
  ADD CONSTRAINT asset_embeddings_fact_identity_fk FOREIGN KEY(fact_id,library_id,space_id,asset_id,revision_id,dimension,input_sha256,input_byte_length)
    REFERENCES carlina.embedding_facts(fact_id,library_id,space_id,asset_id,revision_id,dimension,input_sha256,input_byte_length);
CREATE INDEX asset_embeddings_fact_references ON carlina.asset_embeddings(fact_id,run_id);
ALTER TABLE carlina.embedding_run_source_scopes DROP CONSTRAINT embedding_run_source_scopes_run_id_library_id_fkey,
  ADD CONSTRAINT embedding_run_source_scopes_run_id_library_id_fkey FOREIGN KEY(run_id,library_id)
  REFERENCES carlina.embedding_runs(run_id,library_id) ON DELETE CASCADE;

-- Fixed database-derived, path-free provenance survives terminal job/header GC.
CREATE FUNCTION carlina.embedding_fact_processing_origin(p_run uuid,p_asset uuid) RETURNS jsonb LANGUAGE sql STABLE AS $$
 SELECT jsonb_build_object('source_attachment_generation',item.source_attachment_generation,
 'source_binding_id',item.processing_source_binding_id,'authority_revision',scope.authority_revision,
 'selection_policy_id',scope.selection_policy_id,'selection_generation',scope.selection_generation,
 'processing_policy_id',scope.processing_policy_id,'processing_generation',scope.processing_generation,
 'disclosure_approved',run.disclosure_approved)
 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id
 LEFT JOIN carlina.embedding_run_source_scopes scope ON scope.run_id=item.run_id AND scope.source_binding_id=item.processing_source_binding_id
 WHERE item.run_id=p_run AND item.asset_id=p_asset
$$;

-- Both publication producers prove the current run, input, policy, CPU intent,
-- runtime activation and exact still-running lease before writing membership.
CREATE FUNCTION carlina.require_embedding_publication(p_run uuid,p_asset uuid,p_revision uuid,p_job uuid,p_token uuid,
  p_runtime bigint,p_sha character(64),p_length bigint,p_focal bigint,p_root boolean) RETURNS void LANGUAGE plpgsql AS $$
DECLARE r carlina.embedding_runs; i carlina.embedding_run_items; j carlina.jobs;
BEGIN
  SELECT * INTO r FROM carlina.embedding_runs WHERE run_id=p_run AND state='building';
  SELECT * INTO i FROM carlina.embedding_run_items WHERE run_id=p_run AND asset_id=p_asset AND revision_id=p_revision;
  SELECT * INTO j FROM carlina.jobs WHERE job_id=p_job;
  IF r.run_id IS NULL OR r.derivative_policy_binding_id IS NULL OR i.run_id IS NULL
    OR i.generation_token<>r.generation_token OR NOT i.processing_eligible
    OR j.job_id IS NULL OR j.queue<>'embedding' OR j.state<>'running' OR j.lease_owner IS NULL
    OR j.lease_token IS DISTINCT FROM p_token OR j.lease_expires_at<=clock_timestamp() OR j.cancel_requested_at IS NOT NULL
    OR NOT EXISTS(SELECT 1 FROM carlina.installation WHERE singleton AND runtime_configuration_activation_generation=p_runtime)
    OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=p_asset AND a.library_id=r.library_id
      AND a.current_revision_id=p_revision AND a.state='active' AND a.focal_revision=p_focal)
    OR p_sha IS NULL OR p_length IS NULL OR p_focal IS NULL THEN
    RAISE EXCEPTION 'embedding publication requires current input and exact live lease' USING ERRCODE='23514';
  END IF;
  IF p_root THEN
    IF NOT EXISTS(SELECT 1 FROM carlina.embedding_spaces space JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id WHERE space.space_id=r.space_id AND space.state='active' AND provider.state='active') THEN
      RAISE EXCEPTION 'shared embedding requires usable current provider and space' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS(SELECT 1 FROM carlina.installation installation WHERE installation.singleton AND
(installation.runtime_configuration_activation_generation=0 OR (
 installation.embedding_manifest_generation=installation.runtime_configuration_activation_generation
 AND installation.embedding_manifest_digest=installation.runtime_configuration_definition_set_digest
 AND EXISTS(SELECT 1 FROM carlina.runtime_configuration_activations activation
 JOIN carlina.runtime_configuration_validations validation ON validation.validation_id=activation.validation_id
 AND validation.revision_id=activation.revision_id AND validation.revision_digest=activation.revision_digest
 AND validation.secret_material_set_digest=activation.secret_material_set_digest
 AND validation.definition_set_digest=activation.definition_set_digest
 WHERE activation.activation_generation=installation.runtime_configuration_activation_generation
 AND activation.revision_id=installation.runtime_configuration_revision_id
 AND activation.revision_digest=installation.runtime_configuration_digest
 AND activation.definition_set_digest=installation.runtime_configuration_definition_set_digest
 AND activation.validation_status='ok' AND validation.status='ok'
 AND validation.adapter_build IS NOT NULL AND length(btrim(validation.adapter_build))>0)))) THEN
      RAISE EXCEPTION 'shared embedding requires validated current runtime definitions' USING ERRCODE='23514';
    END IF;
    IF NOT EXISTS(SELECT 1 FROM (
      SELECT blob.sha256,blob.byte_length FROM carlina.derivatives derivative
      JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id AND blob.library_id=derivative.library_id
        AND blob.purpose='derivative' AND blob.state='available' AND blob.media_type='image/jpeg'
      JOIN carlina.stores store ON store.store_id=blob.store_id AND store.state IN('active','read_only')
      JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id AND variant.policy_id=r.derivative_policy_id
      JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
      JOIN carlina.derivative_formats format ON format.format_id=variant.format_id AND format.policy_id=variant.policy_id
      JOIN carlina.embedding_spaces space ON space.space_id=r.space_id AND space.input_recipe_key=recipe.recipe_key AND space.input_format_key=format.format_key
      WHERE derivative.library_id=r.library_id AND derivative.asset_id=p_asset AND derivative.revision_id=p_revision
        AND derivative.source_focal_revision=p_focal AND derivative.derivative_policy_binding_id=r.derivative_policy_binding_id
        AND derivative.derivative_policy_binding_generation=r.derivative_policy_binding_generation
      ORDER BY derivative.generation DESC,derivative.completed_at DESC LIMIT 1
    ) current_input WHERE current_input.sha256=p_sha AND current_input.byte_length=p_length) THEN
      RAISE EXCEPTION 'shared embedding requires current ready input metadata' USING ERRCODE='23514';
    END IF;
    IF j.kind<>'embedding.run_build' OR j.payload->>'run_id' IS DISTINCT FROM p_run::text
      OR j.payload->>'generation_token' IS DISTINCT FROM r.generation_token::text
      OR i.state<>'pending' OR i.job_id IS NOT NULL THEN
      RAISE EXCEPTION 'shared embedding requires exact live build lease and pending jobless item' USING ERRCODE='23514';
    END IF;
  ELSIF j.kind<>'embedding.asset' OR i.state<>'running' OR i.job_id IS DISTINCT FROM p_job
    OR i.input_sha256 IS DISTINCT FROM p_sha OR i.input_byte_length IS DISTINCT FROM p_length
    OR i.input_focal_revision IS DISTINCT FROM p_focal THEN
    RAISE EXCEPTION 'embedding publication requires exact running input witness' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(r.library_id,r.derivative_policy_binding_id,
    r.derivative_policy_binding_generation,r.derivative_policy_id,r.derivative_policy_definition_digest);
  PERFORM carlina.require_embedding_cpu_maintenance(p_run);
  PERFORM carlina.require_embedding_processing_item(p_run,p_asset,p_revision);
END; $$;

CREATE FUNCTION carlina.guard_embedding_fact() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r carlina.embedding_runs;
BEGIN
  IF TG_OP='UPDATE' THEN RAISE EXCEPTION 'embedding facts are immutable' USING ERRCODE='55000'; END IF;
  IF TG_OP='DELETE' THEN
    IF EXISTS(SELECT 1 FROM carlina.asset_embeddings WHERE fact_id=OLD.fact_id) THEN
      RAISE EXCEPTION 'referenced embedding facts cannot be deleted' USING ERRCODE='55000';
    END IF;
    RETURN OLD;
  END IF;
  PERFORM carlina.require_embedding_publication(NEW.origin_run_id,NEW.asset_id,NEW.revision_id,NEW.origin_job_id,
    NEW.origin_lease_token,NEW.origin_runtime_generation,NEW.input_sha256,NEW.input_byte_length,NEW.origin_focal_revision,false);
  SELECT * INTO r FROM carlina.embedding_runs WHERE run_id=NEW.origin_run_id;
  IF NEW.library_id<>r.library_id OR NEW.space_id<>r.space_id OR NEW.dimension<>r.dimension
    OR NOT EXISTS(SELECT 1 FROM carlina.embedding_spaces s JOIN carlina.embedding_provider_profiles p ON p.provider_id=s.provider_id
      WHERE s.space_id=NEW.space_id AND p.config_digest=NEW.provider_config_digest)
    OR NEW.origin_actor_id<>r.created_by
    OR NEW.origin_processing_scope IS DISTINCT FROM carlina.embedding_fact_processing_origin(NEW.origin_run_id,NEW.asset_id)
    OR NEW.derivative_policy_id<>r.derivative_policy_id OR NEW.derivative_policy_binding_id<>r.derivative_policy_binding_id
    OR NEW.derivative_policy_binding_generation<>r.derivative_policy_binding_generation
    OR NEW.derivative_policy_definition_digest<>r.derivative_policy_definition_digest THEN
    RAISE EXCEPTION 'embedding fact provenance does not match its origin' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER embedding_facts_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.embedding_facts FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_fact();

CREATE OR REPLACE FUNCTION carlina.guard_asset_embedding_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE f carlina.embedding_facts; root_publication boolean;
BEGIN
  IF TG_OP='UPDATE' THEN RAISE EXCEPTION 'embedding membership is immutable' USING ERRCODE='55000'; END IF;
  SELECT kind='embedding.run_build' INTO root_publication FROM carlina.jobs WHERE job_id=NEW.publication_job_id;
  PERFORM carlina.require_embedding_publication(NEW.run_id,NEW.asset_id,NEW.revision_id,NEW.publication_job_id,
    NEW.publication_lease_token,NEW.publication_runtime_generation,NEW.input_sha256,NEW.input_byte_length,NEW.input_focal_revision,COALESCE(root_publication,false));
  SELECT * INTO f FROM carlina.embedding_facts WHERE fact_id=NEW.fact_id;
  IF f.fact_id IS NULL OR f.library_id<>NEW.library_id OR f.space_id<>NEW.space_id
    OR f.asset_id<>NEW.asset_id OR f.revision_id<>NEW.revision_id OR f.dimension<>NEW.dimension
    OR f.input_sha256<>NEW.input_sha256 OR f.input_byte_length<>NEW.input_byte_length THEN
    RAISE EXCEPTION 'embedding membership requires exact fact identity' USING ERRCODE='23514';
  END IF;
  IF NEW.reused_from_run_id IS NULL THEN
    IF root_publication OR f.origin_run_id<>NEW.run_id OR f.origin_job_id<>NEW.publication_job_id
      OR f.origin_lease_token<>NEW.publication_lease_token OR f.origin_runtime_generation<>NEW.publication_runtime_generation THEN
      RAISE EXCEPTION 'new fact publication requires its origin lease' USING ERRCODE='23514';
    END IF;
  ELSIF NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings donor JOIN carlina.embedding_runs r ON r.run_id=donor.run_id
    WHERE donor.run_id=NEW.reused_from_run_id AND donor.fact_id=NEW.fact_id AND r.state IN('ready','ready_partial')) THEN
    RAISE EXCEPTION 'shared fact publication requires ready donor membership' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.guard_embedding_run_item_success_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r carlina.embedding_runs;
BEGIN
  IF NEW.state<>'succeeded' OR OLD.state='succeeded' THEN RETURN NEW; END IF;
  SELECT * INTO r FROM carlina.embedding_runs WHERE run_id=NEW.run_id AND library_id=NEW.library_id
    AND space_id=NEW.space_id AND state='building' AND generation_token=NEW.generation_token;
  IF r.run_id IS NULL OR NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings m JOIN carlina.jobs j ON j.job_id=m.publication_job_id
    WHERE m.run_id=NEW.run_id AND m.asset_id=NEW.asset_id AND m.revision_id=NEW.revision_id
      AND m.library_id=NEW.library_id AND m.space_id=NEW.space_id
      AND m.input_sha256=NEW.input_sha256 AND m.input_byte_length=NEW.input_byte_length AND m.input_focal_revision=NEW.input_focal_revision
      AND j.queue='embedding' AND j.state='running' AND j.lease_owner IS NOT NULL AND j.lease_token=m.publication_lease_token
      AND j.lease_expires_at>clock_timestamp()
      AND ((j.kind='embedding.asset' AND NEW.job_id=j.job_id AND OLD.state='running')
        OR (j.kind='embedding.run_build' AND NEW.job_id IS NULL AND OLD.job_id IS NULL AND OLD.state='pending'
          AND j.payload->>'run_id'=NEW.run_id::text AND j.payload->>'generation_token'=NEW.generation_token::text))) THEN
    RAISE EXCEPTION 'embedding item success requires membership publication under its live lease' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(r.library_id,r.derivative_policy_binding_id,
    r.derivative_policy_binding_generation,r.derivative_policy_id,r.derivative_policy_definition_digest);
  RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.guard_embedding_job_success_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE run_row record;
BEGIN
  IF NEW.state<>'succeeded' OR OLD.state='succeeded' OR NEW.queue<>'embedding'
    OR NEW.kind<>'embedding.asset' OR COALESCE(NEW.result->>'embedded','false')<>'true'
  THEN RETURN NEW; END IF;
  SELECT run.library_id, run.derivative_policy_binding_id,
    run.derivative_policy_binding_generation, run.derivative_policy_id,
    run.derivative_policy_definition_digest
  INTO run_row
  FROM carlina.embedding_run_items AS item
  JOIN carlina.embedding_runs AS run ON run.run_id=item.run_id
  WHERE item.job_id=NEW.job_id AND item.state='succeeded'
    AND item.generation_token=run.generation_token;
  IF run_row.library_id IS NULL OR run_row.derivative_policy_binding_id IS NULL THEN
    RAISE EXCEPTION 'embedding job success requires scoped item publication' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(
    run_row.library_id, run_row.derivative_policy_binding_id,
    run_row.derivative_policy_binding_generation, run_row.derivative_policy_id,
    run_row.derivative_policy_definition_digest);
  IF OLD.lease_owner IS NULL OR OLD.lease_token IS NULL OR OLD.lease_expires_at<=clock_timestamp()
    OR NOT EXISTS (
      SELECT 1 FROM carlina.embedding_run_items AS item
      JOIN carlina.asset_embeddings AS embedding
        ON embedding.run_id=item.run_id AND embedding.library_id=item.library_id
       AND embedding.space_id=item.space_id AND embedding.asset_id=item.asset_id
       AND embedding.revision_id=item.revision_id
      WHERE item.job_id=NEW.job_id AND item.state='succeeded'
        AND embedding.publication_job_id=NEW.job_id
        AND embedding.publication_lease_token=OLD.lease_token
    ) THEN
    RAISE EXCEPTION 'embedding job success requires exact live lease publication witness' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

