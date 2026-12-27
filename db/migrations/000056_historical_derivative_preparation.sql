-- Schema 56 is an explicitly requested, bounded preparation aggregate.  It
-- freezes private current-source witnesses, then issues the existing exact
-- schema-54 derivative operations.  It never means that native rendering has
-- completed.

CREATE TABLE carlina.library_derivative_preparation_states (
  library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
  generation bigint NOT NULL DEFAULT 0,
  current_run_id uuid,
  latest_run_id uuid,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CONSTRAINT library_derivative_preparation_state_generation CHECK (generation >= 0),
  CONSTRAINT library_derivative_preparation_state_shape CHECK (current_run_id IS NULL OR current_run_id=latest_run_id)
);

CREATE TABLE carlina.library_derivative_preparation_runs (
  run_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
  state text NOT NULL DEFAULT 'queued',
  derivative_policy_binding_id uuid NOT NULL,
  derivative_policy_binding_generation bigint NOT NULL,
  derivative_policy_id uuid NOT NULL,
  derivative_policy_definition_digest character(64) NOT NULL,
  runtime_activation_generation bigint NOT NULL,
  runtime_profile_id uuid NOT NULL,
  runtime_profile_version integer NOT NULL,
  runtime_profile_digest character(64) NOT NULL,
  runtime_validation_id bigint NOT NULL,
  runtime_capability_digest character(64) NOT NULL,
  plan_digest character(64) NOT NULL,
  cutoff_created_at timestamptz,
  cutoff_revision_id uuid,
  freeze_cursor_created_at timestamptz,
  freeze_cursor_revision_id uuid,
  schedule_cursor_ordinal bigint,
  freeze_closed_at timestamptz,
  examined_count bigint NOT NULL DEFAULT 0,
  frozen_count bigint NOT NULL DEFAULT 0,
  processed_count bigint NOT NULL DEFAULT 0,
  scheduled_count bigint NOT NULL DEFAULT 0,
  already_ready_count bigint NOT NULL DEFAULT 0,
  stale_count bigint NOT NULL DEFAULT 0,
  ineligible_count bigint NOT NULL DEFAULT 0,
  run_revision bigint NOT NULL DEFAULT 1,
  root_job_id uuid,
  current_job_id uuid,
  created_by_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
  created_by_session_id uuid NOT NULL REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
  created_by_csrf_hash character(64) NOT NULL,
  request_id text NOT NULL,
  coordinator_job_id uuid,
  coordinator_lease_token uuid,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  completed_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CONSTRAINT library_derivative_preparation_runs_state CHECK (state IN ('queued','freezing','scheduling','cancel_requested','completed','cancelled','dead','superseded')),
  CONSTRAINT library_derivative_preparation_runs_binding_fk FOREIGN KEY (derivative_policy_binding_id,library_id,derivative_policy_binding_generation,derivative_policy_id,derivative_policy_definition_digest)
    REFERENCES carlina.library_derivative_policy_bindings(binding_id,library_id,generation,policy_id,policy_definition_digest) ON DELETE RESTRICT,
  CONSTRAINT library_derivative_preparation_runs_runtime_fk FOREIGN KEY (runtime_activation_generation,runtime_profile_id,runtime_profile_version,runtime_profile_digest,runtime_validation_id,runtime_capability_digest)
    REFERENCES carlina.media_runtime_activations(activation_generation,profile_id,profile_version,profile_digest,validation_id,capability_digest) ON DELETE RESTRICT,
  CONSTRAINT library_derivative_preparation_runs_scope_digest CHECK (derivative_policy_definition_digest ~ '^[0-9a-f]{64}$' AND runtime_profile_digest ~ '^[0-9a-f]{64}$' AND runtime_capability_digest ~ '^[0-9a-f]{64}$' AND plan_digest ~ '^[0-9a-f]{64}$'),
  CONSTRAINT library_derivative_preparation_runs_cutoff_shape CHECK ((cutoff_created_at IS NULL AND cutoff_revision_id IS NULL) OR (cutoff_created_at IS NOT NULL AND cutoff_revision_id IS NOT NULL)),
  CONSTRAINT library_derivative_preparation_runs_cursor_shape CHECK ((freeze_cursor_created_at IS NULL AND freeze_cursor_revision_id IS NULL) OR (freeze_cursor_created_at IS NOT NULL AND freeze_cursor_revision_id IS NOT NULL)),
  CONSTRAINT library_derivative_preparation_runs_counts CHECK (examined_count>=0 AND frozen_count>=0 AND processed_count>=0 AND scheduled_count>=0 AND already_ready_count>=0 AND stale_count>=0 AND ineligible_count>=0 AND examined_count=frozen_count+ineligible_count AND processed_count=scheduled_count+already_ready_count+stale_count AND processed_count<=frozen_count),
  CONSTRAINT library_derivative_preparation_runs_complete CHECK (state<>'completed' OR (freeze_closed_at IS NOT NULL AND completed_at IS NOT NULL AND processed_count=frozen_count)),
  CONSTRAINT library_derivative_preparation_runs_terminal CHECK ((state IN ('completed','cancelled','dead','superseded')) = (completed_at IS NOT NULL)),
  CONSTRAINT library_derivative_preparation_runs_request CHECK (created_by_csrf_hash ~ '^[0-9a-f]{64}$' AND request_id=btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128),
  CONSTRAINT library_derivative_preparation_runs_coordinator_shape CHECK ((coordinator_job_id IS NULL AND coordinator_lease_token IS NULL) OR (coordinator_job_id IS NOT NULL AND coordinator_lease_token IS NOT NULL)),
  CONSTRAINT library_derivative_preparation_runs_identity UNIQUE(run_id,library_id)
);
CREATE UNIQUE INDEX library_derivative_preparation_one_active ON carlina.library_derivative_preparation_runs(library_id) WHERE state IN ('queued','freezing','scheduling','cancel_requested');
CREATE INDEX asset_revisions_derivative_preparation_frontier ON carlina.asset_revisions(library_id,created_at,revision_id) WHERE state='ready';

