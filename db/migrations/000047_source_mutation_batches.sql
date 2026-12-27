-- Phase 2D: bounded Gallery bulk logical trash. The parent is only an
-- issuance coordinator; each accepted item still creates the ordinary
-- source_mutation intent/event/audit/job and owns its own lifecycle fence.

CREATE TABLE carlina.source_mutation_batches (
    batch_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    state text NOT NULL DEFAULT 'queued',
    generation bigint NOT NULL DEFAULT 1,
    item_count integer NOT NULL,
    created_by_user_id uuid NOT NULL,
    created_by_session_id uuid NOT NULL,
    request_id text NOT NULL,
    command_sha256 text NOT NULL,
    idempotency_key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_mutation_batches_state CHECK (state IN ('queued','completed','cancelled','dead')),
    CONSTRAINT source_mutation_batches_generation CHECK (generation >= 1),
    CONSTRAINT source_mutation_batches_items CHECK (item_count BETWEEN 1 AND 100),
    CONSTRAINT source_mutation_batches_request CHECK (request_id=btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128),
    CONSTRAINT source_mutation_batches_digest CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT source_mutation_batches_key CHECK (idempotency_key=btrim(idempotency_key) AND octet_length(idempotency_key) BETWEEN 1 AND 200),
    CONSTRAINT source_mutation_batches_replay UNIQUE(created_by_user_id,idempotency_key),
    CONSTRAINT source_mutation_batches_terminal CHECK ((state IN ('completed','cancelled','dead')) = (completed_at IS NOT NULL)),
    CONSTRAINT source_mutation_batches_session_actor_fk FOREIGN KEY(created_by_session_id,created_by_user_id)
        REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT
);

INSERT INTO carlina.domain_recovered_job_kinds(queue,kind) VALUES('source','source.mutation.batch');

-- Inputs stay immutable even when an asset later becomes hidden or changes
-- revision. Fresh driver preflight captures all mutable authority; no source,
-- path, library, or lifecycle witness is frozen into the batch.
CREATE TABLE carlina.source_mutation_batch_items (
    batch_id uuid NOT NULL REFERENCES carlina.source_mutation_batches(batch_id) ON DELETE RESTRICT,
    ordinal integer NOT NULL,
    asset_id uuid NOT NULL,
    expected_revision_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(batch_id,ordinal),
    CONSTRAINT source_mutation_batch_items_ordinal CHECK (ordinal BETWEEN 1 AND 100)
);

CREATE UNIQUE INDEX source_mutation_batch_items_one_asset ON carlina.source_mutation_batch_items(batch_id,asset_id);

CREATE TABLE carlina.source_mutation_batch_item_states (
    batch_id uuid NOT NULL,
    ordinal integer NOT NULL,
    state text NOT NULL DEFAULT 'queued',
    code text,
    mutation_id uuid UNIQUE REFERENCES carlina.source_mutation_intents(mutation_id) ON DELETE RESTRICT,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(batch_id,ordinal),
    FOREIGN KEY(batch_id,ordinal) REFERENCES carlina.source_mutation_batch_items(batch_id,ordinal) ON DELETE RESTRICT,
    CONSTRAINT source_mutation_batch_item_states_value CHECK (state IN ('queued','issued','failed','cancelled')),
    CONSTRAINT source_mutation_batch_item_states_shape CHECK ((state='issued') = (mutation_id IS NOT NULL)),
    CONSTRAINT source_mutation_batch_item_states_code CHECK (code IS NULL OR (code=btrim(code) AND code ~ '^[a-z0-9._-]{1,80}$'))
);

