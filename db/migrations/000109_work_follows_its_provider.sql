-- What a provider publishes is fenced by the digest of that provider alone, so
-- that changing one provider leaves the work of the others in peace. Before, it
-- was the number of the last activation, which covered all providers together.
DROP FUNCTION carlina.require_embedding_publication(uuid, uuid, uuid, uuid, uuid, bigint, character, bigint, bigint, boolean);
CREATE FUNCTION carlina.require_embedding_publication(p_run uuid, p_asset uuid, p_revision uuid, p_job uuid, p_token uuid, p_sha character, p_length bigint, p_focal bigint, p_root boolean) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE r carlina.embedding_runs; i carlina.embedding_run_items; j carlina.jobs;
BEGIN
  SELECT * INTO r FROM carlina.embedding_runs WHERE run_id=p_run AND state='building';
  SELECT * INTO i FROM carlina.embedding_run_items WHERE run_id=p_run AND asset_id=p_asset AND revision_id=p_revision;
  SELECT * INTO j FROM carlina.jobs WHERE job_id=p_job;
  IF r.run_id IS NULL OR r.derivative_policy_binding_id IS NULL OR i.run_id IS NULL
    OR i.generation_token<>r.generation_token OR NOT i.processing_eligible
    OR j.job_id IS NULL OR j.queue<>'embedding' OR j.state<>'running' OR j.lease_owner IS NULL
    OR j.lease_token IS DISTINCT FROM p_token OR j.lease_expires_at<=clock_timestamp() OR j.cancel_requested_at IS NOT NULL
    OR NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=p_asset AND a.library_id=r.library_id
      AND a.current_revision_id=p_revision AND a.state='active' AND a.focal_revision=p_focal)
    OR p_sha IS NULL OR p_length IS NULL OR p_focal IS NULL THEN
    RAISE EXCEPTION 'embedding publication requires current input and exact live lease' USING ERRCODE='23514';
  END IF;
  IF p_root THEN
    IF NOT EXISTS(SELECT 1 FROM carlina.embedding_spaces space JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id WHERE space.space_id=r.space_id AND space.state='active' AND provider.state='active') THEN
      RAISE EXCEPTION 'shared embedding requires usable current provider and space' USING ERRCODE='23514';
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

CREATE OR REPLACE FUNCTION carlina.guard_embedding_fact() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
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
    NEW.origin_lease_token,NEW.input_sha256,NEW.input_byte_length,NEW.origin_focal_revision,false);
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

CREATE OR REPLACE FUNCTION carlina.guard_asset_embedding_policy_scope() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE f carlina.embedding_facts; root_publication boolean;
BEGIN
  IF TG_OP='UPDATE' THEN RAISE EXCEPTION 'embedding membership is immutable' USING ERRCODE='55000'; END IF;
  SELECT kind='embedding.run_build' INTO root_publication FROM carlina.jobs WHERE job_id=NEW.publication_job_id;
  PERFORM carlina.require_embedding_publication(NEW.run_id,NEW.asset_id,NEW.revision_id,NEW.publication_job_id,
    NEW.publication_lease_token,NEW.input_sha256,NEW.input_byte_length,NEW.input_focal_revision,COALESCE(root_publication,false));
  SELECT * INTO f FROM carlina.embedding_facts WHERE fact_id=NEW.fact_id;
  IF f.fact_id IS NULL OR f.library_id<>NEW.library_id OR f.space_id<>NEW.space_id
    OR f.asset_id<>NEW.asset_id OR f.revision_id<>NEW.revision_id OR f.dimension<>NEW.dimension
    OR f.input_sha256<>NEW.input_sha256 OR f.input_byte_length<>NEW.input_byte_length THEN
    RAISE EXCEPTION 'embedding membership requires exact fact identity' USING ERRCODE='23514';
  END IF;
  IF NEW.reused_from_run_id IS NULL THEN
    IF root_publication OR f.origin_run_id<>NEW.run_id OR f.origin_job_id<>NEW.publication_job_id
      OR f.origin_lease_token<>NEW.publication_lease_token THEN
      RAISE EXCEPTION 'new fact publication requires its origin lease' USING ERRCODE='23514';
    END IF;
  ELSIF NOT EXISTS(SELECT 1 FROM carlina.asset_embeddings donor JOIN carlina.embedding_runs r ON r.run_id=donor.run_id
    WHERE donor.run_id=NEW.reused_from_run_id AND donor.fact_id=NEW.fact_id AND r.state IN('ready','ready_partial')) THEN
    RAISE EXCEPTION 'shared fact publication requires ready donor membership' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.guard_direct_binding_creation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM carlina.analysis_runs r
  JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id AND g.library_id=r.library_id
  JOIN carlina.embedding_provider_profiles p ON p.provider_key=NEW.provider_key AND p.kind='vertex' AND p.config_digest=NEW.provider_digest AND p.state<>'disabled'
  WHERE r.run_id=NEW.run_id AND r.library_id=NEW.library_id AND r.xmin::text::bigint=(txid_current() % 4294967296) AND g.user_id=NEW.user_id AND g.approved_external AND r.definition->>'model'=NEW.model_id
  FOR SHARE OF p
 ) THEN RAISE EXCEPTION 'direct binding requires a new run and a connected provider' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;

ALTER TABLE carlina.embedding_facts DROP COLUMN origin_runtime_generation;
ALTER TABLE carlina.asset_embeddings DROP COLUMN publication_runtime_generation;
ALTER TABLE carlina.search_result_scopes DROP COLUMN activation_generation;
ALTER TABLE carlina.analysis_direct_bindings
    DROP COLUMN revision_id,
    DROP COLUMN activation_generation,
    DROP COLUMN runtime_digest,
    DROP COLUMN definition_set_digest,
    DROP COLUMN adapter_build;

ALTER TABLE carlina.embedding_spaces
    ADD COLUMN problem text NOT NULL DEFAULT '' CHECK (problem ~ '^[a-z_]{0,64}$');
COMMENT ON COLUMN carlina.embedding_spaces.problem IS
    'Why the last check failed; empty when the space works or has not been checked since the server started';
