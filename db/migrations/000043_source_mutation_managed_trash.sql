-- Phase 2A/2B foundation: source mutation is an append-only command authority.
-- The first adapter is deliberately logical managed-original quarantine: it never
-- changes the immutable original blob or invents a source binding.

ALTER TABLE carlina.assets DROP CONSTRAINT assets_state_value;
ALTER TABLE carlina.assets DROP CONSTRAINT assets_trash_shape;
ALTER TABLE carlina.assets
    ADD COLUMN lifecycle_generation bigint NOT NULL DEFAULT 0,
    ADD COLUMN lifecycle_mutation_id uuid,
    ADD CONSTRAINT assets_state_value CHECK (state IN ('active','trash_pending','trashed','restore_pending')),
    ADD CONSTRAINT assets_lifecycle_generation_nonnegative CHECK (lifecycle_generation >= 0),
    ADD CONSTRAINT assets_trash_shape CHECK (
      (state='active' AND trashed_at IS NULL) OR
      (state IN ('trash_pending','trashed','restore_pending') AND trashed_at IS NOT NULL)
    );

CREATE TABLE carlina.source_mutation_intents (
    mutation_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    observed_revision_id uuid NOT NULL,
    execution_generation bigint NOT NULL,
    operation text NOT NULL,
    target_kind text NOT NULL,
    created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    command_sha256 character(64) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_mutation_intents_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE CASCADE,
    CONSTRAINT source_mutation_intents_revision_fk FOREIGN KEY(observed_revision_id,asset_id) REFERENCES carlina.asset_revisions(revision_id,asset_id) ON DELETE RESTRICT,
    CONSTRAINT source_mutation_intents_session_actor_fk FOREIGN KEY(created_by_session_id,created_by_user_id) REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT,
    CONSTRAINT source_mutation_intents_generation_positive CHECK(execution_generation>0),
    CONSTRAINT source_mutation_intents_operation CHECK(operation IN ('trash','restore')),
    CONSTRAINT source_mutation_intents_target_kind CHECK(target_kind='managed_original'),
    CONSTRAINT source_mutation_intents_request_id CHECK(request_id=btrim(request_id) AND length(request_id) BETWEEN 1 AND 128),
    CONSTRAINT source_mutation_intents_idempotency CHECK(idempotency_key=btrim(idempotency_key) AND length(idempotency_key) BETWEEN 1 AND 512),
    CONSTRAINT source_mutation_intents_digest CHECK(command_sha256 ~ '^[0-9a-f]{64}$'),
    UNIQUE(asset_id,created_by_user_id,idempotency_key),
    UNIQUE(mutation_id,asset_id,library_id)
);

