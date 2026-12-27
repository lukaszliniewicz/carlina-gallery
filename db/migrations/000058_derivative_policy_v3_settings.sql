-- Derivative policy v3 is a successor sidecar.  v2 roots/sidecars remain
-- immutable historical facts and are deliberately neither rewritten nor
-- reinterpreted as v3.
CREATE TABLE carlina.derivative_policy_v3_definitions (
    policy_id uuid PRIMARY KEY REFERENCES carlina.derivative_policies(policy_id),
    selection_mode text NOT NULL CHECK (selection_mode IN ('recommended','advanced')),
    preferred_format text NOT NULL CHECK (preferred_format IN ('jxl','avif','jpeg')),
    catalogue_format text NOT NULL CHECK (catalogue_format IN ('jxl','avif','jpeg')),
    jpeg_compatibility text NOT NULL CHECK (jpeg_compatibility IN ('catalogue','on_demand')),
    fallback_formats text NOT NULL CHECK (fallback_formats IN ('','jxl','avif','jpeg','jxl,avif','jxl,jpeg','avif,jpeg')),
    quality text NOT NULL CHECK (quality IN ('balanced','maximum')),
    definition jsonb NOT NULL,
    canonical_definition text NOT NULL CHECK (length(canonical_definition) BETWEEN 1 AND 16384),
    definition_digest character(64) NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT derivative_policy_v3_root_digest_fk FOREIGN KEY(policy_id,definition_digest)
      REFERENCES carlina.derivative_policies(policy_id,definition_digest),
    CONSTRAINT derivative_policy_v3_definition_json CHECK (definition=canonical_definition::jsonb),
    CONSTRAINT derivative_policy_v3_fallbacks_canonical CHECK (
      definition -> 'fallback_formats' = CASE fallback_formats
        WHEN '' THEN '[]'::jsonb
        WHEN 'jxl' THEN '["jxl"]'::jsonb
        WHEN 'avif' THEN '["avif"]'::jsonb
        WHEN 'jpeg' THEN '["jpeg"]'::jsonb
        WHEN 'jxl,avif' THEN '["jxl", "avif"]'::jsonb
        WHEN 'jxl,jpeg' THEN '["jxl", "jpeg"]'::jsonb
        ELSE '["avif", "jpeg"]'::jsonb
      END
    ),
    CONSTRAINT derivative_policy_v3_shape CHECK (
      definition ->> 'version'='3' AND definition ->> 'render_contract'='libvips-v1' AND
      definition ->> 'mode'=selection_mode AND definition ->> 'preferred_format'=preferred_format AND
      definition ->> 'catalogue_format'=catalogue_format AND definition ->> 'jpeg_compatibility'=jpeg_compatibility AND
      definition ->> 'quality'=quality AND jsonb_typeof(definition->'recipes')='array' AND
      jsonb_array_length(definition->'recipes')=6 AND jsonb_typeof(definition->'formats')='array' AND
      jsonb_array_length(definition->'formats')=3 AND jsonb_typeof(definition->'variants')='array' AND
      jsonb_array_length(definition->'variants')=18 AND NOT (definition ? 'prewarm_browsing') AND
      NOT (definition ? 'prewarm_full_screen') AND definition ? 'fallback_formats'
    ),
    CONSTRAINT derivative_policy_v3_recommended_shape CHECK (
      selection_mode <> 'recommended' OR (
        preferred_format = 'avif' AND catalogue_format = 'jpeg' AND
        jpeg_compatibility = 'catalogue' AND fallback_formats = 'jpeg' AND quality = 'balanced'
      )
    ),
    CONSTRAINT derivative_policy_v3_advanced_catalogue_shape CHECK (
      selection_mode <> 'advanced' OR catalogue_format = preferred_format
    ),
    CONSTRAINT derivative_policy_v3_non_jpeg_fallback CHECK (
      preferred_format = 'jpeg' OR fallback_formats IN ('jpeg', 'jxl,jpeg', 'avif,jpeg')
    )
);
CREATE TRIGGER derivative_policy_v3_definitions_immutable
  BEFORE UPDATE OR DELETE ON carlina.derivative_policy_v3_definitions
  FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();
