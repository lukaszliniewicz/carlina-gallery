-- Previews no longer wait for a person to approve the installed image tools.
-- The media worker checks its tools when it starts and says what is wrong. The
-- image policy of a library applies as soon as it is chosen.

DROP VIEW carlina.library_derivative_policy_executable_current;
DROP VIEW carlina.library_derivative_policy_current;

DROP TRIGGER installation_media_runtime_derivative_preparation_execution_vis ON carlina.installation;
DROP FUNCTION carlina.bump_all_library_derivative_preparation_execution_runtime_epoch();
DROP TRIGGER installation_media_runtime_head_guard ON carlina.installation;
DROP FUNCTION carlina.guard_media_runtime_installation_head();

ALTER TABLE carlina.library_derivative_policy_bindings
  DROP CONSTRAINT library_derivative_policy_bindings_runtime_shape,
  DROP CONSTRAINT library_derivative_policy_bindings_validation_value,
  DROP CONSTRAINT library_derivative_policy_bindings_activation_runtime_fk;
ALTER TABLE carlina.library_derivative_policy_bindings
  DROP COLUMN runtime_activation_generation,
  DROP COLUMN runtime_profile_id,
  DROP COLUMN runtime_profile_version,
  DROP COLUMN runtime_profile_digest,
  DROP COLUMN runtime_validation_id,
  DROP COLUMN runtime_capability_digest,
  DROP COLUMN activation_validation_state;
ALTER TABLE carlina.library_derivative_policy_bindings
  ADD CONSTRAINT library_derivative_policy_bindings_command_shape CHECK (
    (origin IN ('migration','initial') AND predecessor_binding_id IS NULL
      AND request_id IS NULL AND idempotency_key IS NULL AND command_sha256 IS NULL)
    OR
    (origin='activation' AND predecessor_binding_id IS NOT NULL
      AND request_id IS NOT NULL AND request_id=btrim(request_id)
      AND length(request_id) BETWEEN 1 AND 128 AND request_id !~ '[[:cntrl:]]'
      AND idempotency_key IS NOT NULL AND idempotency_key=btrim(idempotency_key)
      AND length(idempotency_key) BETWEEN 1 AND 512 AND idempotency_key !~ '[[:cntrl:]]'
      AND command_sha256 IS NOT NULL AND command_sha256 ~ '^[0-9a-f]{64}$')
  );

ALTER TABLE carlina.library_derivative_preparation_runs
  DROP CONSTRAINT library_derivative_preparation_runs_runtime_fk,
  DROP CONSTRAINT library_derivative_preparation_runs_scope_digest;
ALTER TABLE carlina.library_derivative_preparation_runs
  DROP COLUMN runtime_activation_generation,
  DROP COLUMN runtime_profile_id,
  DROP COLUMN runtime_profile_version,
  DROP COLUMN runtime_profile_digest,
  DROP COLUMN runtime_validation_id,
  DROP COLUMN runtime_capability_digest;
ALTER TABLE carlina.library_derivative_preparation_runs
  ADD CONSTRAINT library_derivative_preparation_runs_scope_digest CHECK (
    derivative_policy_definition_digest ~ '^[0-9a-f]{64}$' AND plan_digest ~ '^[0-9a-f]{64}$');

ALTER TABLE carlina.installation
  DROP CONSTRAINT installation_media_runtime_activation_fk,
  DROP CONSTRAINT installation_media_runtime_head_shape;
ALTER TABLE carlina.installation
  DROP COLUMN media_runtime_activation_generation,
  DROP COLUMN media_runtime_profile_id,
  DROP COLUMN media_runtime_profile_version,
  DROP COLUMN media_runtime_profile_digest,
  DROP COLUMN media_runtime_validation_id,
  DROP COLUMN media_runtime_capability_digest;

DROP TABLE carlina.media_runtime_activations;
DROP TABLE carlina.media_runtime_validations;
DROP TABLE carlina.media_runtime_profiles;
DROP FUNCTION carlina.media_runtime_capability_digest(character, text, text, boolean, boolean, boolean, boolean, boolean, boolean, boolean);
DROP FUNCTION carlina.media_runtime_capability_digest_v2(character, text, text, boolean, boolean, boolean, boolean, boolean, boolean, boolean);
DROP FUNCTION carlina.media_runtime_capability_digest_v3(character, text, text, text, boolean, boolean, boolean, boolean, boolean, boolean, boolean);
DROP FUNCTION carlina.media_runtime_profile_digest(text, bigint, bigint, integer, bigint, bigint, integer, bigint);
DROP FUNCTION carlina.media_runtime_profile_digest_v2(text, bigint, bigint, integer, bigint, bigint, integer, integer, bigint);
DROP FUNCTION carlina.reject_media_runtime_rewrite();
DROP FUNCTION carlina.reject_media_runtime_truncate();
DROP FUNCTION carlina.validate_media_runtime_activation();
DROP FUNCTION carlina.validate_media_runtime_actor_audit(bigint, uuid, uuid, text, uuid);
DROP FUNCTION carlina.validate_media_runtime_profile();
DROP FUNCTION carlina.validate_media_runtime_validation();