CREATE TABLE carlina.source_mutation_batch_commands (
    command_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    batch_id uuid NOT NULL REFERENCES carlina.source_mutation_batches(batch_id) ON DELETE RESTRICT,
    command text NOT NULL,
    expected_generation bigint NOT NULL,
    resulting_generation bigint NOT NULL,
    command_sha256 text NOT NULL,
    actor_user_id uuid NOT NULL,
    actor_session_id uuid NOT NULL,
    request_id text NOT NULL,
    idempotency_key text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_mutation_batch_commands_value CHECK (command IN ('start','cancel','retry')),
    CONSTRAINT source_mutation_batch_commands_generation CHECK (expected_generation >= 0 AND resulting_generation=expected_generation+1),
    CONSTRAINT source_mutation_batch_commands_digest CHECK (command_sha256 ~ '^[0-9a-f]{64}$'),
    CONSTRAINT source_mutation_batch_commands_request CHECK (request_id=btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128),
    CONSTRAINT source_mutation_batch_commands_key CHECK (idempotency_key=btrim(idempotency_key) AND octet_length(idempotency_key) BETWEEN 1 AND 200),
    CONSTRAINT source_mutation_batch_commands_replay UNIQUE(actor_user_id,batch_id,idempotency_key),
    CONSTRAINT source_mutation_batch_commands_generation_unique UNIQUE(batch_id,resulting_generation),
    CONSTRAINT source_mutation_batch_commands_session_actor_fk FOREIGN KEY(actor_session_id,actor_user_id)
        REFERENCES carlina.sessions(session_id,user_id) ON DELETE RESTRICT
);

CREATE TABLE carlina.source_mutation_batch_jobs (
    job_id uuid PRIMARY KEY REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT,
    batch_id uuid NOT NULL REFERENCES carlina.source_mutation_batches(batch_id) ON DELETE RESTRICT,
    generation bigint NOT NULL,
    sequence bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT source_mutation_batch_jobs_generation CHECK (generation >= 1),
    CONSTRAINT source_mutation_batch_jobs_sequence CHECK (sequence >= 0),
    CONSTRAINT source_mutation_batch_jobs_unique UNIQUE(batch_id,generation,sequence)
);

CREATE FUNCTION carlina.source_mutation_batch_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'source mutation batch immutable history' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER source_mutation_batch_items_immutable BEFORE UPDATE OR DELETE ON carlina.source_mutation_batch_items FOR EACH ROW EXECUTE FUNCTION carlina.source_mutation_batch_immutable();
CREATE TRIGGER source_mutation_batch_commands_immutable BEFORE UPDATE OR DELETE ON carlina.source_mutation_batch_commands FOR EACH ROW EXECUTE FUNCTION carlina.source_mutation_batch_immutable();
CREATE TRIGGER source_mutation_batch_jobs_immutable BEFORE UPDATE OR DELETE ON carlina.source_mutation_batch_jobs FOR EACH ROW EXECUTE FUNCTION carlina.source_mutation_batch_immutable();

CREATE FUNCTION carlina.validate_source_mutation_batch_item_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS(
    SELECT 1 FROM carlina.source_mutation_batches b
    WHERE b.batch_id=NEW.batch_id AND b.state='queued' AND b.generation=1
      AND b.xmin::text::xid8=pg_current_xact_id()
  ) THEN RAISE EXCEPTION 'batch items may only be inserted with their new parent' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER source_mutation_batch_items_insert_guard BEFORE INSERT ON carlina.source_mutation_batch_items FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_item_insert();