COMMENT ON TABLE carlina.derivative_policy_v3_definitions IS
  'Immutable v3 ordinary-derivative policy sidecars: six recipes, eighteen variants, no ordinary zoom or prewarm identity.';

-- Schema 54 activation is version-dispatched.  Both historical v2 and new v3
-- roots need their exact matching immutable sidecar; no version can borrow the
-- other sidecar as a proof witness.
CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_policy_activation_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.origin <> 'activation' THEN RETURN NULL; END IF;
  PERFORM 1 FROM carlina.installation AS installation WHERE installation.singleton
    AND installation.media_runtime_activation_generation=NEW.runtime_activation_generation
    AND installation.media_runtime_profile_id=NEW.runtime_profile_id AND installation.media_runtime_profile_version=NEW.runtime_profile_version
    AND installation.media_runtime_profile_digest=NEW.runtime_profile_digest AND installation.media_runtime_validation_id=NEW.runtime_validation_id
    AND installation.media_runtime_capability_digest=NEW.runtime_capability_digest FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires exact active media runtime' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.libraries AS library WHERE library.library_id=NEW.library_id FOR UPDATE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires live library authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.sessions AS session JOIN carlina.users AS actor ON actor.user_id=session.user_id
    JOIN carlina.library_memberships AS membership ON membership.library_id=NEW.library_id AND membership.user_id=session.user_id
    WHERE session.session_id=NEW.actor_session_id AND session.user_id=NEW.actor_user_id AND session.revoked_at IS NULL
      AND session.auth_revision=actor.auth_revision AND session.idle_expires_at>clock_timestamp()
      AND session.absolute_expires_at>clock_timestamp() AND actor.state='active' AND membership.state='active' AND membership.role IN ('owner','manager')
    FOR SHARE OF session,actor,membership;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires live owner or manager authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.library_derivative_policy_bindings AS predecessor WHERE predecessor.binding_id=NEW.predecessor_binding_id
    AND predecessor.library_id=NEW.library_id AND predecessor.generation=NEW.generation-1 FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires exact predecessor binding' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.derivative_policies AS policy WHERE policy.policy_id=NEW.policy_id AND policy.definition_digest=NEW.policy_definition_digest
    AND ((policy.version=2 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v2_definitions d WHERE d.policy_id=policy.policy_id AND d.definition_digest=policy.definition_digest))
      OR (policy.version=3 AND EXISTS (SELECT 1 FROM carlina.derivative_policy_v3_definitions d WHERE d.policy_id=policy.policy_id AND d.definition_digest=policy.definition_digest))) FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires exact supported policy root and sidecar' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS (SELECT 1 FROM carlina.audit_events AS audit WHERE audit.event_id=NEW.audit_event_id AND audit.actor_user_id=NEW.actor_user_id
      AND audit.actor_session_id=NEW.actor_session_id AND audit.library_id=NEW.library_id AND audit.event_type='derivative_policy.activated'
      AND audit.subject_type='library' AND audit.subject_id=NEW.library_id::text AND audit.outcome='success' AND audit.request_id=NEW.request_id
      AND audit.details=jsonb_build_object('operation','activate','generation',NEW.generation) AND audit.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'library derivative activation requires matching same-transaction audit and request proof' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

-- Operations remain exact immutable execution facts, but their closed policy
-- version set now admits the current v3 successor as well as historical v2.
ALTER TABLE carlina.derivative_operations
  DROP CONSTRAINT derivative_operations_policy_v2,
  ADD CONSTRAINT derivative_operations_supported_policy
    CHECK (policy_version IN (2,3));

