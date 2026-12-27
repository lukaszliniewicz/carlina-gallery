-- Plan 1 adds finite published readiness without changing schema 56's sealed
-- scheduling facts, existing profiles, operations, jobs, or runtime authority.
CREATE TABLE carlina.library_derivative_preparation_refinement_plans (
 run_id uuid PRIMARY KEY,
 library_id uuid NOT NULL,
 plan_version smallint NOT NULL DEFAULT 1 CHECK(plan_version=1),
 actor_auth_revision bigint NOT NULL CHECK(actor_auth_revision>=0),
 phase text NOT NULL DEFAULT 'capturing' CHECK(phase IN ('capturing','preparing','completed','completed_with_issues','cancelled','superseded','dead')),
 projection_state text NOT NULL DEFAULT 'clean' CHECK(projection_state IN ('clean','refreshing')),
 observed_visibility_generation bigint NOT NULL CHECK(observed_visibility_generation>=0),
 cursor_ordinal bigint NOT NULL DEFAULT -1 CHECK(cursor_ordinal>=-1),
 generation bigint NOT NULL DEFAULT 0 CHECK(generation>=0),
 current_job_id uuid REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT,
 coordinator_job_id uuid REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT,
 coordinator_lease_token uuid,
 coordinator_generation bigint,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) ON DELETE RESTRICT,
 CHECK((coordinator_job_id IS NULL AND coordinator_lease_token IS NULL AND coordinator_generation IS NULL)
    OR (coordinator_job_id IS NOT NULL AND coordinator_lease_token IS NOT NULL AND coordinator_generation>0))
);
CREATE UNIQUE INDEX library_derivative_preparation_refinement_active
 ON carlina.library_derivative_preparation_refinement_plans(library_id) WHERE phase IN ('capturing','preparing','dead');
CREATE TABLE carlina.library_derivative_preparation_refinement_items (
 run_id uuid NOT NULL REFERENCES carlina.library_derivative_preparation_refinement_plans(run_id) ON DELETE RESTRICT,
 ordinal bigint NOT NULL,
 final_plan_digest character(64) NOT NULL CHECK(final_plan_digest ~ '^[0-9a-f]{64}$'),
 final_operation_id uuid REFERENCES carlina.derivative_operations(operation_id) ON DELETE RESTRICT,
 initial_ready boolean NOT NULL DEFAULT false,
 final_ready boolean NOT NULL DEFAULT false,
 outcome text NOT NULL DEFAULT 'pending' CHECK(outcome IN ('pending','ready','failed','stale')),
 visibility_generation bigint NOT NULL CHECK(visibility_generation>=0),
 PRIMARY KEY(run_id,ordinal),
 FOREIGN KEY(run_id,ordinal) REFERENCES carlina.library_derivative_preparation_work_items(run_id,ordinal) ON DELETE RESTRICT,
 CHECK(NOT final_ready OR initial_ready),
 CHECK(final_ready=(outcome='ready'))
);
CREATE INDEX library_derivative_preparation_refinement_unresolved
 ON carlina.library_derivative_preparation_refinement_items(run_id,ordinal) WHERE outcome IN ('pending','failed');
CREATE INDEX library_derivative_preparation_refinement_operation
 ON carlina.library_derivative_preparation_refinement_items(final_operation_id) WHERE final_operation_id IS NOT NULL;
CREATE TABLE carlina.library_derivative_preparation_refinement_variants (
 run_id uuid NOT NULL,
 work_ordinal bigint NOT NULL,
 variant_ordinal smallint NOT NULL CHECK(variant_ordinal BETWEEN 0 AND 21),
 variant_id uuid NOT NULL REFERENCES carlina.derivative_variants(variant_id) ON DELETE RESTRICT,
 priority smallint NOT NULL CHECK(priority=100),
 service_level text NOT NULL CHECK(service_level='rich_background'),
 PRIMARY KEY(run_id,work_ordinal,variant_ordinal),
 UNIQUE(run_id,work_ordinal,variant_id),
 FOREIGN KEY(run_id,work_ordinal) REFERENCES carlina.library_derivative_preparation_refinement_items(run_id,ordinal) ON DELETE RESTRICT
);
CREATE TABLE carlina.library_derivative_preparation_refinement_shards (
 run_id uuid NOT NULL REFERENCES carlina.library_derivative_preparation_refinement_plans(run_id) ON DELETE RESTRICT,
 shard smallint NOT NULL CHECK(shard BETWEEN 0 AND 63),
 initial_ready bigint NOT NULL DEFAULT 0 CHECK(initial_ready>=0),
 final_ready bigint NOT NULL DEFAULT 0 CHECK(final_ready>=0),
 pending bigint NOT NULL DEFAULT 0 CHECK(pending>=0),
 failed bigint NOT NULL DEFAULT 0 CHECK(failed>=0),
 stale bigint NOT NULL DEFAULT 0 CHECK(stale>=0),
 PRIMARY KEY(run_id,shard),
 CHECK(final_ready<=initial_ready)
);