ALTER TABLE carlina.library_derivative_preparation_states
  ADD CONSTRAINT library_derivative_preparation_state_current_fk FOREIGN KEY(current_run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) DEFERRABLE INITIALLY IMMEDIATE,
  ADD CONSTRAINT library_derivative_preparation_state_latest_fk FOREIGN KEY(latest_run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) DEFERRABLE INITIALLY IMMEDIATE;

CREATE TABLE carlina.library_derivative_preparation_work_items (
  run_id uuid NOT NULL,
  ordinal bigint NOT NULL,
  library_id uuid NOT NULL,
  asset_id uuid NOT NULL,
  revision_id uuid NOT NULL,
  source_blob_id uuid NOT NULL,
  source_store_id uuid NOT NULL,
  source_sha256 character(64) NOT NULL,
  source_attachment_generation bigint NOT NULL,
  source_binding_id uuid,
  source_binding_authority_revision bigint,
  source_selection_generation bigint,
  source_selection_digest character(64),
  source_byte_length bigint NOT NULL,
  source_width integer NOT NULL,
  source_height integer NOT NULL,
  width integer NOT NULL,
  height integer NOT NULL,
  orientation smallint NOT NULL,
  focal_revision bigint NOT NULL,
  plan_digest character(64) NOT NULL,
  classification text,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(run_id,ordinal),
  CONSTRAINT library_derivative_preparation_work_run_fk FOREIGN KEY(run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) ON DELETE RESTRICT,
  CONSTRAINT library_derivative_preparation_work_revision_fk FOREIGN KEY(revision_id,library_id) REFERENCES carlina.asset_revisions(revision_id,library_id),
  CONSTRAINT library_derivative_preparation_work_asset_revision_fk FOREIGN KEY(asset_id,revision_id) REFERENCES carlina.asset_revisions(asset_id,revision_id),
  CONSTRAINT library_derivative_preparation_work_blob_fk FOREIGN KEY(source_blob_id,library_id) REFERENCES carlina.blobs(blob_id,library_id),
  CONSTRAINT library_derivative_preparation_work_store_fk FOREIGN KEY(source_store_id) REFERENCES carlina.stores(store_id),
  CONSTRAINT library_derivative_preparation_work_source_shape CHECK ((source_binding_id IS NULL AND source_binding_authority_revision IS NULL AND source_selection_generation IS NULL AND source_selection_digest IS NULL) OR (source_binding_id IS NOT NULL AND source_binding_authority_revision>0 AND source_selection_generation>0 AND source_selection_digest ~ '^[0-9a-f]{64}$')),
  CONSTRAINT library_derivative_preparation_work_fields CHECK (ordinal>=0 AND source_attachment_generation>=0 AND focal_revision>=0 AND source_byte_length>0 AND source_width>0 AND source_height>0 AND width>0 AND height>0 AND orientation BETWEEN 1 AND 8 AND source_sha256 ~ '^[0-9a-f]{64}$' AND plan_digest ~ '^[0-9a-f]{64}$' AND (classification IS NULL OR classification IN ('scheduled','already_ready','stale','ineligible'))),
  CONSTRAINT library_derivative_preparation_work_identity UNIQUE(run_id,asset_id,revision_id)
);
CREATE INDEX library_derivative_preparation_work_schedule ON carlina.library_derivative_preparation_work_items(run_id,ordinal) WHERE classification IS NULL;

CREATE TABLE carlina.library_derivative_preparation_work_item_variants (
  run_id uuid NOT NULL,
  work_ordinal bigint NOT NULL,
  variant_ordinal smallint NOT NULL,
  variant_id uuid NOT NULL,
  priority smallint NOT NULL,
  service_level text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(run_id,work_ordinal,variant_ordinal),
  CONSTRAINT library_derivative_preparation_variant_work_fk FOREIGN KEY(run_id,work_ordinal) REFERENCES carlina.library_derivative_preparation_work_items(run_id,ordinal) ON DELETE RESTRICT,
  CONSTRAINT library_derivative_preparation_variant_ordinal CHECK(variant_ordinal>=0 AND priority BETWEEN -10000 AND 10000 AND service_level IN ('immediate_catalogue','browsing','rich_background','feature_dependency','interactive_detail'))
);

CREATE TABLE carlina.library_derivative_preparation_commands (
  command_id uuid PRIMARY KEY DEFAULT gen_random_uuid(), library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
  run_id uuid NOT NULL, command text NOT NULL, command_sha256 character(64) NOT NULL,
  expected_generation bigint NOT NULL, resulting_generation bigint NOT NULL,
  actor_user_id uuid NOT NULL REFERENCES carlina.users(user_id) ON DELETE RESTRICT,
  actor_session_id uuid NOT NULL REFERENCES carlina.sessions(session_id) ON DELETE RESTRICT,
  actor_csrf_hash character(64) NOT NULL,
  request_id text NOT NULL,idempotency_key text NOT NULL,created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CONSTRAINT library_derivative_preparation_command_fields CHECK(command IN ('start','cancel','retry') AND command_sha256 ~ '^[0-9a-f]{64}$' AND actor_csrf_hash ~ '^[0-9a-f]{64}$' AND expected_generation>=0 AND resulting_generation=expected_generation+1 AND request_id=btrim(request_id) AND octet_length(request_id) BETWEEN 1 AND 128 AND idempotency_key=btrim(idempotency_key) AND octet_length(idempotency_key) BETWEEN 1 AND 200),
  CONSTRAINT library_derivative_preparation_command_replay UNIQUE(actor_user_id,library_id,idempotency_key),
  CONSTRAINT library_derivative_preparation_command_run_fk FOREIGN KEY(run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) ON DELETE RESTRICT
);
CREATE TABLE carlina.library_derivative_preparation_jobs (
  job_id uuid PRIMARY KEY REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT, run_id uuid NOT NULL, library_id uuid NOT NULL,
  batch_number bigint NOT NULL, sequence_number bigint NOT NULL, created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CONSTRAINT library_derivative_preparation_job_run_fk FOREIGN KEY(run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) ON DELETE RESTRICT,
  CONSTRAINT library_derivative_preparation_job_numbers CHECK(batch_number>=0 AND sequence_number>=0),
  UNIQUE(run_id,batch_number), UNIQUE(run_id,sequence_number)
);