-- Schema 57's causal work-operation proof is likewise version-dispatched.
-- The existing deferred trigger retains this function's OID and therefore
-- needs no destructive recreation.
CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_preparation_work_operation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.classification IS DISTINCT FROM 'scheduled' THEN
    RETURN NULL;
  END IF;
  PERFORM 1 FROM carlina.derivative_operations operation
    JOIN carlina.jobs operation_job ON operation_job.job_id=operation.job_id
    WHERE operation.operation_id=NEW.operation_id
    FOR UPDATE OF operation,operation_job;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'historical derivative preparation scheduled work requires an existing operation' USING ERRCODE='23514';
  END IF;
  PERFORM 1 FROM carlina.derivatives member
    WHERE member.operation_id=NEW.operation_id
    ORDER BY member.ordinal
    FOR SHARE;
  IF NEW.operation_id IS NULL OR NOT EXISTS (
    SELECT 1
    FROM carlina.library_derivative_preparation_runs run_row
    JOIN carlina.derivative_operations operation ON operation.operation_id=NEW.operation_id
    JOIN carlina.jobs operation_job ON operation_job.job_id=operation.job_id
    JOIN carlina.derivative_policies policy
      ON policy.policy_id=operation.policy_id AND policy.definition_digest=operation.policy_definition_digest
    WHERE run_row.run_id=NEW.run_id AND run_row.library_id=NEW.library_id
      AND operation.library_id=NEW.library_id AND operation.asset_id=NEW.asset_id
      AND operation.revision_id=NEW.revision_id AND operation.policy_id=run_row.derivative_policy_id
      AND operation.derivative_policy_binding_id=run_row.derivative_policy_binding_id
      AND operation.derivative_policy_binding_generation=run_row.derivative_policy_binding_generation
      AND operation.policy_definition_digest=run_row.derivative_policy_definition_digest
      AND operation.plan_digest=NEW.plan_digest AND operation.source_focal_revision=NEW.focal_revision
      AND operation.source_blob_id=NEW.source_blob_id AND operation.source_sha256=NEW.source_sha256
      AND operation.policy_version=policy.version AND operation.render_contract='libvips-v1'
      AND (
        (policy.version=2 AND EXISTS (
          SELECT 1 FROM carlina.derivative_policy_v2_definitions definition
          WHERE definition.policy_id=policy.policy_id
            AND definition.definition_digest=policy.definition_digest
            AND definition.definition ->> 'render_contract'=operation.render_contract
        )) OR
        (policy.version=3 AND EXISTS (
          SELECT 1 FROM carlina.derivative_policy_v3_definitions definition
          WHERE definition.policy_id=policy.policy_id
            AND definition.definition_digest=policy.definition_digest
            AND definition.definition ->> 'render_contract'=operation.render_contract
        ))
      )
      AND operation.memory_mib=(512 + CEIL(LEAST(
        NEW.width::numeric*NEW.height::numeric*8,
        2147483648::numeric
      )/1048576::numeric)::integer)
      AND operation_job.queue='media' AND operation_job.kind='media.derivative_operation'
      AND operation_job.state IN ('queued','waiting','running','succeeded')
      AND operation_job.payload=jsonb_build_object('operation_id',operation.operation_id::text)
      AND operation_job.idempotency_key='media.derivative_operation:'||operation.revision_id::text||':'||operation.derivative_policy_binding_id::text||':'||operation.derivative_policy_binding_generation::text||':'||operation.plan_digest||':'||operation.generation::text
      AND operation.target_count=(SELECT count(*) FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id)
      AND NOT EXISTS (
        SELECT 1 FROM carlina.derivatives member
        WHERE member.operation_id=operation.operation_id
          AND (member.library_id<>NEW.library_id OR member.asset_id<>NEW.asset_id OR member.revision_id<>NEW.revision_id
            OR member.generation<>operation.generation
            OR member.source_focal_revision<>NEW.focal_revision
            OR member.derivative_policy_binding_id IS DISTINCT FROM run_row.derivative_policy_binding_id
            OR member.derivative_policy_binding_generation IS DISTINCT FROM run_row.derivative_policy_binding_generation
            OR NOT EXISTS (
              SELECT 1 FROM carlina.library_derivative_preparation_work_item_variants planned
              WHERE planned.run_id=NEW.run_id AND planned.work_ordinal=NEW.ordinal
                AND planned.variant_id=member.variant_id AND planned.variant_ordinal=member.ordinal
                AND planned.service_level=member.service_level
            ))
      )
  ) THEN
    RAISE EXCEPTION 'historical derivative preparation scheduled work requires its exact automatic operation' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

COMMENT ON VIEW carlina.library_derivative_policy_executable_current IS
  'Current library derivative bindings whose exact v2 or v3 policy and sealed media runtime remain executable.';