CREATE VIEW carlina.library_derivative_policy_current AS
SELECT state.library_id, state.current_binding_id AS binding_id, state.generation,
  state.policy_id, state.policy_definition_digest, binding.origin
FROM carlina.library_derivative_policy_states AS state
JOIN carlina.library_derivative_policy_bindings AS binding
  ON binding.binding_id=state.current_binding_id AND binding.library_id=state.library_id
WHERE binding.generation=state.generation AND binding.policy_id=state.policy_id
  AND binding.policy_definition_digest=state.policy_definition_digest;

-- Previews can be prepared for every policy with a version 2 or 3 definition.
-- Version 1 is only kept to describe previews from before that.
CREATE VIEW carlina.library_derivative_policy_executable_current AS
SELECT current.library_id, current.binding_id, current.generation,
  current.policy_id, current.policy_definition_digest
FROM carlina.library_derivative_policy_current AS current
JOIN carlina.derivative_policies AS policy
  ON policy.policy_id=current.policy_id AND policy.definition_digest=current.policy_definition_digest
WHERE policy.version IN (2,3);

COMMENT ON VIEW carlina.library_derivative_policy_executable_current IS
  'The image policy that applies to each library, if previews can be prepared for it.';

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_policy_initial_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.origin = 'activation' THEN
    RETURN NULL;
  END IF;
  IF NEW.generation <> 1 OR NEW.predecessor_binding_id IS NOT NULL THEN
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

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_policy_activation_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF NEW.origin <> 'activation' THEN RETURN NULL; END IF;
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

CREATE OR REPLACE FUNCTION carlina.guard_library_derivative_preparation_run() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
  IF TG_OP='UPDATE' AND (NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id OR NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation OR NEW.derivative_policy_id IS DISTINCT FROM OLD.derivative_policy_id OR NEW.derivative_policy_definition_digest IS DISTINCT FROM OLD.derivative_policy_definition_digest OR NEW.plan_digest IS DISTINCT FROM OLD.plan_digest OR NEW.cutoff_created_at IS DISTINCT FROM OLD.cutoff_created_at OR NEW.cutoff_revision_id IS DISTINCT FROM OLD.cutoff_revision_id OR NEW.created_by_user_id IS DISTINCT FROM OLD.created_by_user_id OR NEW.created_by_session_id IS DISTINCT FROM OLD.created_by_session_id OR NEW.created_by_csrf_hash IS DISTINCT FROM OLD.created_by_csrf_hash OR NEW.request_id IS DISTINCT FROM OLD.request_id OR NEW.created_at IS DISTINCT FROM OLD.created_at OR (OLD.root_job_id IS NOT NULL AND NEW.root_job_id IS DISTINCT FROM OLD.root_job_id)) THEN RAISE EXCEPTION 'historical derivative preparation scope is immutable' USING ERRCODE='55000'; END IF;
  IF TG_OP='UPDATE' AND OLD.state IN ('completed','cancelled','superseded') AND NEW.state IS DISTINCT FROM OLD.state THEN RAISE EXCEPTION 'terminal historical derivative preparation may not resume' USING ERRCODE='55000'; END IF;
  IF TG_OP='UPDATE' AND OLD.state='dead' AND NEW.state IN ('queued','scheduling') AND (NEW.run_revision<>OLD.run_revision+1 OR NEW.completed_at IS NOT NULL) THEN RAISE EXCEPTION 'historical derivative preparation retry requires exactly one new sealed coordinator revision' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND OLD.state<>'dead' AND NEW.run_revision IS DISTINCT FROM OLD.run_revision THEN RAISE EXCEPTION 'historical derivative preparation revision advances only from a dead run' USING ERRCODE='55000'; END IF;
  IF TG_OP='INSERT' THEN
    PERFORM carlina.require_executable_derivative_policy_binding(NEW.library_id,NEW.derivative_policy_binding_id,NEW.derivative_policy_binding_generation,NEW.derivative_policy_id,NEW.derivative_policy_definition_digest);
  END IF;
  RETURN NEW;
END; $$;