CREATE FUNCTION carlina.guard_library_derivative_preparation_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'historical derivative preparation history is immutable' USING ERRCODE='55000'; END; $$;
CREATE FUNCTION carlina.guard_library_derivative_preparation_run() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='UPDATE' AND (NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id OR NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation OR NEW.derivative_policy_id IS DISTINCT FROM OLD.derivative_policy_id OR NEW.derivative_policy_definition_digest IS DISTINCT FROM OLD.derivative_policy_definition_digest OR NEW.runtime_activation_generation IS DISTINCT FROM OLD.runtime_activation_generation OR NEW.runtime_profile_id IS DISTINCT FROM OLD.runtime_profile_id OR NEW.runtime_profile_version IS DISTINCT FROM OLD.runtime_profile_version OR NEW.runtime_profile_digest IS DISTINCT FROM OLD.runtime_profile_digest OR NEW.runtime_validation_id IS DISTINCT FROM OLD.runtime_validation_id OR NEW.runtime_capability_digest IS DISTINCT FROM OLD.runtime_capability_digest OR NEW.plan_digest IS DISTINCT FROM OLD.plan_digest OR NEW.cutoff_created_at IS DISTINCT FROM OLD.cutoff_created_at OR NEW.cutoff_revision_id IS DISTINCT FROM OLD.cutoff_revision_id OR NEW.created_by_user_id IS DISTINCT FROM OLD.created_by_user_id OR NEW.created_by_session_id IS DISTINCT FROM OLD.created_by_session_id OR NEW.created_by_csrf_hash IS DISTINCT FROM OLD.created_by_csrf_hash OR NEW.request_id IS DISTINCT FROM OLD.request_id OR NEW.created_at IS DISTINCT FROM OLD.created_at OR (OLD.root_job_id IS NOT NULL AND NEW.root_job_id IS DISTINCT FROM OLD.root_job_id)) THEN RAISE EXCEPTION 'historical derivative preparation scope is immutable' USING ERRCODE='55000'; END IF;
  IF TG_OP='UPDATE' AND OLD.state IN ('completed','cancelled','superseded') AND NEW.state IS DISTINCT FROM OLD.state THEN RAISE EXCEPTION 'terminal historical derivative preparation may not resume' USING ERRCODE='55000'; END IF;
  IF TG_OP='UPDATE' AND OLD.state='dead' AND NEW.state IN ('queued','scheduling') AND (NEW.run_revision<>OLD.run_revision+1 OR NEW.completed_at IS NOT NULL) THEN RAISE EXCEPTION 'historical derivative preparation retry requires exactly one new sealed coordinator revision' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND OLD.state<>'dead' AND NEW.run_revision IS DISTINCT FROM OLD.run_revision THEN RAISE EXCEPTION 'historical derivative preparation revision advances only from a dead run' USING ERRCODE='55000'; END IF;
  IF TG_OP='INSERT' THEN
    PERFORM carlina.require_executable_derivative_policy_binding(NEW.library_id,NEW.derivative_policy_binding_id,NEW.derivative_policy_binding_generation,NEW.derivative_policy_id,NEW.derivative_policy_definition_digest);
    IF NOT EXISTS(SELECT 1 FROM carlina.library_derivative_policy_bindings b WHERE b.binding_id=NEW.derivative_policy_binding_id AND b.library_id=NEW.library_id AND b.runtime_activation_generation=NEW.runtime_activation_generation AND b.runtime_profile_id=NEW.runtime_profile_id AND b.runtime_profile_version=NEW.runtime_profile_version AND b.runtime_profile_digest=NEW.runtime_profile_digest AND b.runtime_validation_id=NEW.runtime_validation_id AND b.runtime_capability_digest=NEW.runtime_capability_digest) THEN RAISE EXCEPTION 'historical derivative preparation runtime scope mismatches binding' USING ERRCODE='23514'; END IF;
  END IF;
  RETURN NEW;
END; $$;
CREATE FUNCTION carlina.guard_library_derivative_preparation_work() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE run_state text; closed timestamptz;
BEGIN
 SELECT state,freeze_closed_at INTO run_state,closed FROM carlina.library_derivative_preparation_runs WHERE run_id=NEW.run_id AND library_id=NEW.library_id FOR UPDATE;
 IF run_state IS NULL OR closed IS NOT NULL OR run_state NOT IN ('queued','freezing') THEN RAISE EXCEPTION 'historical derivative preparation workset is closed' USING ERRCODE='55000'; END IF;
 RETURN NEW;
END; $$;
CREATE FUNCTION carlina.guard_library_derivative_preparation_variant() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE run_state text; closed timestamptz;
BEGIN
  SELECT r.state,r.freeze_closed_at INTO run_state,closed
  FROM carlina.library_derivative_preparation_work_items w
  JOIN carlina.library_derivative_preparation_runs r ON r.run_id=w.run_id AND r.library_id=w.library_id
  WHERE w.run_id=NEW.run_id AND w.ordinal=NEW.work_ordinal FOR UPDATE OF r;
  IF run_state IS NULL OR closed IS NOT NULL OR run_state NOT IN ('queued','freezing') THEN RAISE EXCEPTION 'historical derivative preparation variants require an open workset' USING ERRCODE='55000'; END IF;
  RETURN NEW;