ALTER TABLE carlina.assets ADD CONSTRAINT assets_lifecycle_mutation_fk
  FOREIGN KEY(lifecycle_mutation_id) REFERENCES carlina.source_mutation_intents(mutation_id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE carlina.asset_lifecycle_events (
    lifecycle_event_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    mutation_id uuid NOT NULL,
    generation bigint NOT NULL,
    operation text NOT NULL,
    transition text NOT NULL,
    from_state text NOT NULL,
    to_state text NOT NULL,
    observed_revision_id uuid NOT NULL,
    failure_code text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT asset_lifecycle_events_asset_fk FOREIGN KEY(asset_id,library_id) REFERENCES carlina.assets(asset_id,library_id) ON DELETE CASCADE,
    CONSTRAINT asset_lifecycle_events_intent_fk FOREIGN KEY(mutation_id,asset_id,library_id) REFERENCES carlina.source_mutation_intents(mutation_id,asset_id,library_id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT asset_lifecycle_events_revision_fk FOREIGN KEY(observed_revision_id,asset_id) REFERENCES carlina.asset_revisions(revision_id,asset_id) ON DELETE RESTRICT,
    CONSTRAINT asset_lifecycle_events_generation_positive CHECK(generation>0),
    CONSTRAINT asset_lifecycle_events_operation CHECK(operation IN ('trash','restore')),
    CONSTRAINT asset_lifecycle_events_transition CHECK(transition IN ('requested','completed','rolled_back')),
    CONSTRAINT asset_lifecycle_events_states CHECK(from_state IN ('active','trash_pending','trashed','restore_pending') AND to_state IN ('active','trash_pending','trashed','restore_pending')),
    CONSTRAINT asset_lifecycle_events_failure_code CHECK(failure_code IS NULL OR failure_code IN ('source.authority_lost','source.execution_failed','source.cancelled')),
    CONSTRAINT asset_lifecycle_events_failure_shape CHECK((transition IN ('requested','completed') AND failure_code IS NULL) OR (transition='rolled_back' AND failure_code IS NOT NULL)),
    UNIQUE(asset_id,generation),
    UNIQUE(mutation_id,transition)
);

CREATE INDEX source_mutation_intents_asset_created ON carlina.source_mutation_intents(asset_id,created_at DESC,mutation_id);
CREATE INDEX asset_lifecycle_events_asset_generation ON carlina.asset_lifecycle_events(asset_id,generation DESC);

-- Most jobs can use the generic lease reaper.  A registered kind has a
-- domain-owned pending publication which must be rolled back atomically with
-- its terminal job state, so the owning worker reaps it through that domain
-- transaction instead.  This is deliberately generic rather than a jobs ->
-- source-mutation dependency.
CREATE TABLE carlina.domain_recovered_job_kinds (
    queue text NOT NULL,
    kind text NOT NULL,
    PRIMARY KEY(queue,kind),
    CONSTRAINT domain_recovered_job_kinds_queue CHECK(queue ~ '^[a-z][a-z0-9._-]{0,99}$'),
    CONSTRAINT domain_recovered_job_kinds_kind CHECK(kind ~ '^[a-z][a-z0-9._-]{0,99}$')
);
INSERT INTO carlina.domain_recovered_job_kinds(queue,kind) VALUES('source','source.mutation');

CREATE FUNCTION carlina.reject_source_mutation_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- A coherent existing asset/library cascade may remove its dependent proof,
  -- but no command can delete or rewrite its own history while the asset exists.
  IF TG_OP='DELETE' AND pg_trigger_depth()>1 AND NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=OLD.asset_id AND a.library_id=OLD.library_id) THEN RETURN OLD; END IF;
  RAISE EXCEPTION 'source mutation intent and lifecycle history are immutable' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER source_mutation_intents_immutable BEFORE UPDATE OR DELETE ON carlina.source_mutation_intents FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_mutation_immutable();
CREATE TRIGGER asset_lifecycle_events_immutable BEFORE UPDATE OR DELETE ON carlina.asset_lifecycle_events FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_mutation_immutable();

CREATE FUNCTION carlina.validate_source_mutation_asset_initial_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state<>'active' OR NEW.lifecycle_generation<>0 OR NEW.lifecycle_mutation_id IS NOT NULL OR NEW.trashed_at IS NOT NULL THEN
    RAISE EXCEPTION 'assets must initialize active without source-mutation lifecycle state' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER assets_source_mutation_initial_state BEFORE INSERT ON carlina.assets FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_asset_initial_state();

CREATE FUNCTION carlina.validate_source_mutation_lifecycle_event() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record;
BEGIN
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.mutation_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.operation<>NEW.operation OR i.observed_revision_id<>NEW.observed_revision_id THEN
    RAISE EXCEPTION 'lifecycle event must name its exact immutable source mutation intent' USING ERRCODE='23514';
  END IF;
  IF NEW.transition='requested' AND (
       NEW.generation<>i.execution_generation
       OR NEW.failure_code IS NOT NULL
       OR NOT CASE i.operation
         WHEN 'trash' THEN NEW.from_state='active' AND NEW.to_state='trash_pending'
         WHEN 'restore' THEN NEW.from_state='trashed' AND NEW.to_state='restore_pending'
         ELSE FALSE
       END
  ) THEN
    RAISE EXCEPTION 'source mutation request lifecycle transition is invalid' USING ERRCODE='23514';
  END IF;
  IF NEW.transition IN ('completed','rolled_back') AND (NEW.generation<>i.execution_generation+1 OR (NEW.transition='completed' AND ((i.operation='trash' AND NEW.from_state='trash_pending' AND NEW.to_state='trashed') OR (i.operation='restore' AND NEW.from_state='restore_pending' AND NEW.to_state='active')) IS NOT TRUE) OR (NEW.transition='rolled_back' AND ((i.operation='trash' AND NEW.from_state='trash_pending' AND NEW.to_state='active') OR (i.operation='restore' AND NEW.from_state='restore_pending' AND NEW.to_state='trashed')) IS NOT TRUE)) THEN
    RAISE EXCEPTION 'source mutation terminal lifecycle transition is invalid' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER asset_lifecycle_events_valid AFTER INSERT ON carlina.asset_lifecycle_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_lifecycle_event();

CREATE FUNCTION carlina.validate_source_mutation_intent_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.mutation_id=NEW.mutation_id AND e.transition='requested' AND e.generation=NEW.execution_generation AND e.operation=NEW.operation AND e.observed_revision_id=NEW.observed_revision_id) THEN
    RAISE EXCEPTION 'source mutation intent requires its exact requested lifecycle publication' USING ERRCODE='23514';
  END IF;
  -- The durable job is part of command publication, not an after-the-fact
  -- best-effort side effect.  The current-xact witness prevents a direct
  -- insert from consuming an idempotency key or mutation/generation authority
  -- without making the command claimable by the source worker.
  IF NOT EXISTS(
    SELECT 1
    FROM carlina.jobs j
    WHERE j.queue='source'
      AND j.kind='source.mutation'
      AND j.idempotency_key='source.mutation.'||NEW.mutation_id::text
      AND j.payload=jsonb_build_object('mutation_id',NEW.mutation_id::text,'execution_generation',NEW.execution_generation)
      AND j.max_attempts=5
      AND j.state='queued'
      AND j.attempt_count=0
      AND j.failure_count=0
      AND j.lease_owner IS NULL
      AND j.lease_token IS NULL
      AND j.lease_expires_at IS NULL
      AND j.cancel_requested_at IS NULL
      AND j.finished_at IS NULL
      AND j.xmin::text::xid8=pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'source mutation intent requires its exact same-transaction queued job' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER source_mutation_intents_publication AFTER INSERT ON carlina.source_mutation_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_intent_publication();

CREATE FUNCTION carlina.validate_source_mutation_terminal_job() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record;
BEGIN
  -- Unlinked/unknown jobs remain ordinary durable-job work.  A job that names
  -- an immutable source mutation, however, cannot reach a terminal state
  -- until that mutation's exact pending asset publication has a matching
  -- completed or rolled-back lifecycle proof in this same transaction.
  SELECT * INTO i
  FROM carlina.source_mutation_intents
  WHERE NEW.idempotency_key='source.mutation.'||mutation_id::text
  FOR SHARE;
  IF NOT FOUND THEN
    RETURN NULL;
  END IF;
  -- A stale job cannot be permitted to rewrite an asset now owned by another
  -- mutation.  It may close by itself.  Only an exact still-pending owner is
  -- required to publish its terminal lifecycle proof in the same transaction.
  IF NOT EXISTS(
    SELECT 1 FROM carlina.assets a
    WHERE a.asset_id=i.asset_id
      AND a.library_id=i.library_id
      AND a.current_revision_id=i.observed_revision_id
      AND a.lifecycle_generation=i.execution_generation
      AND a.lifecycle_mutation_id=i.mutation_id
      AND a.state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
  ) THEN
    RETURN NULL;
  END IF;
  IF NOT EXISTS(
    SELECT 1
    FROM carlina.assets a
    JOIN carlina.asset_lifecycle_events e
      ON e.asset_id=a.asset_id
     AND e.library_id=a.library_id
     AND e.mutation_id=i.mutation_id
     AND e.generation=i.execution_generation+1
     AND e.transition IN ('completed','rolled_back')
     AND e.to_state=a.state
     AND e.observed_revision_id=a.current_revision_id
    WHERE a.asset_id=i.asset_id
      AND a.library_id=i.library_id
      AND a.current_revision_id=i.observed_revision_id
      AND a.lifecycle_generation=i.execution_generation+1
      AND a.lifecycle_mutation_id=i.mutation_id
      AND a.state IN ('active','trashed')
  ) THEN
    RAISE EXCEPTION 'source mutation terminal job requires exact terminal lifecycle publication' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER source_mutation_jobs_terminal
AFTER UPDATE OF state ON carlina.jobs
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
WHEN (OLD.state IS DISTINCT FROM NEW.state AND NEW.state IN ('succeeded','dead','cancelled'))
EXECUTE FUNCTION carlina.validate_source_mutation_terminal_job();

CREATE FUNCTION carlina.validate_source_mutation_event_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS(SELECT 1 FROM carlina.assets a WHERE a.asset_id=NEW.asset_id AND a.library_id=NEW.library_id AND a.current_revision_id=NEW.observed_revision_id AND a.lifecycle_generation=NEW.generation AND a.lifecycle_mutation_id=NEW.mutation_id AND a.state=NEW.to_state) THEN
    RAISE EXCEPTION 'source mutation lifecycle event requires exact asset publication' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER asset_lifecycle_events_publication AFTER INSERT ON carlina.asset_lifecycle_events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_event_publication();

CREATE FUNCTION carlina.validate_source_mutation_asset_transition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE i record; transition_name text; expected_to text; expected_from text; managed_original boolean;
BEGIN
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.lifecycle_generation<>OLD.lifecycle_generation+1 OR NEW.current_revision_id IS DISTINCT FROM OLD.current_revision_id THEN
    RAISE EXCEPTION 'asset lifecycle transition must advance exactly one fenced generation without replacing its revision' USING ERRCODE='23514';
  END IF;
  SELECT * INTO i FROM carlina.source_mutation_intents WHERE mutation_id=NEW.lifecycle_mutation_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.observed_revision_id<>NEW.current_revision_id THEN
    RAISE EXCEPTION 'asset lifecycle transition lacks exact mutation provenance' USING ERRCODE='23514';
  END IF;
  IF NEW.lifecycle_generation=i.execution_generation THEN
    transition_name:='requested'; expected_from:=CASE i.operation WHEN 'trash' THEN 'active' ELSE 'trashed' END; expected_to:=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END;
  ELSIF NEW.lifecycle_generation=i.execution_generation+1 THEN
    transition_name:=CASE WHEN NEW.state IN ('active','trashed') AND NEW.state<>CASE i.operation WHEN 'trash' THEN 'trashed' ELSE 'active' END THEN 'rolled_back' ELSE 'completed' END;
    expected_from:=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END; expected_to:=NEW.state;
  ELSE RAISE EXCEPTION 'asset lifecycle generation does not belong to mutation intent' USING ERRCODE='23514'; END IF;
  IF OLD.state<>expected_from OR NEW.state<>expected_to OR NOT EXISTS(SELECT 1 FROM carlina.asset_lifecycle_events e WHERE e.asset_id=NEW.asset_id AND e.generation=NEW.lifecycle_generation AND e.mutation_id=i.mutation_id AND e.transition=transition_name AND e.from_state=OLD.state AND e.to_state=NEW.state AND e.observed_revision_id=NEW.current_revision_id) THEN
    RAISE EXCEPTION 'asset lifecycle publication is unlinked or rewinds state' USING ERRCODE='23514';
  END IF;
  -- Lock the exact mutable revision/blob witnesses. The asset row is already
  -- update-locked by this transition, fencing current-revision replacement and
  -- source-identity attachment; these shares additionally fence blob state.
  SELECT TRUE INTO managed_original FROM carlina.asset_revisions r JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE r.revision_id=NEW.current_revision_id AND r.asset_id=NEW.asset_id AND r.library_id=NEW.library_id AND r.state='ready' AND b.state='available' AND b.purpose='original' FOR SHARE OF r,b;
  IF managed_original IS DISTINCT FROM TRUE OR EXISTS(SELECT 1 FROM carlina.source_assets sa WHERE sa.asset_id=NEW.asset_id AND sa.library_id=NEW.library_id) THEN
    RAISE EXCEPTION 'source mutation requires current managed original authority' USING ERRCODE='23514';
  END IF;
  IF transition_name='requested' AND NOT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=u.user_id WHERE s.session_id=i.created_by_session_id AND s.user_id=i.created_by_user_id AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF s,u,m) THEN
    RAISE EXCEPTION 'source mutation request requires live session contributor authority' USING ERRCODE='23514';
  END IF;
  -- Completion spends current durable actor authority. A rollback remains
  -- permitted specifically when that authority is gone: fail-closed means the
  -- pending asset returns to its previous state instead of remaining hidden.
  IF transition_name='completed' AND NOT EXISTS(SELECT 1 FROM carlina.users u JOIN carlina.library_memberships m ON m.library_id=NEW.library_id AND m.user_id=u.user_id WHERE u.user_id=i.created_by_user_id AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager','contributor') FOR SHARE OF u,m) THEN
    RAISE EXCEPTION 'source mutation terminal publication requires live durable contributor authority' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=i.created_by_user_id AND a.actor_session_id=i.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='source_mutation.'||i.operation AND a.subject_type='source_mutation' AND a.subject_id=i.mutation_id::text AND a.outcome='success' AND a.request_id=i.request_id AND a.details=jsonb_build_object('operation',i.operation,'transition',transition_name,'generation',NEW.lifecycle_generation) AND a.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'source mutation publication requires matching same-transaction audit' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER assets_source_mutation_transition AFTER UPDATE OF state,lifecycle_generation,lifecycle_mutation_id ON carlina.assets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_asset_transition();

COMMENT ON TABLE carlina.source_mutation_intents IS 'Immutable, redacted durable source-mutation commands. The first target is logical managed-original trash/restore only.';
COMMENT ON TABLE carlina.asset_lifecycle_events IS 'Append-only, generation-fenced lifecycle proof for source-mutation publication and rollback.';