-- A continuation carries the exact same-transaction heartbeat/attempt proof
-- as the existing coordinator. The current job may have moved to its next page;
-- the separate coordinator witness still seals the page just published.
CREATE FUNCTION carlina.has_derivative_preparation_refinement_worker_proof(candidate_run uuid)
 RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS (
  SELECT 1 FROM carlina.library_derivative_preparation_refinement_plans p
  JOIN carlina.jobs j ON j.job_id=p.coordinator_job_id
  JOIN carlina.job_attempts a ON a.job_id=j.job_id AND a.lease_token=p.coordinator_lease_token
  WHERE p.run_id=candidate_run AND j.queue='media' AND j.kind='media.derivative_preparation_refinement'
   AND j.payload=jsonb_build_object('run_id',p.run_id::text,'library_id',p.library_id::text,'generation',p.coordinator_generation)
   AND j.idempotency_key='media.derivative_preparation_refinement:'||p.run_id::text||':'||p.coordinator_generation::text
   AND j.xmin::text::xid8=pg_current_xact_id() AND a.xmin::text::xid8=pg_current_xact_id()
   AND ((j.state='running' AND j.lease_token=p.coordinator_lease_token AND j.lease_owner IS NOT NULL AND j.lease_expires_at>clock_timestamp() AND a.status='running')
     OR (j.state IN ('succeeded','dead','cancelled') AND a.status IN ('succeeded','failed','cancelled')))
 )
$$;
CREATE FUNCTION carlina.has_derivative_preparation_refinement_base_proof(candidate_run uuid)
 RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs r WHERE r.run_id=candidate_run
  AND carlina.has_library_derivative_preparation_worker_proof(r.run_id,r.coordinator_job_id,r.coordinator_lease_token))
$$;
CREATE FUNCTION carlina.guard_derivative_preparation_refinement_capture() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE r record; candidate_ordinal bigint;
BEGIN
 IF TG_OP<>'INSERT' THEN RAISE EXCEPTION 'finite preparation targets are immutable' USING ERRCODE='55000'; END IF;
 candidate_ordinal:=(to_jsonb(NEW)->>'work_ordinal')::bigint;
 IF candidate_ordinal IS NULL THEN candidate_ordinal:=(to_jsonb(NEW)->>'ordinal')::bigint; END IF;
 SELECT run.* INTO r FROM carlina.library_derivative_preparation_runs run
  JOIN carlina.library_derivative_preparation_work_items w ON w.run_id=run.run_id AND w.ordinal=candidate_ordinal
  JOIN carlina.library_derivative_preparation_refinement_plans p ON p.run_id=run.run_id
  WHERE run.run_id=NEW.run_id;
 IF r.run_id IS NULL OR r.freeze_closed_at IS NOT NULL OR r.state NOT IN ('queued','freezing')
   OR NOT carlina.has_derivative_preparation_refinement_base_proof(NEW.run_id) THEN
  RAISE EXCEPTION 'finite preparation capture requires open frozen work and its live coordinator' USING ERRCODE='55000';
 END IF;
 IF TG_TABLE_NAME='library_derivative_preparation_refinement_items' AND ((to_jsonb(NEW)->>'final_operation_id') IS NOT NULL OR (to_jsonb(NEW)->>'initial_ready')::boolean OR (to_jsonb(NEW)->>'final_ready')::boolean OR to_jsonb(NEW)->>'outcome'<>'pending') THEN RAISE EXCEPTION 'finite preparation items begin pending' USING ERRCODE='23514'; END IF;
 IF TG_TABLE_NAME='library_derivative_preparation_refinement_variants' AND NOT EXISTS(
  SELECT 1 FROM carlina.derivative_variants v WHERE v.variant_id=(to_jsonb(NEW)->>'variant_id')::uuid AND v.policy_id=r.derivative_policy_id) THEN
  RAISE EXCEPTION 'finite preparation target requires the captured policy' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER derivative_preparation_refinement_variants_capture BEFORE INSERT OR UPDATE OR DELETE
 ON carlina.library_derivative_preparation_refinement_variants FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_refinement_capture();