CREATE FUNCTION carlina.validate_source_mutation_batch_item_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.state<>'queued' OR NEW.code IS NOT NULL OR NEW.mutation_id IS NOT NULL
       OR NOT EXISTS(
         SELECT 1 FROM carlina.source_mutation_batches b
         JOIN carlina.source_mutation_batch_items i ON i.batch_id=b.batch_id AND i.ordinal=NEW.ordinal
         WHERE b.batch_id=NEW.batch_id AND b.state='queued' AND b.generation=1
           AND b.xmin::text::xid8=pg_current_xact_id()
           AND i.xmin::text::xid8=pg_current_xact_id()
       ) THEN RAISE EXCEPTION 'batch item must initialize queued with its new parent' USING ERRCODE='23514'; END IF;
  ELSIF NEW.batch_id IS DISTINCT FROM OLD.batch_id OR NEW.ordinal<>OLD.ordinal THEN
    RAISE EXCEPTION 'batch item state identity is immutable' USING ERRCODE='23514';
  ELSIF NOT ((OLD.state='queued' AND NEW.state IN ('issued','failed','cancelled')) OR (OLD.state IN ('failed','cancelled') AND NEW.state='queued')) THEN
    RAISE EXCEPTION 'invalid source mutation batch item transition' USING ERRCODE='23514';
  END IF;
  IF NEW.state='queued' AND (NEW.code IS NOT NULL OR NEW.mutation_id IS NOT NULL) THEN RAISE EXCEPTION 'queued batch item has no outcome' USING ERRCODE='23514'; END IF;
  IF NEW.state='issued' AND NEW.code IS NOT NULL THEN RAISE EXCEPTION 'issued batch item has no failure code' USING ERRCODE='23514'; END IF;
  IF NEW.state IN ('failed','cancelled') AND (NEW.code IS NULL OR NEW.mutation_id IS NOT NULL) THEN RAISE EXCEPTION 'terminal unissued batch item shape invalid' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND NEW.state='issued' AND NOT EXISTS(
    SELECT 1 FROM carlina.source_mutation_intents i
    JOIN carlina.source_mutation_batch_items bi ON bi.batch_id=NEW.batch_id AND bi.ordinal=NEW.ordinal
    JOIN carlina.source_mutation_batches b ON b.batch_id=NEW.batch_id
    JOIN carlina.source_mutation_batch_jobs bj ON bj.batch_id=b.batch_id AND bj.generation=b.generation
    JOIN carlina.jobs j ON j.job_id=bj.job_id
    WHERE i.mutation_id=NEW.mutation_id AND i.asset_id=bi.asset_id AND i.observed_revision_id=bi.expected_revision_id
      AND i.xmin::text::xid8=pg_current_xact_id() AND j.state='running'
      AND j.xmin::text::xid8=pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'batch item child intent linkage invalid' USING ERRCODE='23514';
  END IF;
  IF TG_OP='UPDATE' AND NEW.state='failed' AND OLD.state='queued' AND NOT (
    (NEW.code IN ('unavailable','authority_lost') AND EXISTS(SELECT 1 FROM carlina.source_mutation_batches b JOIN carlina.source_mutation_batch_jobs bj ON bj.batch_id=b.batch_id AND bj.generation=b.generation JOIN carlina.jobs j ON j.job_id=bj.job_id WHERE b.batch_id=NEW.batch_id AND j.state='running' AND j.xmin::text::xid8=pg_current_xact_id()))
    OR (NEW.code='driver_failed' AND EXISTS(SELECT 1 FROM carlina.source_mutation_batches b JOIN carlina.source_mutation_batch_jobs bj ON bj.batch_id=b.batch_id AND bj.generation=b.generation JOIN carlina.jobs j ON j.job_id=bj.job_id WHERE b.batch_id=NEW.batch_id AND j.state IN ('dead','cancelled') AND j.xmin::text::xid8=pg_current_xact_id()))
  ) THEN RAISE EXCEPTION 'batch item failure requires its exact driver' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND NEW.state='cancelled' AND OLD.state='queued' AND (NEW.code<>'cancelled' OR NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_commands c WHERE c.batch_id=NEW.batch_id AND c.command='cancel' AND c.xmin::text::xid8=pg_current_xact_id())) THEN
    RAISE EXCEPTION 'batch item cancellation requires same-transaction cancel command' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND NEW.state='queued' AND OLD.state IN ('failed','cancelled') AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_commands c WHERE c.batch_id=NEW.batch_id AND c.command='retry' AND c.xmin::text::xid8=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'batch item retry requires same-transaction retry command' USING ERRCODE='23514'; END IF;
  NEW.updated_at:=clock_timestamp(); RETURN NEW;
