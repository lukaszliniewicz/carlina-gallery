-- Library derivative-policy selection now has one append-only binding history
-- and a guarded current head.  `libraries.derivative_policy_id` remains only
-- as a compatibility mirror while the remaining v1 consumers are retired; it
-- has no independent authority after this migration.
--
-- This foundation intentionally admits only generation one.  A future
-- activation/rollback migration must first add shared media-runtime validation
-- and deliberately replace these closed guards; it must never turn a bare
-- library pointer update into a policy activation.

CREATE TABLE carlina.library_derivative_policy_bindings (
    binding_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    generation bigint NOT NULL,
    policy_id uuid NOT NULL,
    policy_definition_digest character(64) NOT NULL,
    predecessor_binding_id uuid,
    origin text NOT NULL,
    activation_validation_state text NOT NULL DEFAULT 'unvalidated',
    actor_user_id uuid,
    actor_session_id uuid,
    audit_event_id bigint,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT library_derivative_policy_bindings_generation_initial CHECK (generation = 1),
    CONSTRAINT library_derivative_policy_bindings_origin_value CHECK (origin IN ('migration', 'initial')),
    CONSTRAINT library_derivative_policy_bindings_validation_value CHECK (activation_validation_state = 'unvalidated'),
    CONSTRAINT library_derivative_policy_bindings_predecessor_initial CHECK (predecessor_binding_id IS NULL),
    CONSTRAINT library_derivative_policy_bindings_policy_digest_fk
        FOREIGN KEY (policy_id, policy_definition_digest)
        REFERENCES carlina.derivative_policies (policy_id, definition_digest),
    CONSTRAINT library_derivative_policy_bindings_actor_session_fk
        FOREIGN KEY (actor_session_id, actor_user_id)
        REFERENCES carlina.sessions (session_id, user_id),
    CONSTRAINT library_derivative_policy_bindings_audit_fk
        FOREIGN KEY (audit_event_id) REFERENCES carlina.audit_events (event_id) ON DELETE RESTRICT,
    CONSTRAINT library_derivative_policy_bindings_provenance_shape CHECK (
        (origin = 'migration' AND actor_user_id IS NULL AND actor_session_id IS NULL AND audit_event_id IS NULL)
        OR
        (origin = 'initial' AND actor_user_id IS NOT NULL AND actor_session_id IS NOT NULL AND audit_event_id IS NOT NULL)
    ),
    UNIQUE (library_id, generation),
    UNIQUE (binding_id, library_id)
);

CREATE TABLE carlina.library_derivative_policy_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    current_binding_id uuid NOT NULL,
    generation bigint NOT NULL,
    policy_id uuid NOT NULL,
    policy_definition_digest character(64) NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT library_derivative_policy_states_generation_initial CHECK (generation = 1),
    CONSTRAINT library_derivative_policy_states_binding_fk
        FOREIGN KEY (current_binding_id, library_id)
        REFERENCES carlina.library_derivative_policy_bindings (binding_id, library_id)
        ON DELETE CASCADE
        DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT library_derivative_policy_states_policy_digest_fk
        FOREIGN KEY (policy_id, policy_definition_digest)
        REFERENCES carlina.derivative_policies (policy_id, definition_digest)
);

-- Existing policy roots are historical selection facts, not a claim that they
-- passed a media-runtime profile which does not exist yet.
INSERT INTO carlina.library_derivative_policy_bindings
    (library_id, generation, policy_id, policy_definition_digest, origin, activation_validation_state)
SELECT library.library_id, 1, policy.policy_id, policy.definition_digest, 'migration', 'unvalidated'
FROM carlina.libraries AS library
JOIN carlina.derivative_policies AS policy
  ON policy.policy_id = library.derivative_policy_id;

INSERT INTO carlina.library_derivative_policy_states
    (library_id, current_binding_id, generation, policy_id, policy_definition_digest)
SELECT binding.library_id, binding.binding_id, binding.generation, binding.policy_id, binding.policy_definition_digest
FROM carlina.library_derivative_policy_bindings AS binding
WHERE binding.origin = 'migration';