CREATE TRIGGER derivative_preparation_refinement_items_capture BEFORE INSERT
 ON carlina.library_derivative_preparation_refinement_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_refinement_capture();
CREATE FUNCTION carlina.guard_derivative_preparation_refinement_item() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' OR NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.ordinal IS DISTINCT FROM OLD.ordinal
  OR NEW.final_plan_digest IS DISTINCT FROM OLD.final_plan_digest
  OR (OLD.final_operation_id IS NOT NULL AND NEW.final_operation_id IS DISTINCT FROM OLD.final_operation_id) THEN
  RAISE EXCEPTION 'finite preparation item identity and operation link are immutable' USING ERRCODE='55000';
 END IF;
 IF NOT carlina.has_derivative_preparation_refinement_worker_proof(NEW.run_id) THEN
  RAISE EXCEPTION 'finite preparation projection requires its live coordinator' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER derivative_preparation_refinement_items_guard BEFORE UPDATE OR DELETE
 ON carlina.library_derivative_preparation_refinement_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_refinement_item();
CREATE FUNCTION carlina.guard_derivative_preparation_refinement_shard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' OR (TG_OP='UPDATE' AND (NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.shard IS DISTINCT FROM OLD.shard)) THEN
  RAISE EXCEPTION 'finite preparation shards are fixed' USING ERRCODE='55000';
 END IF;
 IF NOT carlina.has_derivative_preparation_refinement_worker_proof(NEW.run_id)
  AND NOT carlina.has_derivative_preparation_refinement_base_proof(NEW.run_id)
  AND NOT (TG_OP='INSERT' AND carlina.has_library_derivative_preparation_command_action(
    (SELECT library_id FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=NEW.run_id),NEW.run_id,'start')) THEN
  RAISE EXCEPTION 'finite preparation counters require coordinator or start proof' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END; $$;
-- Deferred so Start can publish command/audit after the fixed zero shards.
CREATE CONSTRAINT TRIGGER derivative_preparation_refinement_shards_guard AFTER INSERT OR UPDATE OR DELETE
 ON carlina.library_derivative_preparation_refinement_shards DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_refinement_shard();
CREATE FUNCTION carlina.guard_derivative_preparation_refinement_plan() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' OR (TG_OP='UPDATE' AND (NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.library_id IS DISTINCT FROM OLD.library_id
  OR NEW.plan_version IS DISTINCT FROM OLD.plan_version OR NEW.actor_auth_revision IS DISTINCT FROM OLD.actor_auth_revision
  OR NEW.created_at IS DISTINCT FROM OLD.created_at)) THEN
  RAISE EXCEPTION 'finite preparation captured intent is immutable' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER derivative_preparation_refinement_plans_guard BEFORE UPDATE OR DELETE
 ON carlina.library_derivative_preparation_refinement_plans FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_refinement_plan();