END; $$;
-- Control facts are append-only.  Validate the complete transaction after the
-- command, audit, state head and first coordinator job have all been written;
-- this closes the direct-DML shortcut without imposing an artificial write
-- order on the service transaction.
CREATE FUNCTION carlina.validate_library_derivative_preparation_run() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE row_run record;
BEGIN
  SELECT * INTO row_run FROM carlina.library_derivative_preparation_runs WHERE run_id=COALESCE(NEW.run_id,OLD.run_id);
  IF row_run.run_id IS NULL THEN RETURN NULL; END IF;
  IF TG_OP='INSERT' AND NOT EXISTS (
    SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id
    JOIN carlina.library_memberships m ON m.library_id=row_run.library_id AND m.user_id=s.user_id
    WHERE s.session_id=row_run.created_by_session_id AND s.user_id=row_run.created_by_user_id
      AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp()
      AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager')
  ) THEN RAISE EXCEPTION 'historical derivative preparation requires a live owner or manager session' USING ERRCODE='23514'; END IF;
  IF NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_jobs pj JOIN carlina.jobs j ON j.job_id=pj.job_id
    WHERE pj.job_id=row_run.root_job_id AND pj.run_id=row_run.run_id AND pj.library_id=row_run.library_id
      AND j.queue='media' AND j.kind='media.derivative_preparation'
      AND j.payload->>'run_id'=row_run.run_id::text AND j.payload->>'library_id'=row_run.library_id::text)
    OR NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_jobs pj JOIN carlina.jobs j ON j.job_id=pj.job_id
    WHERE pj.job_id=row_run.current_job_id AND pj.run_id=row_run.run_id AND pj.library_id=row_run.library_id
      AND j.queue='media' AND j.kind='media.derivative_preparation'
      AND j.payload->>'run_id'=row_run.run_id::text AND j.payload->>'library_id'=row_run.library_id::text)
  THEN RAISE EXCEPTION 'historical derivative preparation requires exact coordinator job provenance' USING ERRCODE='23514'; END IF;
  IF TG_OP='INSERT' AND NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_commands c JOIN carlina.audit_events a ON a.actor_user_id=c.actor_user_id AND a.actor_session_id=c.actor_session_id AND a.library_id=c.library_id AND a.request_id=c.request_id
    WHERE c.run_id=row_run.run_id AND c.library_id=row_run.library_id AND c.command='start'
      AND a.event_type='derivative_preparation.start' AND a.subject_type='derivative_preparation' AND a.subject_id=row_run.run_id::text AND a.outcome='success'
      AND a.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'historical derivative preparation requires matching start command and audit' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE FUNCTION carlina.validate_library_derivative_preparation_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE state_row record;
BEGIN
  SELECT * INTO state_row FROM carlina.library_derivative_preparation_states WHERE library_id=COALESCE(NEW.library_id,OLD.library_id);
  IF state_row.library_id IS NULL THEN RETURN NULL; END IF;
  IF state_row.latest_run_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_runs r WHERE r.run_id=state_row.latest_run_id AND r.library_id=state_row.library_id) THEN RAISE EXCEPTION 'historical derivative preparation state requires latest run' USING ERRCODE='23514'; END IF;
  IF state_row.current_run_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_runs r WHERE r.run_id=state_row.current_run_id AND r.library_id=state_row.library_id AND r.state IN ('queued','freezing','scheduling','cancel_requested','dead')) THEN RAISE EXCEPTION 'historical derivative preparation state points to non-current run' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND NEW.generation=OLD.generation+1 AND NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_commands c JOIN carlina.audit_events a ON a.actor_user_id=c.actor_user_id AND a.actor_session_id=c.actor_session_id AND a.library_id=c.library_id AND a.request_id=c.request_id
    WHERE c.library_id=NEW.library_id AND c.run_id=NEW.latest_run_id AND c.expected_generation=OLD.generation AND c.resulting_generation=NEW.generation
      AND a.event_type='derivative_preparation.'||c.command AND a.subject_type='derivative_preparation' AND a.subject_id=c.run_id::text AND a.outcome='success' AND a.xmin::text::xid8=pg_current_xact_id()) THEN RAISE EXCEPTION 'historical derivative preparation state advance requires matching command and audit' USING ERRCODE='23514'; END IF;
  IF TG_OP='UPDATE' AND NEW.generation NOT IN (OLD.generation,OLD.generation+1) THEN RAISE EXCEPTION 'historical derivative preparation state generation must advance exactly once' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
CREATE FUNCTION carlina.guard_library_derivative_preparation_classification() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_runs r
    JOIN carlina.library_derivative_preparation_jobs pj ON pj.job_id=r.current_job_id AND pj.run_id=r.run_id
    JOIN carlina.jobs j ON j.job_id=pj.job_id
    WHERE r.run_id=NEW.run_id AND r.library_id=NEW.library_id AND r.state='scheduling'
      AND j.state='running' AND j.lease_owner IS NOT NULL AND j.lease_token IS NOT NULL AND j.lease_expires_at>clock_timestamp()
      AND j.queue='media' AND j.kind='media.derivative_preparation'
      AND j.payload->>'run_id'=r.run_id::text AND j.payload->>'library_id'=r.library_id::text)
  THEN RAISE EXCEPTION 'historical derivative preparation classification requires its live coordinator lease' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;
