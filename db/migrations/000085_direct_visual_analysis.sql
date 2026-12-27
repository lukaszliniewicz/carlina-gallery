-- Direct execution binds the existing analysis run to an immutable runtime.
CREATE TABLE carlina.analysis_direct_bindings (
 run_id uuid PRIMARY KEY, library_id uuid NOT NULL, user_id uuid NOT NULL REFERENCES carlina.users(user_id),
 request_key text NOT NULL CHECK(length(request_key) BETWEEN 1 AND 512),
 request_digest character(64) NOT NULL CHECK(request_digest ~ '^[0-9a-f]{64}$'),
 revision_id uuid NOT NULL, activation_generation bigint NOT NULL CHECK(activation_generation>0),
 runtime_digest character(64) NOT NULL CHECK(runtime_digest ~ '^[0-9a-f]{64}$'),
 definition_set_digest character(64) NOT NULL CHECK(definition_set_digest ~ '^[0-9a-f]{64}$'),
 adapter_build text NOT NULL CHECK(length(adapter_build) BETWEEN 1 AND 200),
 provider_key text NOT NULL CHECK(length(provider_key) BETWEEN 1 AND 128),
 provider_digest character(64) NOT NULL CHECK(provider_digest ~ '^[0-9a-f]{64}$'),
 model_id text NOT NULL CHECK(model_id ~ '^gemini-[a-z0-9][a-z0-9.-]{0,110}$'),
 media_resolution text NOT NULL CHECK(media_resolution IN ('low','medium','high')),
 max_output_tokens integer NOT NULL CHECK(max_output_tokens BETWEEN 256 AND 8192),
 FOREIGN KEY(run_id,library_id) REFERENCES carlina.analysis_runs(run_id,library_id) DEFERRABLE INITIALLY DEFERRED,
 FOREIGN KEY(revision_id,runtime_digest) REFERENCES carlina.runtime_configuration_revisions(revision_id,document_digest),
 UNIQUE(library_id,user_id,request_key)
);
CREATE TABLE carlina.analysis_direct_observations (
 run_id uuid NOT NULL REFERENCES carlina.analysis_direct_bindings(run_id),
 batch_id uuid NOT NULL, item_id uuid NOT NULL, job_id uuid NOT NULL, attempt integer NOT NULL CHECK(attempt>0),
 elapsed_ms bigint NOT NULL CHECK(elapsed_ms BETWEEN 0 AND 600000), usage_known boolean NOT NULL,
 prompt_tokens bigint NOT NULL CHECK(prompt_tokens BETWEEN 0 AND 10000000),
 output_tokens bigint NOT NULL CHECK(output_tokens BETWEEN 0 AND 10000000),
 total_tokens bigint NOT NULL CHECK(total_tokens BETWEEN 0 AND 10000000),
 cached_tokens bigint NOT NULL CHECK(cached_tokens BETWEEN 0 AND 10000000),
 thought_tokens bigint NOT NULL CHECK(thought_tokens BETWEEN 0 AND 10000000),
 image_tokens bigint NOT NULL CHECK(image_tokens BETWEEN 0 AND 10000000),
 model_version text NOT NULL DEFAULT '' CHECK(length(model_version)<=128),
 response_id text NOT NULL DEFAULT '' CHECK(length(response_id)<=128),
 outcome text NOT NULL CHECK(outcome IN ('ok','response_invalid','output_truncated','blocked','provider_auth','provider_unavailable','provider_error','cancelled')),
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(item_id,attempt),
 FOREIGN KEY(batch_id,run_id) REFERENCES carlina.analysis_batches(batch_id,run_id),
 FOREIGN KEY(batch_id,item_id) REFERENCES carlina.analysis_batch_items(batch_id,item_id),
 FOREIGN KEY(job_id,attempt) REFERENCES carlina.job_attempts(job_id,attempt_number)
);
CREATE TRIGGER analysis_direct_bindings_immutable BEFORE UPDATE OR DELETE ON carlina.analysis_direct_bindings FOR EACH ROW EXECUTE FUNCTION carlina.reject_analysis_history_rewrite();
CREATE TRIGGER analysis_direct_observations_immutable BEFORE UPDATE OR DELETE ON carlina.analysis_direct_observations FOR EACH ROW EXECUTE FUNCTION carlina.reject_analysis_history_rewrite();
CREATE FUNCTION carlina.guard_direct_observation_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM carlina.analysis_batch_items bi WHERE bi.batch_id=NEW.batch_id AND bi.run_id=NEW.run_id AND bi.item_id=NEW.item_id AND bi.job_id=NEW.job_id AND bi.attempt=NEW.attempt) THEN
  RAISE EXCEPTION 'direct observation requires its original batch receipt' USING ERRCODE='23514';
 END IF;
 IF NOT NEW.usage_known AND (NEW.prompt_tokens<>0 OR NEW.output_tokens<>0 OR NEW.total_tokens<>0 OR NEW.cached_tokens<>0 OR NEW.thought_tokens<>0 OR NEW.image_tokens<>0) THEN
  RAISE EXCEPTION 'unknown direct usage must not contain counts' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER analysis_direct_observations_receipt BEFORE INSERT ON carlina.analysis_direct_observations FOR EACH ROW EXECUTE FUNCTION carlina.guard_direct_observation_receipt();

-- A binding is an execution provenance receipt, never a retrofit to an old run.
CREATE FUNCTION carlina.guard_direct_binding_creation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (
  SELECT 1 FROM carlina.analysis_runs r
  JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id AND g.library_id=r.library_id
  JOIN carlina.installation i ON i.singleton AND i.runtime_configuration_activation_generation=NEW.activation_generation AND i.runtime_configuration_revision_id=NEW.revision_id AND i.runtime_configuration_digest=NEW.runtime_digest AND i.runtime_configuration_definition_set_digest=NEW.definition_set_digest
  JOIN carlina.runtime_configuration_activations a ON a.activation_generation=NEW.activation_generation AND a.revision_id=NEW.revision_id AND a.revision_digest=NEW.runtime_digest AND a.definition_set_digest=NEW.definition_set_digest AND a.validation_status='ok'
  JOIN carlina.runtime_configuration_validations v ON v.validation_id=a.validation_id AND v.revision_id=a.revision_id AND v.revision_digest=a.revision_digest AND v.secret_material_set_digest=a.secret_material_set_digest AND v.definition_set_digest=a.definition_set_digest AND v.status='ok' AND v.adapter_build=NEW.adapter_build
  JOIN carlina.embedding_provider_profiles p ON p.provider_key=NEW.provider_key AND p.kind='vertex' AND p.config_digest=NEW.provider_digest AND p.state<>'disabled'
  WHERE r.run_id=NEW.run_id AND r.library_id=NEW.library_id AND r.xmin::text::bigint=(txid_current() % 4294967296) AND g.user_id=NEW.user_id AND g.approved_external AND r.definition->>'model'=NEW.model_id
  FOR SHARE OF i,p
 ) THEN RAISE EXCEPTION 'direct binding requires new run and active runtime provenance' USING ERRCODE='23514'; END IF;
 RETURN NEW;
END; $$;
CREATE CONSTRAINT TRIGGER analysis_direct_binding_creation AFTER INSERT ON carlina.analysis_direct_bindings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.guard_direct_binding_creation();