CREATE FUNCTION carlina.validate_derivative_preparation_refinement_plan() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE p record;
BEGIN
 SELECT * INTO p FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=NEW.run_id;
 IF TG_OP='INSERT' THEN
  IF NOT EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs r JOIN carlina.derivative_policies d ON d.policy_id=r.derivative_policy_id
    JOIN carlina.users u ON u.user_id=r.created_by_user_id WHERE r.run_id=p.run_id AND d.version=3
    AND r.freeze_closed_at IS NULL AND r.xmin::text::xid8=pg_current_xact_id() AND u.auth_revision=p.actor_auth_revision)
   OR NOT carlina.has_library_derivative_preparation_command_action(p.library_id,p.run_id,'start') THEN
   RAISE EXCEPTION 'finite preparation requires a new v3 start and exact actor revision' USING ERRCODE='23514';
  END IF;
 ELSIF NOT carlina.has_derivative_preparation_refinement_worker_proof(p.run_id)
  AND NOT carlina.has_derivative_preparation_refinement_base_proof(p.run_id)
  AND NOT carlina.has_library_derivative_preparation_command_action(p.library_id,p.run_id,'cancel')
  AND NOT carlina.has_library_derivative_preparation_command_action(p.library_id,p.run_id,'retry')
  AND NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.job_id=p.current_job_id
    AND j.kind='media.derivative_preparation_refinement' AND j.state IN ('dead','cancelled') AND p.phase IN ('dead','cancelled'))
  -- Reconciliation may only attach a fresh exact job to the unchanged intent;
  -- it cannot edit counters, targets, actor or admission phase.
  AND NOT (NEW.phase=OLD.phase AND NEW.projection_state=OLD.projection_state
    AND NEW.observed_visibility_generation=OLD.observed_visibility_generation AND NEW.cursor_ordinal=OLD.cursor_ordinal
    AND NEW.generation=OLD.generation+1 AND NEW.current_job_id IS NOT NULL
    AND (OLD.current_job_id IS NULL OR EXISTS(SELECT 1 FROM carlina.jobs WHERE job_id=OLD.current_job_id AND state='succeeded'))) THEN
  RAISE EXCEPTION 'finite preparation state requires exact worker, control or recovery proof' USING ERRCODE='23514';
 END IF;
 IF p.current_job_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM carlina.jobs j WHERE j.job_id=p.current_job_id AND j.queue='media'
  AND j.kind='media.derivative_preparation_refinement' AND j.payload=jsonb_build_object('run_id',p.run_id::text,'library_id',p.library_id::text,'generation',p.generation)
  AND j.idempotency_key='media.derivative_preparation_refinement:'||p.run_id::text||':'||p.generation::text) THEN
  RAISE EXCEPTION 'finite preparation current job requires exact generation provenance' USING ERRCODE='23514';
 END IF;
 RETURN NULL;
END; $$;
CREATE CONSTRAINT TRIGGER derivative_preparation_refinement_plans_valid AFTER INSERT OR UPDATE
 ON carlina.library_derivative_preparation_refinement_plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_derivative_preparation_refinement_plan();