CREATE FUNCTION carlina.validate_library_derivative_preparation_terminal() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record; scheduled bigint; ready bigint; stale bigint;
BEGIN
  SELECT * INTO r FROM carlina.library_derivative_preparation_runs WHERE run_id=NEW.run_id;
  IF r.run_id IS NULL OR r.state<>'completed' THEN RETURN NULL; END IF;
  SELECT count(*) FILTER (WHERE classification='scheduled'),count(*) FILTER (WHERE classification='already_ready'),count(*) FILTER (WHERE classification='stale') INTO scheduled,ready,stale FROM carlina.library_derivative_preparation_work_items WHERE run_id=r.run_id;
  IF r.freeze_closed_at IS NULL OR r.processed_count<>r.frozen_count OR r.scheduled_count<>scheduled OR r.already_ready_count<>ready OR r.stale_count<>stale OR r.processed_count<>scheduled+ready+stale OR EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_work_items WHERE run_id=r.run_id AND classification IS NULL) THEN RAISE EXCEPTION 'completed historical derivative preparation lacks complete classified work proof' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;
-- Coordinator mutations carry a durable job/lease witness.  A heartbeat is
-- deliberately required in this same transaction, rather than merely a
-- previously-live lease, so a direct writer cannot borrow an old coordinator.
CREATE FUNCTION carlina.has_library_derivative_preparation_worker_proof(candidate_run uuid, candidate_job uuid, candidate_lease uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT candidate_job IS NOT NULL AND candidate_lease IS NOT NULL AND EXISTS (
    SELECT 1 FROM carlina.library_derivative_preparation_jobs pj
    JOIN carlina.jobs j ON j.job_id=pj.job_id
    JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.lease_token=candidate_lease
    WHERE pj.run_id=candidate_run AND pj.job_id=candidate_job
      AND j.queue='media' AND j.kind='media.derivative_preparation'
      AND j.payload=jsonb_build_object('run_id',candidate_run::text,'library_id',pj.library_id::text)
      AND j.xmin::text::xid8=pg_current_xact_id() AND ja.xmin::text::xid8=pg_current_xact_id()
      AND ((j.state='running' AND j.lease_token=candidate_lease AND j.lease_owner IS NOT NULL AND j.lease_expires_at>clock_timestamp() AND ja.status='running')
        OR (j.state IN ('succeeded','dead','cancelled') AND ja.status IN ('succeeded','failed','cancelled')))
  )
$$;
-- Reconciliation is intentionally narrower than worker publication: it may
-- only terminalize the exact current coordinator after the queue has already
-- sealed its final attempt.  Dead remains current for explicit Retry;
-- cancelled is cleared by the matching state transition.
CREATE FUNCTION carlina.has_library_derivative_preparation_reconciliation_proof(candidate_run uuid, candidate_job uuid, target_state text) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT EXISTS (
    SELECT 1 FROM carlina.library_derivative_preparation_jobs pj
    JOIN carlina.jobs j ON j.job_id=pj.job_id
    JOIN carlina.job_attempts ja ON ja.job_id=j.job_id AND ja.attempt_number=j.attempt_count
    WHERE pj.run_id=candidate_run AND pj.job_id=candidate_job
      AND j.queue='media' AND j.kind='media.derivative_preparation'
      AND j.payload=jsonb_build_object('run_id',candidate_run::text,'library_id',pj.library_id::text)
      AND ((target_state='dead' AND j.state='dead' AND j.attempt_count=j.max_attempts AND ja.status IN ('failed','lease_expired'))
        OR (target_state='cancelled' AND j.state='cancelled' AND ja.status='cancelled'))
  )
$$;

CREATE FUNCTION carlina.has_library_derivative_preparation_command_proof(candidate_library uuid, candidate_run uuid, expected bigint, resulting bigint) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT EXISTS (
    SELECT 1 FROM carlina.library_derivative_preparation_commands c
    JOIN carlina.audit_events a ON a.actor_user_id=c.actor_user_id AND a.actor_session_id=c.actor_session_id
      AND a.library_id=c.library_id AND a.request_id=c.request_id
    WHERE c.library_id=candidate_library AND c.run_id=candidate_run
      AND c.expected_generation=expected AND c.resulting_generation=resulting
      AND c.xmin::text::xid8=pg_current_xact_id()
      AND a.event_type='derivative_preparation.'||c.command AND a.subject_type='derivative_preparation'
      AND a.subject_id=c.run_id::text AND a.outcome='success' AND a.details=jsonb_build_object('generation',c.resulting_generation) AND a.xmin::text::xid8=pg_current_xact_id()
  )
$$;
CREATE FUNCTION carlina.has_library_derivative_preparation_command_action(candidate_library uuid, candidate_run uuid, action_name text) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_commands c JOIN carlina.audit_events a ON a.actor_user_id=c.actor_user_id AND a.actor_session_id=c.actor_session_id AND a.library_id=c.library_id AND a.request_id=c.request_id WHERE c.library_id=candidate_library AND c.run_id=candidate_run AND c.command=action_name AND c.xmin::text::xid8=pg_current_xact_id() AND a.event_type='derivative_preparation.'||action_name AND a.subject_type='derivative_preparation' AND a.subject_id=candidate_run::text AND a.outcome='success' AND a.details=jsonb_build_object('generation',c.resulting_generation) AND a.xmin::text::xid8=pg_current_xact_id())
$$;
-- This is intentionally a row-locking PERFORM, not an EXISTS predicate.  The
-- validator holds the exact session/user/membership authority through commit:
-- a concurrent revocation either wins before publication (then this raises) or
-- waits behind the publication lock.  The session→user→membership order is
-- shared by the run and command publication validators.
CREATE FUNCTION carlina.require_library_derivative_preparation_live_actor(candidate_library uuid, candidate_user uuid, candidate_session uuid, candidate_csrf character(64)) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  PERFORM 1
  FROM carlina.sessions s
  JOIN carlina.users u ON u.user_id=s.user_id
  JOIN carlina.library_memberships m ON m.library_id=candidate_library AND m.user_id=s.user_id
  WHERE s.session_id=candidate_session AND s.user_id=candidate_user AND s.csrf_hash=candidate_csrf
    AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision
    AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp()
    AND u.state='active' AND m.state='active' AND m.role IN ('owner','manager')
  FOR SHARE OF s,u,m;
  IF NOT FOUND THEN RAISE EXCEPTION 'historical derivative preparation requires live owner or manager authority' USING ERRCODE='23514'; END IF;