END; $$;
CREATE TRIGGER source_mutation_batch_item_states_valid BEFORE INSERT OR UPDATE ON carlina.source_mutation_batch_item_states FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_item_state();
CREATE TRIGGER source_mutation_batch_item_states_delete_guard BEFORE DELETE ON carlina.source_mutation_batch_item_states FOR EACH ROW EXECUTE FUNCTION carlina.source_mutation_batch_immutable();

CREATE FUNCTION carlina.validate_source_mutation_batch_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.batch_id<>OLD.batch_id OR NEW.item_count<>OLD.item_count OR NEW.created_by_user_id<>OLD.created_by_user_id OR NEW.created_by_session_id<>OLD.created_by_session_id OR NEW.request_id<>OLD.request_id OR NEW.command_sha256<>OLD.command_sha256 OR NEW.idempotency_key<>OLD.idempotency_key OR NEW.created_at<>OLD.created_at THEN RAISE EXCEPTION 'batch root fields are immutable' USING ERRCODE='23514'; END IF;
  IF NEW.generation=OLD.generation THEN
    IF OLD.state<>'queued' OR NEW.state NOT IN ('completed','dead') OR NEW.completed_at IS NULL THEN
      RAISE EXCEPTION 'invalid batch terminal transition' USING ERRCODE='23514';
    END IF;
  ELSIF NEW.generation=OLD.generation+1 THEN
    IF NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_commands c WHERE c.batch_id=NEW.batch_id AND c.resulting_generation=NEW.generation AND c.xmin::text::xid8=pg_current_xact_id()) THEN
      RAISE EXCEPTION 'batch generation requires one same-transaction command' USING ERRCODE='23514';
    END IF;
    IF NOT ((OLD.state='queued' AND NEW.state='cancelled' AND NEW.completed_at IS NOT NULL)
            OR (OLD.state IN ('completed','cancelled','dead') AND NEW.state='queued' AND NEW.completed_at IS NULL)) THEN
      RAISE EXCEPTION 'invalid batch command transition' USING ERRCODE='23514';
    END IF;
  ELSE
    RAISE EXCEPTION 'batch generation transition invalid' USING ERRCODE='23514';
  END IF;
  NEW.updated_at:=clock_timestamp(); RETURN NEW;
END; $$;
CREATE TRIGGER source_mutation_batches_valid BEFORE UPDATE ON carlina.source_mutation_batches FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_update();
CREATE TRIGGER source_mutation_batches_delete_guard BEFORE DELETE ON carlina.source_mutation_batches FOR EACH ROW EXECUTE FUNCTION carlina.source_mutation_batch_immutable();