CREATE FUNCTION carlina.validate_derivative_preparation_refinement_operation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE w record;
BEGIN
  SELECT * INTO w FROM carlina.library_derivative_preparation_work_items WHERE run_id=NEW.run_id AND ordinal=NEW.ordinal;
  IF NEW.final_operation_id IS NULL OR (TG_OP='UPDATE' AND NEW.final_operation_id IS NOT DISTINCT FROM OLD.final_operation_id) THEN
    RETURN NULL;
  END IF;
  PERFORM 1 FROM carlina.derivative_operations operation
    JOIN carlina.jobs operation_job ON operation_job.job_id=operation.job_id
    WHERE operation.operation_id=NEW.final_operation_id
    FOR UPDATE OF operation,operation_job;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'historical derivative preparation scheduled work requires an existing operation' USING ERRCODE='23514';
  END IF;
  PERFORM 1 FROM carlina.derivatives member
    WHERE member.operation_id=NEW.final_operation_id
    ORDER BY member.ordinal
    FOR SHARE;
  IF NEW.final_operation_id IS NULL OR NOT EXISTS (
    SELECT 1
    FROM carlina.library_derivative_preparation_runs run_row
    JOIN carlina.derivative_operations operation ON operation.operation_id=NEW.final_operation_id
    JOIN carlina.jobs operation_job ON operation_job.job_id=operation.job_id
    JOIN carlina.derivative_policies policy
      ON policy.policy_id=operation.policy_id AND policy.definition_digest=operation.policy_definition_digest
    WHERE run_row.run_id=NEW.run_id AND run_row.library_id=w.library_id
      AND operation.library_id=w.library_id AND operation.asset_id=w.asset_id
      AND operation.revision_id=w.revision_id AND operation.policy_id=run_row.derivative_policy_id
      AND operation.derivative_policy_binding_id=run_row.derivative_policy_binding_id
      AND operation.derivative_policy_binding_generation=run_row.derivative_policy_binding_generation
      AND operation.policy_definition_digest=run_row.derivative_policy_definition_digest
      AND operation.plan_digest=NEW.final_plan_digest AND operation.source_focal_revision=w.focal_revision
      AND operation.source_blob_id=w.source_blob_id AND operation.source_sha256=w.source_sha256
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
        w.width::numeric*w.height::numeric*8,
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
          AND (member.library_id<>w.library_id OR member.asset_id<>w.asset_id OR member.revision_id<>w.revision_id
            OR member.generation<>operation.generation
            OR member.source_focal_revision<>w.focal_revision
            OR member.derivative_policy_binding_id IS DISTINCT FROM run_row.derivative_policy_binding_id
            OR member.derivative_policy_binding_generation IS DISTINCT FROM run_row.derivative_policy_binding_generation
            OR NOT EXISTS (
              SELECT 1 FROM carlina.library_derivative_preparation_refinement_variants planned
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
CREATE CONSTRAINT TRIGGER derivative_preparation_refinement_operation_valid
 AFTER INSERT OR UPDATE OF final_operation_id ON carlina.library_derivative_preparation_refinement_items
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION carlina.validate_derivative_preparation_refinement_operation();

CREATE OR REPLACE FUNCTION carlina.validate_library_derivative_preparation_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>0 OR NEW.current_run_id IS NOT NULL OR NEW.latest_run_id IS NOT NULL THEN RAISE EXCEPTION 'historical derivative preparation state must begin empty at generation zero' USING ERRCODE='23514'; END IF;
    RETURN NULL;
  END IF;
  IF NEW.generation=OLD.generation+1
    AND NEW.latest_run_id IS NOT DISTINCT FROM OLD.latest_run_id
    AND NEW.current_run_id IS NOT DISTINCT FROM OLD.current_run_id
    AND OLD.current_run_id IS NULL
    AND carlina.has_library_derivative_preparation_command_proof(NEW.library_id,NEW.latest_run_id,OLD.generation,NEW.generation)
    AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs r
      JOIN carlina.library_derivative_preparation_refinement_plans p ON p.run_id=r.run_id
      WHERE r.run_id=NEW.latest_run_id AND r.state='completed' AND p.xmin::text::xid8=pg_current_xact_id()
      AND ((p.phase='cancelled' AND carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'cancel'))
        OR (p.phase='preparing' AND carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'retry')))) THEN
    RETURN NULL;
  END IF;
  IF NEW.generation=OLD.generation THEN
    IF NEW.latest_run_id IS DISTINCT FROM OLD.latest_run_id OR (NEW.current_run_id IS DISTINCT FROM OLD.current_run_id AND NOT (OLD.current_run_id IS NOT NULL AND NEW.current_run_id IS NULL AND (EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs rr WHERE rr.run_id=OLD.current_run_id AND (carlina.has_library_derivative_preparation_worker_proof(rr.run_id,rr.coordinator_job_id,rr.coordinator_lease_token) OR carlina.has_library_derivative_preparation_reconciliation_proof(rr.run_id,rr.current_job_id,'cancelled'))) OR carlina.has_library_derivative_preparation_command_action(NEW.library_id,OLD.current_run_id,'cancel')))) THEN RAISE EXCEPTION 'historical derivative preparation worker, reaper, or cancel may only clear its exact current run' USING ERRCODE='23514'; END IF;
    RETURN NULL;
  END IF;
  IF NEW.generation<>OLD.generation+1 OR NOT carlina.has_library_derivative_preparation_command_proof(NEW.library_id,NEW.latest_run_id,OLD.generation,NEW.generation) OR NOT ((OLD.current_run_id IS NULL AND NEW.current_run_id=NEW.latest_run_id AND carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'start') AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs run_row WHERE run_row.run_id=NEW.latest_run_id AND run_row.library_id=NEW.library_id AND run_row.state='queued' AND run_row.xmin::text::xid8=pg_current_xact_id())) OR (carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'cancel') AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs run_row WHERE run_row.run_id=NEW.latest_run_id AND run_row.library_id=NEW.library_id AND run_row.state IN ('cancel_requested','cancelled'))) OR (OLD.current_run_id=NEW.latest_run_id AND NEW.current_run_id=NEW.latest_run_id AND carlina.has_library_derivative_preparation_command_action(NEW.library_id,NEW.latest_run_id,'retry') AND EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_runs run_row WHERE run_row.run_id=NEW.latest_run_id AND run_row.library_id=NEW.library_id AND run_row.state IN ('queued','scheduling') AND run_row.run_revision>1))) THEN RAISE EXCEPTION 'historical derivative preparation state advance has invalid command transition' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END; $$;

