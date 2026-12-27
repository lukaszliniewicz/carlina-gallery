-- Schema 54 deliberately makes explicit library image-preparation activation
-- possible only against one exact successful installation media-runtime
-- activation. It neither schedules historical media nor changes any old
-- binding fact.

ALTER TABLE carlina.library_derivative_policy_bindings
    DROP CONSTRAINT library_derivative_policy_bindings_generation_initial,
    DROP CONSTRAINT library_derivative_policy_bindings_origin_value,
    DROP CONSTRAINT library_derivative_policy_bindings_validation_value,
    DROP CONSTRAINT library_derivative_policy_bindings_predecessor_initial,
    DROP CONSTRAINT library_derivative_policy_bindings_provenance_shape,
    ADD COLUMN runtime_activation_generation bigint,
    ADD COLUMN runtime_profile_id uuid,
    ADD COLUMN runtime_profile_version integer,
    ADD COLUMN runtime_profile_digest character(64),
    ADD COLUMN runtime_validation_id bigint,
    ADD COLUMN runtime_capability_digest character(64),
    ADD COLUMN request_id text,
    ADD COLUMN idempotency_key text,
    ADD COLUMN command_sha256 character(64),
    ADD CONSTRAINT library_derivative_policy_bindings_generation_positive CHECK (generation > 0),
    ADD CONSTRAINT library_derivative_policy_bindings_origin_value CHECK (origin IN ('migration', 'initial', 'activation')),
    ADD CONSTRAINT library_derivative_policy_bindings_validation_value CHECK (activation_validation_state IN ('unvalidated', 'validated')),
    ADD CONSTRAINT library_derivative_policy_bindings_runtime_shape CHECK (
      (origin IN ('migration', 'initial') AND activation_validation_state='unvalidated'
       AND predecessor_binding_id IS NULL AND runtime_activation_generation IS NULL
       AND runtime_profile_id IS NULL AND runtime_profile_version IS NULL
       AND runtime_profile_digest IS NULL AND runtime_validation_id IS NULL
       AND runtime_capability_digest IS NULL AND request_id IS NULL
       AND idempotency_key IS NULL AND command_sha256 IS NULL)
      OR
      (origin='activation' AND activation_validation_state='validated'
       AND predecessor_binding_id IS NOT NULL AND runtime_activation_generation > 0
       AND runtime_profile_id IS NOT NULL AND runtime_profile_version=1
       AND runtime_profile_digest ~ '^[0-9a-f]{64}$' AND runtime_validation_id IS NOT NULL
       AND runtime_capability_digest ~ '^[0-9a-f]{64}$'
       AND request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'
       AND idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'
       AND command_sha256 ~ '^[0-9a-f]{64}$')
    ),
    ADD CONSTRAINT library_derivative_policy_bindings_activation_runtime_fk FOREIGN KEY
      (runtime_activation_generation, runtime_profile_id, runtime_profile_version,
       runtime_profile_digest, runtime_validation_id, runtime_capability_digest)
      REFERENCES carlina.media_runtime_activations
      (activation_generation, profile_id, profile_version, profile_digest, validation_id, capability_digest)
      ON DELETE RESTRICT,
    ADD CONSTRAINT library_derivative_policy_bindings_predecessor_fk FOREIGN KEY
      (predecessor_binding_id, library_id)
      REFERENCES carlina.library_derivative_policy_bindings (binding_id, library_id)
      DEFERRABLE INITIALLY DEFERRED;

CREATE UNIQUE INDEX library_derivative_policy_bindings_activation_replay
  ON carlina.library_derivative_policy_bindings (library_id, actor_user_id, idempotency_key)
  WHERE idempotency_key IS NOT NULL;
ALTER TABLE carlina.library_derivative_policy_bindings
  ADD CONSTRAINT library_derivative_policy_bindings_execution_identity UNIQUE
    (binding_id, library_id, generation, policy_id, policy_definition_digest),
  ADD CONSTRAINT library_derivative_policy_bindings_scope_identity UNIQUE
    (binding_id, library_id, generation);

ALTER TABLE carlina.library_derivative_policy_states
    DROP CONSTRAINT library_derivative_policy_states_generation_initial,
    ADD CONSTRAINT library_derivative_policy_states_generation_positive CHECK (generation > 0);