END; $$;

CREATE OR REPLACE FUNCTION carlina.guard_library_derivative_preparation_work() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record;
BEGIN
 SELECT state,freeze_closed_at,coordinator_job_id,coordinator_lease_token INTO r FROM carlina.library_derivative_preparation_runs WHERE run_id=NEW.run_id AND library_id=NEW.library_id FOR UPDATE;
 IF r.state IS NULL OR r.freeze_closed_at IS NOT NULL OR r.state NOT IN ('queued','freezing') OR NOT carlina.has_library_derivative_preparation_worker_proof(NEW.run_id,r.coordinator_job_id,r.coordinator_lease_token) THEN RAISE EXCEPTION 'historical derivative preparation workset requires its current live coordinator heartbeat' USING ERRCODE='55000'; END IF;
 RETURN NEW;
END; $$;
CREATE OR REPLACE FUNCTION carlina.guard_library_derivative_preparation_variant() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record;
BEGIN
  SELECT run_row.state,run_row.freeze_closed_at,run_row.coordinator_job_id,run_row.coordinator_lease_token,run_row.derivative_policy_id INTO r
  FROM carlina.library_derivative_preparation_work_items w JOIN carlina.library_derivative_preparation_runs run_row ON run_row.run_id=w.run_id AND run_row.library_id=w.library_id
  WHERE w.run_id=NEW.run_id AND w.ordinal=NEW.work_ordinal FOR UPDATE OF run_row;
  IF r.state IS NULL OR r.freeze_closed_at IS NOT NULL OR r.state NOT IN ('queued','freezing') OR NOT carlina.has_library_derivative_preparation_worker_proof(NEW.run_id,r.coordinator_job_id,r.coordinator_lease_token) OR NOT EXISTS(SELECT 1 FROM carlina.derivative_variants v WHERE v.variant_id=NEW.variant_id AND v.policy_id=r.derivative_policy_id) THEN RAISE EXCEPTION 'historical derivative preparation variant requires exact policy and coordinator heartbeat' USING ERRCODE='55000'; END IF;
  RETURN NEW;
END; $$;
CREATE OR REPLACE FUNCTION carlina.guard_library_derivative_preparation_classification() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record;
BEGIN
  SELECT run_id,state,coordinator_job_id,coordinator_lease_token INTO r FROM carlina.library_derivative_preparation_runs WHERE run_id=NEW.run_id AND library_id=NEW.library_id;
  IF r.state<>'scheduling' OR NOT carlina.has_library_derivative_preparation_worker_proof(r.run_id,r.coordinator_job_id,r.coordinator_lease_token) THEN RAISE EXCEPTION 'historical derivative preparation classification requires its current live coordinator heartbeat' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_preparation_run() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record; control_ok boolean; worker_ok boolean; reconciliation_ok boolean;