-- Retain the existing visibility fence without letting arrivals outside any
-- captured work relation repeatedly restart a frozen cohort. No plan lock is
-- acquired from visibility or native publication transactions.
CREATE OR REPLACE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid; fact jsonb; prior jsonb;
BEGIN
 fact:=CASE WHEN TG_OP='DELETE' THEN to_jsonb(OLD) ELSE to_jsonb(NEW) END;
 prior:=CASE WHEN TG_OP='INSERT' THEN fact ELSE to_jsonb(OLD) END;
 IF TG_TABLE_NAME IN ('assets','source_assets','source_materializations') AND NOT EXISTS(
   SELECT 1 FROM carlina.library_derivative_preparation_work_items w JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id WHERE w.asset_id IN ((fact->>'asset_id')::uuid,(prior->>'asset_id')::uuid)) THEN
  RETURN COALESCE(NEW,OLD);
 END IF;
 IF TG_TABLE_NAME='asset_revisions' AND NOT EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_work_items w JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id WHERE w.revision_id=(fact->>'revision_id')::uuid) THEN RETURN COALESCE(NEW,OLD); END IF;
 IF TG_TABLE_NAME='blobs' AND NOT EXISTS(
   SELECT 1 FROM carlina.library_derivative_preparation_work_items w JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id WHERE w.source_blob_id=(fact->>'blob_id')::uuid
   UNION ALL
   SELECT 1 FROM carlina.derivatives d JOIN carlina.library_derivative_preparation_work_items w
    ON w.revision_id=d.revision_id AND w.focal_revision=d.source_focal_revision
    JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id
    JOIN carlina.library_derivative_preparation_runs r ON r.run_id=w.run_id AND r.derivative_policy_binding_id=d.derivative_policy_binding_id
      AND r.derivative_policy_binding_generation=d.derivative_policy_binding_generation
   WHERE d.blob_id=(fact->>'blob_id')::uuid AND (
    EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_work_item_variants v WHERE v.run_id=w.run_id AND v.work_ordinal=w.ordinal AND v.variant_id=d.variant_id)
    OR EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_refinement_variants v WHERE v.run_id=w.run_id AND v.work_ordinal=w.ordinal AND v.variant_id=d.variant_id))) THEN
  RETURN COALESCE(NEW,OLD);
 END IF;
 FOR affected_library IN SELECT DISTINCT value::uuid FROM jsonb_array_elements_text(
  CASE WHEN TG_OP='INSERT' THEN jsonb_build_array((to_jsonb(NEW)->>'library_id'))
   WHEN TG_OP='DELETE' THEN jsonb_build_array((to_jsonb(OLD)->>'library_id'))
   ELSE jsonb_build_array((to_jsonb(OLD)->>'library_id'),(to_jsonb(NEW)->>'library_id')) END)
 LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
 RETURN COALESCE(NEW,OLD);
END; $$;
CREATE OR REPLACE FUNCTION carlina.bump_library_derivative_preparation_execution_selection_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid; fact jsonb;
BEGIN
 FOR fact IN SELECT value FROM jsonb_array_elements(CASE WHEN TG_OP='INSERT' THEN jsonb_build_array(to_jsonb(NEW)) WHEN TG_OP='DELETE' THEN jsonb_build_array(to_jsonb(OLD)) ELSE jsonb_build_array(to_jsonb(OLD),to_jsonb(NEW)) END)
 LOOP
  IF EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.library_derivative_preparation_work_items w ON w.asset_id=sa.asset_id JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id
    WHERE sa.source_object_id=(fact->>'source_object_id')::uuid) THEN
   SELECT library_id INTO affected_library FROM carlina.source_bindings WHERE source_binding_id=(fact->>'source_binding_id')::uuid;
   PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
  END IF;
 END LOOP;
 RETURN COALESCE(NEW,OLD);