CREATE FUNCTION carlina.validate_source_mutation_batch_command() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE item_total integer;
BEGIN
  IF NEW.command='start' AND NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batches b WHERE b.batch_id=NEW.batch_id AND b.state='queued' AND b.generation=1 AND b.created_by_user_id=NEW.actor_user_id AND b.created_by_session_id=NEW.actor_session_id AND b.request_id=NEW.request_id AND b.command_sha256=NEW.command_sha256 AND b.idempotency_key=NEW.idempotency_key AND NEW.expected_generation=0 AND NEW.resulting_generation=1) THEN RAISE EXCEPTION 'batch start command does not prove root publication' USING ERRCODE='23514'; END IF;
  IF NEW.command IN ('cancel','retry') AND NOT EXISTS(
    SELECT 1 FROM carlina.source_mutation_batches b
    WHERE b.batch_id=NEW.batch_id AND b.created_by_user_id=NEW.actor_user_id
      AND b.generation=NEW.resulting_generation
      AND b.state=CASE NEW.command WHEN 'cancel' THEN 'cancelled' ELSE 'queued' END
      AND b.xmin::text::xid8=pg_current_xact_id()
  ) THEN RAISE EXCEPTION 'batch control command does not prove root transition' USING ERRCODE='23514'; END IF;
  PERFORM 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id
  WHERE s.session_id=NEW.actor_session_id AND s.user_id=NEW.actor_user_id
    AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision
    AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
    AND u.state='active'
  FOR SHARE OF s,u;
  IF NOT FOUND THEN RAISE EXCEPTION 'batch command actor authority is not live' USING ERRCODE='23514'; END IF;
  SELECT item_count INTO item_total FROM carlina.source_mutation_batches WHERE batch_id=NEW.batch_id;
  IF NOT EXISTS(
    SELECT 1 FROM carlina.audit_events a
    WHERE a.actor_user_id=NEW.actor_user_id AND a.actor_session_id=NEW.actor_session_id
      AND a.library_id IS NULL AND a.event_type='source_mutation_batch.'||NEW.command
      AND a.subject_type='source_mutation_batch' AND a.subject_id=NEW.batch_id::text
      AND a.outcome='success' AND a.request_id=NEW.request_id
      AND a.details=jsonb_build_object('operation',NEW.command,'generation',NEW.resulting_generation,'item_count',item_total)
      AND a.xmin::text::xid8=pg_current_xact_id()
  ) THEN RAISE EXCEPTION 'batch command requires matching same-transaction audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER source_mutation_batch_commands_valid AFTER INSERT ON carlina.source_mutation_batch_commands DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_command();

CREATE FUNCTION carlina.validate_source_mutation_batch_initial_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state<>'queued' OR NEW.generation<>1 OR NEW.completed_at IS NOT NULL
     OR (SELECT count(*) FROM carlina.source_mutation_batch_items i WHERE i.batch_id=NEW.batch_id)<>NEW.item_count
     OR (SELECT count(*) FROM carlina.source_mutation_batch_item_states s WHERE s.batch_id=NEW.batch_id AND s.state='queued' AND s.code IS NULL AND s.mutation_id IS NULL)<>NEW.item_count
     OR EXISTS(SELECT 1 FROM carlina.source_mutation_batch_items i WHERE i.batch_id=NEW.batch_id AND i.ordinal NOT BETWEEN 1 AND NEW.item_count)
     OR NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_commands c WHERE c.batch_id=NEW.batch_id AND c.command='start' AND c.expected_generation=0 AND c.resulting_generation=1 AND c.command_sha256=NEW.command_sha256 AND c.actor_user_id=NEW.created_by_user_id AND c.actor_session_id=NEW.created_by_session_id AND c.request_id=NEW.request_id AND c.idempotency_key=NEW.idempotency_key AND c.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_jobs bj JOIN carlina.jobs j ON j.job_id=bj.job_id WHERE bj.batch_id=NEW.batch_id AND bj.generation=1 AND bj.sequence=0 AND bj.xmin::text::xid8=pg_current_xact_id() AND j.xmin::text::xid8=pg_current_xact_id() AND j.queue='source' AND j.kind='source.mutation.batch' AND j.payload=jsonb_build_object('batch_id',NEW.batch_id::text,'generation',1,'sequence',0) AND j.state='queued' AND j.priority=850 AND j.max_attempts=5)
  THEN RAISE EXCEPTION 'batch parent requires complete initial publication' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER source_mutation_batches_initial_publication AFTER INSERT ON carlina.source_mutation_batches DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_initial_publication();