BEGIN
  SELECT * INTO r FROM carlina.library_derivative_preparation_runs WHERE run_id=NEW.run_id;
  IF r.run_id IS NULL THEN RETURN NULL; END IF;
  IF NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_jobs pj JOIN carlina.jobs j ON j.job_id=pj.job_id
    WHERE pj.job_id=r.root_job_id AND pj.run_id=r.run_id AND pj.library_id=r.library_id AND pj.batch_number=0
      AND j.queue='media' AND j.kind='media.derivative_preparation' AND j.idempotency_key='derivative-preparation:'||r.run_id::text||':0'
      AND j.payload=jsonb_build_object('run_id',r.run_id::text,'library_id',r.library_id::text))
    OR NOT EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_jobs pj JOIN carlina.jobs j ON j.job_id=pj.job_id
    WHERE pj.job_id=r.current_job_id AND pj.run_id=r.run_id AND pj.library_id=r.library_id
      AND j.queue='media' AND j.kind='media.derivative_preparation' AND j.idempotency_key='derivative-preparation:'||r.run_id::text||':'||pj.batch_number::text
      AND j.payload=jsonb_build_object('run_id',r.run_id::text,'library_id',r.library_id::text))
  THEN RAISE EXCEPTION 'historical derivative preparation requires exact coordinator job provenance' USING ERRCODE='23514'; END IF;
  IF r.coordinator_job_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_jobs pj WHERE pj.job_id=r.coordinator_job_id AND pj.run_id=r.run_id AND pj.library_id=r.library_id) THEN RAISE EXCEPTION 'historical derivative preparation coordinator witness is foreign' USING ERRCODE='23514'; END IF;
  IF TG_OP='INSERT' THEN
    PERFORM carlina.require_library_derivative_preparation_live_actor(r.library_id,r.created_by_user_id,r.created_by_session_id,r.created_by_csrf_hash);
    IF NOT carlina.has_library_derivative_preparation_command_action(r.library_id,r.run_id,'start') THEN RAISE EXCEPTION 'historical derivative preparation requires live owner start provenance' USING ERRCODE='23514'; END IF;
    RETURN NULL;
  END IF;
  control_ok:=carlina.has_library_derivative_preparation_command_proof(r.library_id,r.run_id,(SELECT generation FROM carlina.library_derivative_preparation_states WHERE library_id=r.library_id)-1,(SELECT generation FROM carlina.library_derivative_preparation_states WHERE library_id=r.library_id));
  worker_ok:=carlina.has_library_derivative_preparation_worker_proof(r.run_id,r.coordinator_job_id,r.coordinator_lease_token);
  reconciliation_ok:=(r.state='dead' AND carlina.has_library_derivative_preparation_reconciliation_proof(r.run_id,r.current_job_id,'dead')) OR (r.state='cancelled' AND carlina.has_library_derivative_preparation_reconciliation_proof(r.run_id,r.current_job_id,'cancelled'));
  IF NOT control_ok AND NOT worker_ok AND NOT reconciliation_ok THEN RAISE EXCEPTION 'historical derivative preparation mutation requires command, coordinator heartbeat, or sealed reconciliation proof' USING ERRCODE='23514'; END IF;
  IF r.state IN ('completed','superseded') AND NOT worker_ok THEN RAISE EXCEPTION 'historical derivative preparation terminal worker state requires coordinator proof' USING ERRCODE='23514'; END IF;
  IF r.state='dead' AND NOT worker_ok AND NOT reconciliation_ok THEN RAISE EXCEPTION 'historical derivative preparation dead state requires coordinator or reaper proof' USING ERRCODE='23514'; END IF;
  IF r.state='cancelled' AND NOT control_ok AND NOT worker_ok AND NOT reconciliation_ok THEN RAISE EXCEPTION 'historical derivative preparation cancellation requires command, coordinator, or reaper proof' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_preparation_state() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record;
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>0 OR NEW.current_run_id IS NOT NULL OR NEW.latest_run_id IS NOT NULL THEN RAISE EXCEPTION 'historical derivative preparation state must begin empty at generation zero' USING ERRCODE='23514'; END IF;
    RETURN NULL;
  END IF;
  IF NEW.generation=OLD.generation THEN
    IF NEW.latest_run_id IS DISTINCT FROM OLD.latest_run_id OR (NEW.current_run_id IS DISTINCT FROM OLD.current_run_id AND NOT (OLD.current_run_id IS NOT NULL AND NEW.current_run_id IS NULL AND (EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs rr WHERE rr.run_id=OLD.current_run_id AND (carlina.has_library_derivative_preparation_worker_proof(rr.run_id,rr.coordinator_job_id,rr.coordinator_lease_token) OR carlina.has_library_derivative_preparation_reconciliation_proof(rr.run_id,rr.current_job_id,'cancelled'))) OR carlina.has_library_derivative_preparation_command_action(NEW.library_id,OLD.current_run_id,'cancel')))) THEN RAISE EXCEPTION 'historical derivative preparation worker, reaper, or cancel may only clear its exact current run' USING ERRCODE='23514'; END IF;
    RETURN NULL;
  END IF;
  IF NEW.generation<>OLD.generation+1 OR NOT carlina.has_library_derivative_preparation_command_proof(NEW.library_id,NEW.latest_run_id,OLD.generation,NEW.generation) OR NOT ((OLD.current_run_id IS NULL AND NEW.current_run_id=NEW.latest_run_id AND carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'start') AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs run_row WHERE run_row.run_id=NEW.latest_run_id AND run_row.library_id=NEW.library_id AND run_row.state='queued' AND run_row.xmin::text::xid8=pg_current_xact_id())) OR (carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'cancel') AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs run_row WHERE run_row.run_id=NEW.latest_run_id AND run_row.library_id=NEW.library_id AND run_row.state IN ('cancel_requested','cancelled'))) OR (OLD.current_run_id=NEW.latest_run_id AND NEW.current_run_id=NEW.latest_run_id AND carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'retry') AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs run_row WHERE run_row.run_id=NEW.latest_run_id AND run_row.library_id=NEW.library_id AND run_row.state IN ('queued','scheduling') AND run_row.run_revision>1))) THEN RAISE EXCEPTION 'historical derivative preparation state advance has invalid command transition' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.validate_library_derivative_preparation_command() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM carlina.require_library_derivative_preparation_live_actor(NEW.library_id,NEW.actor_user_id,NEW.actor_session_id,NEW.actor_csrf_hash);
  IF NOT carlina.has_library_derivative_preparation_command_proof(NEW.library_id,NEW.run_id,NEW.expected_generation,NEW.resulting_generation) THEN RAISE EXCEPTION 'historical derivative preparation command requires same-transaction audit/state proof' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

CREATE FUNCTION carlina.guard_library_derivative_preparation_job() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.job_id=NEW.job_id AND j.queue='media' AND j.kind='media.derivative_preparation' AND j.idempotency_key='derivative-preparation:'||NEW.run_id::text||':'||NEW.batch_number::text AND j.payload=jsonb_build_object('run_id',NEW.run_id::text,'library_id',NEW.library_id::text)) THEN RAISE EXCEPTION 'historical derivative preparation job link is not exact coordinator provenance' USING ERRCODE='23514'; END IF;
  RETURN NEW;
END; $$;
CREATE FUNCTION carlina.guard_linked_derivative_preparation_job_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_jobs pj WHERE pj.job_id=OLD.job_id)
    AND (NEW.queue IS DISTINCT FROM OLD.queue OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key OR NEW.payload IS DISTINCT FROM OLD.payload) THEN
    RAISE EXCEPTION 'linked historical derivative preparation coordinator identity is immutable' USING ERRCODE='55000';
  END IF;
  RETURN NEW;
END; $$;