END; $$;
CREATE OR REPLACE FUNCTION carlina.source_objects_derivative_preparation_execution_dirty() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid;
BEGIN
 IF TG_OP='INSERT' THEN
  FOR affected_library IN SELECT DISTINCT n.library_id FROM derivative_objects_new n
   JOIN carlina.source_assets sa ON sa.source_object_id=n.source_object_id
   JOIN carlina.library_derivative_preparation_work_items w ON w.asset_id=sa.asset_id JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id ORDER BY n.library_id
  LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
 ELSIF TG_OP='DELETE' THEN
  -- Cascaded source identity deletion is independently fenced by source_assets.
  FOR affected_library IN SELECT DISTINCT o.library_id FROM derivative_objects_old o
   JOIN carlina.source_assets sa ON sa.source_object_id=o.source_object_id
   JOIN carlina.library_derivative_preparation_work_items w ON w.asset_id=sa.asset_id JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id ORDER BY o.library_id
  LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
 ELSE
  FOR affected_library IN WITH changed AS (
   SELECT o.library_id AS old_library,n.library_id AS new_library
   FROM derivative_objects_old o FULL JOIN derivative_objects_new n USING(source_object_id)
   WHERE ROW(o.library_id,o.state,o.mutation_state,o.is_collection,o.etag,o.content_length,o.media_type,o.name,o.modified_at)
    IS DISTINCT FROM ROW(n.library_id,n.state,n.mutation_state,n.is_collection,n.etag,n.content_length,n.media_type,n.name,n.modified_at)
    AND EXISTS(SELECT 1 FROM carlina.source_assets sa JOIN carlina.library_derivative_preparation_work_items w ON w.asset_id=sa.asset_id JOIN carlina.library_derivative_preparation_states latest ON latest.latest_run_id=w.run_id
     WHERE sa.source_object_id IN (o.source_object_id,n.source_object_id))
  ), libraries AS (SELECT old_library id FROM changed UNION SELECT new_library FROM changed)
  SELECT id FROM libraries WHERE id IS NOT NULL ORDER BY id
  LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
 END IF;
 RETURN NULL;
END; $$;

-- A plan1 actor's durable authorization revision is part of current intent.
-- Retain all previous source-owner invalidations and add these intent scopes.
CREATE OR REPLACE FUNCTION carlina.bump_library_derivative_preparation_execution_user_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid; affected_user uuid;
BEGIN
 affected_user:=CASE WHEN TG_OP='DELETE' THEN OLD.user_id ELSE NEW.user_id END;
 FOR affected_library IN
  SELECT DISTINCT g.library_id FROM carlina.connector_accounts a JOIN carlina.source_grants g ON g.connector_account_id=a.connector_account_id WHERE a.user_id=affected_user
  UNION SELECT DISTINCT b.library_id FROM carlina.source_bindings b WHERE b.created_by=affected_user
  UNION SELECT DISTINCT p.library_id FROM carlina.library_derivative_preparation_refinement_plans p JOIN carlina.library_derivative_preparation_runs r ON r.run_id=p.run_id WHERE r.created_by_user_id=affected_user
 LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
 RETURN COALESCE(NEW,OLD);
END; $$;
DROP TRIGGER users_derivative_preparation_execution_visibility_epoch ON carlina.users;
CREATE TRIGGER users_derivative_preparation_execution_visibility_epoch AFTER UPDATE OF state,auth_revision ON carlina.users
 FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.auth_revision IS DISTINCT FROM NEW.auth_revision)
 EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_user_epoch();

CREATE FUNCTION carlina.guard_derivative_preparation_refinement_job_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.queue='media' AND OLD.kind='media.derivative_preparation_refinement'
  AND (NEW.queue IS DISTINCT FROM OLD.queue OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.payload IS DISTINCT FROM OLD.payload OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key) THEN
  RAISE EXCEPTION 'finite preparation coordinator identity is immutable' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER derivative_preparation_refinement_job_identity_guard BEFORE UPDATE OF queue,kind,payload,idempotency_key ON carlina.jobs
 FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_refinement_job_identity();

-- All-initial-ready plans have no schema57 execution row. Runtime changes
-- must still invalidate their final-only readiness immediately.
CREATE OR REPLACE FUNCTION carlina.bump_all_library_derivative_preparation_execution_runtime_epochs() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid;
BEGIN
 FOR affected_library IN
  SELECT DISTINCT execution.library_id FROM carlina.library_derivative_preparation_execution_states execution
  UNION SELECT p.library_id FROM carlina.library_derivative_preparation_refinement_plans p
   JOIN carlina.library_derivative_preparation_states h ON h.latest_run_id=p.run_id
 LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
 RETURN NEW;
END; $$;