CREATE OR REPLACE FUNCTION carlina.guard_library_derivative_policy_state_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN RETURN OLD; END IF;
  IF TG_OP = 'INSERT' THEN
    IF NEW.generation <> 1 THEN
      RAISE EXCEPTION 'library derivative policy head must begin at generation one' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  IF TG_OP = 'UPDATE' THEN
    IF NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.generation <> OLD.generation + 1 THEN
      RAISE EXCEPTION 'library derivative policy head must advance exactly once' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'library derivative policy head may not be deleted directly' USING ERRCODE='55000';
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_policy_initial_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.origin = 'activation' THEN
    RETURN NULL;
  END IF;
  IF NEW.generation <> 1 OR NEW.activation_validation_state <> 'unvalidated' OR NEW.predecessor_binding_id IS NOT NULL THEN
    RAISE EXCEPTION 'initial library derivative binding has an invalid shape' USING ERRCODE='23514';
  END IF;
  IF NEW.origin = 'migration' THEN
    RAISE EXCEPTION 'migration-origin library derivative binding is not publishable' USING ERRCODE='23514';
  END IF;
  PERFORM 1 FROM carlina.libraries AS library WHERE library.library_id=NEW.library_id FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'initial library derivative binding requires live library authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.sessions AS session
    JOIN carlina.users AS actor ON actor.user_id=session.user_id
    JOIN carlina.library_memberships AS membership ON membership.library_id=NEW.library_id AND membership.user_id=session.user_id
    WHERE session.session_id=NEW.actor_session_id AND session.user_id=NEW.actor_user_id
      AND session.revoked_at IS NULL AND session.auth_revision=actor.auth_revision
      AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp()
      AND actor.state='active' AND actor.system_role='admin' AND membership.state='active'
      AND membership.role='owner' AND membership.created_by=NEW.actor_user_id
    FOR SHARE OF session, actor, membership;
  IF NOT FOUND THEN RAISE EXCEPTION 'initial library derivative binding requires live administrator owner authority' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS (SELECT 1 FROM carlina.audit_events AS audit WHERE audit.event_id=NEW.audit_event_id
      AND audit.actor_user_id=NEW.actor_user_id AND audit.actor_session_id=NEW.actor_session_id
      AND audit.library_id=NEW.library_id AND audit.event_type='identity.initial_library_created'
      AND audit.subject_type='library' AND audit.subject_id=NEW.library_id::text AND audit.outcome='success'
      AND audit.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'initial library derivative binding requires matching same-transaction owner audit' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_policy_activation_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.origin <> 'activation' THEN RETURN NULL; END IF;
  -- Installation comes first in the lock order. The exact tuple must still be
  -- current at commit; a subsequent runtime activation makes the library
  -- pending, rather than silently retargeting this immutable binding.
  PERFORM 1 FROM carlina.installation AS installation
    WHERE installation.singleton
      AND installation.media_runtime_activation_generation=NEW.runtime_activation_generation
      AND installation.media_runtime_profile_id=NEW.runtime_profile_id
      AND installation.media_runtime_profile_version=NEW.runtime_profile_version
      AND installation.media_runtime_profile_digest=NEW.runtime_profile_digest
      AND installation.media_runtime_validation_id=NEW.runtime_validation_id
      AND installation.media_runtime_capability_digest=NEW.runtime_capability_digest
    FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires exact active media runtime' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.libraries AS library WHERE library.library_id=NEW.library_id FOR UPDATE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires live library authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.sessions AS session
    JOIN carlina.users AS actor ON actor.user_id=session.user_id
    JOIN carlina.library_memberships AS membership ON membership.library_id=NEW.library_id AND membership.user_id=session.user_id
    WHERE session.session_id=NEW.actor_session_id AND session.user_id=NEW.actor_user_id
      AND session.revoked_at IS NULL AND session.auth_revision=actor.auth_revision
      AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp()
      AND actor.state='active' AND membership.state='active' AND membership.role IN ('owner','manager')
    FOR SHARE OF session, actor, membership;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires live owner or manager authority' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.library_derivative_policy_bindings AS predecessor
    WHERE predecessor.binding_id=NEW.predecessor_binding_id AND predecessor.library_id=NEW.library_id
      AND predecessor.generation=NEW.generation-1 FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires exact predecessor binding' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.derivative_policies AS policy
    JOIN carlina.derivative_policy_v2_definitions AS definition
      ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest
    WHERE policy.policy_id=NEW.policy_id AND policy.definition_digest=NEW.policy_definition_digest
      AND policy.version=2
    FOR SHARE OF policy, definition;
  IF NOT FOUND THEN RAISE EXCEPTION 'library derivative activation requires exact v2 policy root and sidecar' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS (SELECT 1 FROM carlina.audit_events AS audit WHERE audit.event_id=NEW.audit_event_id
      AND audit.actor_user_id=NEW.actor_user_id AND audit.actor_session_id=NEW.actor_session_id
      AND audit.library_id=NEW.library_id AND audit.event_type='derivative_policy.activated'
      AND audit.subject_type='library' AND audit.subject_id=NEW.library_id::text AND audit.outcome='success'
      AND audit.request_id=NEW.request_id AND audit.details=jsonb_build_object('operation','activate','generation',NEW.generation)
      AND audit.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'library derivative activation requires matching same-transaction audit and request proof' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_policy_head() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE checked_library_id uuid;
BEGIN
  checked_library_id := COALESCE(NEW.library_id, OLD.library_id);
  IF NOT EXISTS (
    SELECT 1 FROM carlina.libraries AS library
      JOIN carlina.library_derivative_policy_states AS state ON state.library_id=library.library_id
      JOIN carlina.library_derivative_policy_bindings AS binding ON binding.binding_id=state.current_binding_id AND binding.library_id=state.library_id
      WHERE library.library_id=checked_library_id AND binding.generation=state.generation
        AND binding.policy_id=state.policy_id AND binding.policy_definition_digest=state.policy_definition_digest
        AND library.derivative_policy_id=state.policy_id
        AND NOT EXISTS (SELECT 1 FROM carlina.library_derivative_policy_bindings later WHERE later.library_id=state.library_id AND later.generation>state.generation)
  ) THEN RAISE EXCEPTION 'library derivative policy pointer requires an exact current binding head' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END;
$$;

-- Schema 52's head was generation-one only, so its state validator fired only
-- for INSERT. Activations advance the existing state row; every such UPDATE
-- must receive the same deferred exact-head/mirror/latest-binding proof.
DROP TRIGGER library_derivative_policy_states_head_valid
  ON carlina.library_derivative_policy_states;
CREATE CONSTRAINT TRIGGER library_derivative_policy_states_head_valid
  AFTER INSERT OR UPDATE ON carlina.library_derivative_policy_states
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_library_derivative_policy_head();

CREATE CONSTRAINT TRIGGER library_derivative_policy_bindings_activation_valid
  AFTER INSERT ON carlina.library_derivative_policy_bindings DEFERRABLE INITIALLY DEFERRED
  FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_derivative_policy_activation_binding();

-- Automatic policy-v2 work is bound to one immutable library activation.
-- Historical rows remain nullable and are deliberately not made executable by
-- this migration. Inspection and deep-zoom are separate runtime-only domains.
ALTER TABLE carlina.derivative_operations
  ADD COLUMN derivative_policy_binding_id uuid,
  ADD COLUMN derivative_policy_binding_generation bigint,
  ADD CONSTRAINT derivative_operations_policy_binding_execution_fk FOREIGN KEY
    (derivative_policy_binding_id, library_id, derivative_policy_binding_generation,
     policy_id, policy_definition_digest)
    REFERENCES carlina.library_derivative_policy_bindings
    (binding_id, library_id, generation, policy_id, policy_definition_digest)
    ON DELETE RESTRICT;
ALTER TABLE carlina.derivatives
  ADD COLUMN derivative_policy_binding_id uuid,
  ADD COLUMN derivative_policy_binding_generation bigint,
  ADD CONSTRAINT derivatives_policy_binding_scope_fk FOREIGN KEY
    (derivative_policy_binding_id, library_id, derivative_policy_binding_generation)
    REFERENCES carlina.library_derivative_policy_bindings (binding_id, library_id, generation)
    ON DELETE RESTRICT;

-- A policy-dependent publication must lock the mutable witnesses in this
-- order before consulting the executable view.  In REPEATABLE READ this turns
-- a concurrent runtime/head rewrite into a serialization failure rather than
-- accepting an old snapshot as an executable scope.
CREATE FUNCTION carlina.require_executable_derivative_policy_binding(
  p_library_id uuid, p_binding_id uuid, p_generation bigint,
  p_policy_id uuid, p_policy_digest character(64)
) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1 FROM carlina.installation WHERE singleton FOR SHARE;
  PERFORM 1 FROM carlina.libraries WHERE library_id=p_library_id FOR SHARE;
  PERFORM 1 FROM carlina.library_derivative_policy_states state
    JOIN carlina.library_derivative_policy_bindings binding
      ON binding.binding_id=state.current_binding_id AND binding.library_id=state.library_id
    WHERE state.library_id=p_library_id FOR SHARE OF state,binding;
  IF NOT FOUND OR NOT EXISTS (SELECT 1 FROM carlina.library_derivative_policy_executable_current executable
    WHERE executable.library_id=p_library_id AND executable.binding_id=p_binding_id
      AND executable.generation=p_generation AND executable.policy_id=p_policy_id
      AND executable.policy_definition_digest=p_policy_digest) THEN
    RAISE EXCEPTION 'derivative publication requires current executable policy binding' USING ERRCODE='23514';
  END IF;
END;
$$;

CREATE FUNCTION carlina.guard_derivative_operation_policy_binding_scope() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='UPDATE' AND (
    NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id OR
    NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation
  ) THEN RAISE EXCEPTION 'derivative operation policy binding scope is immutable' USING ERRCODE='55000'; END IF;
  IF TG_OP='UPDATE' THEN RETURN NEW; END IF;
  IF NEW.derivative_policy_binding_id IS NULL OR NEW.derivative_policy_binding_generation IS NULL THEN
    RAISE EXCEPTION 'new automatic derivative operation requires exact executable policy binding scope' USING ERRCODE='23514';
  END IF;
	PERFORM carlina.require_executable_derivative_policy_binding(NEW.library_id,NEW.derivative_policy_binding_id,
	  NEW.derivative_policy_binding_generation,NEW.policy_id,NEW.policy_definition_digest);
  RETURN NEW;
END;
$$;
CREATE FUNCTION carlina.guard_derivative_member_policy_binding_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE scoped_policy_id uuid; scoped_policy_digest character(64);
BEGIN
  IF TG_OP='UPDATE' AND (
    NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id OR
    NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation
  ) THEN RAISE EXCEPTION 'derivative policy binding scope is immutable' USING ERRCODE='55000'; END IF;
  -- An authority change must not strand a stale operation: failure/cancellation
  -- bookkeeping is allowed. Only new work and a transition to a published
  -- artifact require current executable authority.
  IF TG_OP='UPDATE' AND NOT (OLD.blob_id IS NULL AND NEW.blob_id IS NOT NULL) THEN
    RETURN NEW;
  END IF;
  IF NEW.derivative_policy_binding_id IS NULL OR NEW.derivative_policy_binding_generation IS NULL THEN
    RAISE EXCEPTION 'new derivative requires exact executable policy binding scope' USING ERRCODE='23514';
  END IF;
  SELECT binding.policy_id,binding.policy_definition_digest INTO scoped_policy_id,scoped_policy_digest
    FROM carlina.library_derivative_policy_bindings binding
    JOIN carlina.derivative_variants variant ON variant.variant_id=NEW.variant_id
    WHERE binding.binding_id=NEW.derivative_policy_binding_id AND binding.library_id=NEW.library_id
      AND binding.generation=NEW.derivative_policy_binding_generation AND variant.policy_id=binding.policy_id;
  IF scoped_policy_id IS NULL THEN
    RAISE EXCEPTION 'derivative requires current executable policy binding scope' USING ERRCODE='23514';
  END IF;
	PERFORM carlina.require_executable_derivative_policy_binding(NEW.library_id,NEW.derivative_policy_binding_id,
	  NEW.derivative_policy_binding_generation,scoped_policy_id,scoped_policy_digest);
  IF NEW.operation_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM carlina.derivative_operations operation
    WHERE operation.operation_id=NEW.operation_id AND operation.library_id=NEW.library_id
      AND operation.derivative_policy_binding_id=NEW.derivative_policy_binding_id
      AND operation.derivative_policy_binding_generation=NEW.derivative_policy_binding_generation) THEN
    RAISE EXCEPTION 'automatic derivative member policy binding must match parent operation exactly' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER derivative_operations_policy_binding_scope_guard
  BEFORE INSERT OR UPDATE
  ON carlina.derivative_operations FOR EACH ROW
  EXECUTE FUNCTION carlina.guard_derivative_operation_policy_binding_scope();
CREATE TRIGGER derivatives_policy_binding_scope_guard
  BEFORE INSERT OR UPDATE
  ON carlina.derivatives FOR EACH ROW
  EXECUTE FUNCTION carlina.guard_derivative_member_policy_binding_scope();

CREATE FUNCTION carlina.guard_derivative_job_success_policy_binding_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE operation_row record; derivative_row record;
BEGIN
  IF NEW.state<>'succeeded' OR OLD.state='succeeded' THEN RETURN NEW; END IF;
  SELECT * INTO operation_row FROM carlina.derivative_operations WHERE job_id=NEW.job_id;
  IF operation_row.operation_id IS NOT NULL THEN
    PERFORM carlina.require_executable_derivative_policy_binding(operation_row.library_id,operation_row.derivative_policy_binding_id,
      operation_row.derivative_policy_binding_generation,operation_row.policy_id,operation_row.policy_definition_digest);
  END IF;
  SELECT derivative.library_id,derivative.derivative_policy_binding_id,derivative.derivative_policy_binding_generation,
    binding.policy_id,binding.policy_definition_digest INTO derivative_row
    FROM carlina.derivatives derivative LEFT JOIN carlina.library_derivative_policy_bindings binding
      ON binding.binding_id=derivative.derivative_policy_binding_id AND binding.library_id=derivative.library_id
      AND binding.generation=derivative.derivative_policy_binding_generation
    WHERE derivative.job_id=NEW.job_id;
  IF derivative_row.library_id IS NOT NULL THEN
    PERFORM carlina.require_executable_derivative_policy_binding(derivative_row.library_id,derivative_row.derivative_policy_binding_id,
      derivative_row.derivative_policy_binding_generation,derivative_row.policy_id,derivative_row.policy_definition_digest);
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER jobs_derivative_policy_binding_success_guard
  BEFORE UPDATE OF state ON carlina.jobs FOR EACH ROW
  EXECUTE FUNCTION carlina.guard_derivative_job_success_policy_binding_scope();

DROP VIEW carlina.library_derivative_policy_current;
CREATE VIEW carlina.library_derivative_policy_current AS
SELECT state.library_id, state.current_binding_id AS binding_id, state.generation,
       state.policy_id, state.policy_definition_digest, binding.origin,
       binding.activation_validation_state
FROM carlina.library_derivative_policy_states AS state
JOIN carlina.library_derivative_policy_bindings AS binding
  ON binding.binding_id=state.current_binding_id AND binding.library_id=state.library_id
WHERE binding.generation=state.generation AND binding.policy_id=state.policy_id
  AND binding.policy_definition_digest=state.policy_definition_digest;

CREATE VIEW carlina.library_derivative_policy_executable_current AS
SELECT current.library_id, current.binding_id, current.generation,
       current.policy_id, current.policy_definition_digest
FROM carlina.library_derivative_policy_current AS current
JOIN carlina.library_derivative_policy_bindings AS binding ON binding.binding_id=current.binding_id
JOIN carlina.installation AS installation ON installation.singleton
  AND installation.media_runtime_activation_generation=binding.runtime_activation_generation
  AND installation.media_runtime_profile_id=binding.runtime_profile_id
  AND installation.media_runtime_profile_version=binding.runtime_profile_version
  AND installation.media_runtime_profile_digest=binding.runtime_profile_digest
  AND installation.media_runtime_validation_id=binding.runtime_validation_id
  AND installation.media_runtime_capability_digest=binding.runtime_capability_digest
WHERE binding.origin='activation' AND binding.activation_validation_state='validated';

COMMENT ON VIEW carlina.library_derivative_policy_current IS
  'Selected immutable library derivative-policy head. It may be pending explicit activation for the current installation media runtime.';
COMMENT ON VIEW carlina.library_derivative_policy_executable_current IS
  'Exact selected v2 binding executable by policy-dependent future media scheduling; it matches the current installation runtime tuple.';