CREATE TRIGGER library_derivative_preparation_run_guard BEFORE INSERT OR UPDATE ON carlina.library_derivative_preparation_runs FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_run();
CREATE TRIGGER library_derivative_preparation_state_delete_guard BEFORE DELETE ON carlina.library_derivative_preparation_states FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_history();
CREATE TRIGGER library_derivative_preparation_run_delete_guard BEFORE DELETE ON carlina.library_derivative_preparation_runs FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_history();
CREATE TRIGGER library_derivative_preparation_work_guard BEFORE INSERT ON carlina.library_derivative_preparation_work_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_work();
CREATE TRIGGER library_derivative_preparation_variant_guard BEFORE INSERT ON carlina.library_derivative_preparation_work_item_variants FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_variant();
CREATE FUNCTION carlina.guard_library_derivative_preparation_work_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.ordinal IS DISTINCT FROM OLD.ordinal OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.revision_id IS DISTINCT FROM OLD.revision_id OR NEW.source_blob_id IS DISTINCT FROM OLD.source_blob_id OR NEW.source_store_id IS DISTINCT FROM OLD.source_store_id OR NEW.source_sha256 IS DISTINCT FROM OLD.source_sha256 OR NEW.source_attachment_generation IS DISTINCT FROM OLD.source_attachment_generation OR NEW.source_binding_id IS DISTINCT FROM OLD.source_binding_id OR NEW.source_binding_authority_revision IS DISTINCT FROM OLD.source_binding_authority_revision OR NEW.source_selection_generation IS DISTINCT FROM OLD.source_selection_generation OR NEW.source_selection_digest IS DISTINCT FROM OLD.source_selection_digest OR NEW.source_byte_length IS DISTINCT FROM OLD.source_byte_length OR NEW.source_width IS DISTINCT FROM OLD.source_width OR NEW.source_height IS DISTINCT FROM OLD.source_height OR NEW.width IS DISTINCT FROM OLD.width OR NEW.height IS DISTINCT FROM OLD.height OR NEW.orientation IS DISTINCT FROM OLD.orientation OR NEW.focal_revision IS DISTINCT FROM OLD.focal_revision OR NEW.plan_digest IS DISTINCT FROM OLD.plan_digest OR NEW.created_at IS DISTINCT FROM OLD.created_at OR OLD.classification IS NOT NULL OR NEW.classification IS NULL THEN RAISE EXCEPTION 'historical derivative preparation work witness is immutable' USING ERRCODE='55000'; END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER library_derivative_preparation_work_update_guard BEFORE UPDATE ON carlina.library_derivative_preparation_work_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_work_update();
CREATE TRIGGER library_derivative_preparation_work_delete_guard BEFORE DELETE ON carlina.library_derivative_preparation_work_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_history();
CREATE TRIGGER library_derivative_preparation_variants_immutable BEFORE UPDATE OR DELETE ON carlina.library_derivative_preparation_work_item_variants FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_history();
CREATE TRIGGER library_derivative_preparation_commands_immutable BEFORE UPDATE OR DELETE ON carlina.library_derivative_preparation_commands FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_history();
CREATE TRIGGER library_derivative_preparation_jobs_immutable BEFORE UPDATE OR DELETE ON carlina.library_derivative_preparation_jobs FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_history();
CREATE TRIGGER library_derivative_preparation_job_guard BEFORE INSERT ON carlina.library_derivative_preparation_jobs FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_job();
CREATE TRIGGER linked_derivative_preparation_job_identity_guard BEFORE UPDATE OF queue,kind,idempotency_key,payload ON carlina.jobs FOR EACH ROW EXECUTE FUNCTION carlina.guard_linked_derivative_preparation_job_identity();
CREATE TRIGGER library_derivative_preparation_work_classification_guard BEFORE UPDATE OF classification ON carlina.library_derivative_preparation_work_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_classification();
CREATE CONSTRAINT TRIGGER library_derivative_preparation_run_valid AFTER INSERT OR UPDATE ON carlina.library_derivative_preparation_runs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_derivative_preparation_run();
CREATE CONSTRAINT TRIGGER library_derivative_preparation_state_valid AFTER INSERT OR UPDATE ON carlina.library_derivative_preparation_states DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_derivative_preparation_state();
CREATE CONSTRAINT TRIGGER library_derivative_preparation_terminal_valid AFTER INSERT OR UPDATE ON carlina.library_derivative_preparation_runs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_derivative_preparation_terminal();
CREATE CONSTRAINT TRIGGER library_derivative_preparation_command_valid AFTER INSERT ON carlina.library_derivative_preparation_commands DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_library_derivative_preparation_command();
CREATE FUNCTION carlina.guard_library_derivative_preparation_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'historical derivative preparation authority may not be truncated' USING ERRCODE='55000'; END; $$;
CREATE TRIGGER library_derivative_preparation_states_no_truncate BEFORE TRUNCATE ON carlina.library_derivative_preparation_states FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_library_derivative_preparation_truncate();
CREATE TRIGGER library_derivative_preparation_runs_no_truncate BEFORE TRUNCATE ON carlina.library_derivative_preparation_runs FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_library_derivative_preparation_truncate();
CREATE TRIGGER library_derivative_preparation_work_no_truncate BEFORE TRUNCATE ON carlina.library_derivative_preparation_work_items FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_library_derivative_preparation_truncate();
CREATE TRIGGER library_derivative_preparation_variants_no_truncate BEFORE TRUNCATE ON carlina.library_derivative_preparation_work_item_variants FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_library_derivative_preparation_truncate();
CREATE TRIGGER library_derivative_preparation_commands_no_truncate BEFORE TRUNCATE ON carlina.library_derivative_preparation_commands FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_library_derivative_preparation_truncate();
CREATE TRIGGER library_derivative_preparation_jobs_no_truncate BEFORE TRUNCATE ON carlina.library_derivative_preparation_jobs FOR EACH STATEMENT EXECUTE FUNCTION carlina.guard_library_derivative_preparation_truncate();

COMMENT ON TABLE carlina.library_derivative_preparation_work_items IS 'Private immutable historical-image preparation witnesses. Never expose IDs, source facts, blob facts, or plan digests to a browser.';