CREATE FUNCTION carlina.validate_source_mutation_batch_job() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS(
    SELECT 1 FROM carlina.source_mutation_batch_jobs bj JOIN carlina.jobs j ON j.job_id=bj.job_id
    WHERE bj.job_id=NEW.job_id AND bj.xmin::text::xid8=pg_current_xact_id()
      AND j.xmin::text::xid8=pg_current_xact_id() AND j.queue='source' AND j.kind='source.mutation.batch'
      AND j.idempotency_key='source.mutation.batch.'||NEW.batch_id::text||'.'||NEW.generation::text||'.'||NEW.sequence::text
      AND j.payload=jsonb_build_object('batch_id',NEW.batch_id::text,'generation',NEW.generation,'sequence',NEW.sequence)
      AND j.state='queued' AND j.priority=850 AND j.max_attempts=5
  ) THEN
    RAISE EXCEPTION 'batch driver job linkage invalid' USING ERRCODE='23514';
  END IF;
  IF NEW.sequence=0 THEN
    IF NOT EXISTS(
      SELECT 1 FROM carlina.source_mutation_batches b
      WHERE b.batch_id=NEW.batch_id AND b.generation=NEW.generation AND b.state='queued'
        AND b.xmin::text::xid8=pg_current_xact_id()
    ) THEN RAISE EXCEPTION 'initial batch driver requires its root publication' USING ERRCODE='23514'; END IF;
  ELSIF NOT EXISTS(
    SELECT 1 FROM carlina.source_mutation_batch_jobs prior JOIN carlina.jobs j ON j.job_id=prior.job_id
    JOIN carlina.source_mutation_batches b ON b.batch_id=NEW.batch_id
    WHERE prior.batch_id=NEW.batch_id AND prior.generation=NEW.generation AND prior.sequence=NEW.sequence-1
      AND j.state='succeeded' AND j.xmin::text::xid8=pg_current_xact_id()
      AND b.generation=NEW.generation AND b.state='queued'
  ) THEN RAISE EXCEPTION 'batch continuation requires the preceding successful driver' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER source_mutation_batch_jobs_link AFTER INSERT ON carlina.source_mutation_batch_jobs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_job();

CREATE FUNCTION carlina.validate_source_mutation_batch_final_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.state='queued' THEN
    IF NEW.generation>1 AND (
      NOT EXISTS(SELECT 1 FROM carlina.source_mutation_batch_item_states s WHERE s.batch_id=NEW.batch_id AND s.state='queued')
      OR NOT EXISTS(
        SELECT 1 FROM carlina.source_mutation_batch_jobs bj JOIN carlina.jobs j ON j.job_id=bj.job_id
        WHERE bj.batch_id=NEW.batch_id AND bj.generation=NEW.generation AND bj.sequence=0
          AND bj.xmin::text::xid8=pg_current_xact_id() AND j.xmin::text::xid8=pg_current_xact_id()
          AND j.state='queued'
      )
    ) THEN RAISE EXCEPTION 'retried batch requires queued work and a fresh driver' USING ERRCODE='23514'; END IF;
  ELSIF NEW.state='cancelled' THEN
    IF EXISTS(SELECT 1 FROM carlina.source_mutation_batch_item_states s WHERE s.batch_id=NEW.batch_id AND s.state='queued') THEN
      RAISE EXCEPTION 'cancelled batch cannot retain queued items' USING ERRCODE='23514';
    END IF;
  ELSIF NEW.state IN ('completed','dead') THEN
    IF EXISTS(SELECT 1 FROM carlina.source_mutation_batch_item_states s WHERE s.batch_id=NEW.batch_id AND s.state='queued')
       OR NOT EXISTS(
         SELECT 1 FROM carlina.source_mutation_batch_jobs bj JOIN carlina.jobs j ON j.job_id=bj.job_id
         WHERE bj.batch_id=NEW.batch_id AND bj.generation=NEW.generation
           AND j.xmin::text::xid8=pg_current_xact_id()
           AND ((NEW.state='completed' AND j.state='succeeded') OR (NEW.state='dead' AND j.state IN ('dead','cancelled')))
       ) THEN RAISE EXCEPTION 'terminal batch requires its exact terminal driver and no queued work' USING ERRCODE='23514'; END IF;
  END IF;
  RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER source_mutation_batches_final_state AFTER UPDATE ON carlina.source_mutation_batches DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_mutation_batch_final_state();

COMMENT ON TABLE carlina.source_mutation_batches IS 'Bounded parent coordinator for Gallery bulk logical trash; never a lifecycle authority.';