CREATE FUNCTION carlina.reject_library_derivative_policy_binding_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- Library removal is the one deliberate parent cascade. A direct binding
  -- delete remains forbidden; PostgreSQL reports the cascaded child trigger at
  -- depth two, so it cannot be confused with a caller's direct statement.
  IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
    RETURN OLD;
  END IF;
  RAISE EXCEPTION 'library derivative policy bindings are immutable' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.reject_library_derivative_policy_binding_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'library derivative policy binding authority cannot be truncated' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.guard_library_derivative_policy_state_rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' AND pg_trigger_depth() > 1 THEN
    RETURN OLD;
  END IF;
  IF TG_OP = 'INSERT' THEN
    IF NEW.generation <> 1 THEN
      RAISE EXCEPTION 'library derivative policy activation is not available' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;
  RAISE EXCEPTION 'library derivative policy activation is not available' USING ERRCODE='55000';
END;
$$;

CREATE FUNCTION carlina.validate_library_derivative_policy_initial_binding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.origin = 'migration' THEN
    -- Migration rows are backfilled before this trigger exists. Once schema
    -- 52 is installed, no application or direct-DML transaction may mint a
    -- system-origin binding.
    RAISE EXCEPTION 'migration-origin library derivative binding is not publishable' USING ERRCODE='23514';
  END IF;

  -- Establish the canonical library-before-membership authority lock order.
  -- In READ COMMITTED this makes a pending revoke/role change visible before
  -- its predicate is accepted. In REPEATABLE READ/SERIALIZABLE PostgreSQL
  -- instead raises a serialization failure if that authority row changed
  -- since this transaction's snapshot; accepting a stale authority proof is
  -- never an outcome.
  PERFORM 1
  FROM carlina.libraries AS library
  WHERE library.library_id = NEW.library_id
  FOR SHARE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'initial library derivative binding requires live library authority' USING ERRCODE='23514';
  END IF;

  -- A first-library binding must have the same live system-admin session that
  -- the application entry point requires, plus the exact active owner
  -- membership it just created. This is deliberately stronger than merely an
  -- active user with a forged owner row.
  PERFORM 1
  FROM carlina.sessions AS session
  JOIN carlina.users AS actor ON actor.user_id = session.user_id
  JOIN carlina.library_memberships AS membership
    ON membership.library_id = NEW.library_id AND membership.user_id = session.user_id
  WHERE session.session_id = NEW.actor_session_id
    AND session.user_id = NEW.actor_user_id
    AND session.revoked_at IS NULL
    AND session.auth_revision = actor.auth_revision
    AND session.idle_expires_at > clock_timestamp()
    AND session.absolute_expires_at > clock_timestamp()
    AND actor.state = 'active'
    AND actor.system_role = 'admin'
    AND membership.state = 'active'
    AND membership.role = 'owner'
    AND membership.created_by = NEW.actor_user_id
  FOR SHARE OF session, actor, membership;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'initial library derivative binding requires live administrator owner authority' USING ERRCODE='23514';
  END IF;

  -- The audit ID makes the witness unambiguous; xmin prevents reuse of an old
  -- record to fabricate a valid-looking direct-DML publication.
  IF NOT EXISTS (
    SELECT 1
    FROM carlina.audit_events AS audit
    WHERE audit.event_id = NEW.audit_event_id
      AND audit.actor_user_id = NEW.actor_user_id
      AND audit.actor_session_id = NEW.actor_session_id
      AND audit.library_id = NEW.library_id
      AND audit.event_type = 'identity.initial_library_created'
      AND audit.subject_type = 'library'
      AND audit.subject_id = NEW.library_id::text
      AND audit.outcome = 'success'
      AND audit.xmin::text::xid8 = pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'initial library derivative binding requires matching same-transaction owner audit' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE FUNCTION carlina.validate_library_derivative_policy_head() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
  checked_library_id uuid;
BEGIN
  checked_library_id := COALESCE(NEW.library_id, OLD.library_id);
  IF NOT EXISTS (
    SELECT 1
    FROM carlina.libraries AS library
    JOIN carlina.library_derivative_policy_states AS state
      ON state.library_id = library.library_id
    JOIN carlina.library_derivative_policy_bindings AS binding
      ON binding.binding_id = state.current_binding_id
     AND binding.library_id = state.library_id
    WHERE library.library_id = checked_library_id
      AND state.generation = 1
      AND binding.generation = state.generation
      AND binding.origin IN ('migration', 'initial')
      AND binding.activation_validation_state = 'unvalidated'
      AND binding.policy_id = state.policy_id
      AND binding.policy_definition_digest = state.policy_definition_digest
      AND library.derivative_policy_id = state.policy_id
      AND NOT EXISTS (
        SELECT 1
        FROM carlina.library_derivative_policy_bindings AS later
        WHERE later.library_id = state.library_id AND later.generation > state.generation
      )
  ) THEN
    RAISE EXCEPTION 'library derivative policy pointer requires an exact current binding head' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;

CREATE TRIGGER library_derivative_policy_bindings_immutable
  BEFORE UPDATE OR DELETE ON carlina.library_derivative_policy_bindings
  FOR EACH ROW EXECUTE FUNCTION carlina.reject_library_derivative_policy_binding_rewrite();
CREATE TRIGGER library_derivative_policy_bindings_truncate_guard
  BEFORE TRUNCATE ON carlina.library_derivative_policy_bindings
  EXECUTE FUNCTION carlina.reject_library_derivative_policy_binding_truncate();
CREATE TRIGGER library_derivative_policy_states_rewrite_guard
  BEFORE INSERT OR UPDATE OR DELETE ON carlina.library_derivative_policy_states
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_policy_state_rewrite();
CREATE TRIGGER library_derivative_policy_states_truncate_guard
  BEFORE TRUNCATE ON carlina.library_derivative_policy_states
  EXECUTE FUNCTION carlina.reject_library_derivative_policy_binding_truncate();

CREATE CONSTRAINT TRIGGER library_derivative_policy_bindings_initial_valid
  AFTER INSERT ON carlina.library_derivative_policy_bindings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_library_derivative_policy_initial_binding();
CREATE CONSTRAINT TRIGGER library_derivative_policy_bindings_head_valid
  AFTER INSERT ON carlina.library_derivative_policy_bindings
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_library_derivative_policy_head();
CREATE CONSTRAINT TRIGGER library_derivative_policy_states_head_valid
  AFTER INSERT ON carlina.library_derivative_policy_states
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_library_derivative_policy_head();
CREATE CONSTRAINT TRIGGER libraries_derivative_policy_mirror_valid
  AFTER INSERT OR UPDATE OF derivative_policy_id ON carlina.libraries
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_library_derivative_policy_head();

CREATE VIEW carlina.library_derivative_policy_current AS
SELECT state.library_id, state.current_binding_id AS binding_id, state.generation,
       state.policy_id, state.policy_definition_digest, binding.origin,
       binding.activation_validation_state
FROM carlina.library_derivative_policy_states AS state
JOIN carlina.library_derivative_policy_bindings AS binding
  ON binding.binding_id = state.current_binding_id AND binding.library_id = state.library_id
WHERE binding.generation = state.generation
  AND binding.policy_id = state.policy_id
  AND binding.policy_definition_digest = state.policy_definition_digest;

COMMENT ON TABLE carlina.library_derivative_policy_bindings IS
  'Immutable library policy bindings. Schema 52 records only unvalidated generation-one migration or audited initial facts; activation waits for shared media-runtime authority.';
COMMENT ON TABLE carlina.library_derivative_policy_states IS
  'Guarded current library derivative-policy binding head. It is the sole current-selection authority; libraries.derivative_policy_id is an exact compatibility mirror.';
COMMENT ON VIEW carlina.library_derivative_policy_current IS
  'Exact current library derivative-policy binding authority for policy-sensitive reads.';
