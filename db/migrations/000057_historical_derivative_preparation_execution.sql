-- Schema 57 records the exact automatic derivative operation caused by a
-- schema-56 preparation work item.  It is private provenance: browser status
-- receives only aggregate execution activity.
ALTER TABLE carlina.library_derivative_preparation_work_items
  ADD COLUMN operation_id uuid,
  ADD CONSTRAINT library_derivative_preparation_work_operation_fk
    FOREIGN KEY(operation_id) REFERENCES carlina.derivative_operations(operation_id)
    ON DELETE RESTRICT,
  ADD CONSTRAINT library_derivative_preparation_work_operation_shape CHECK (
    (classification IS NULL AND operation_id IS NULL)
    OR (classification='scheduled' AND operation_id IS NOT NULL)
    OR (classification IN ('already_ready','stale','ineligible') AND operation_id IS NULL)
  );

CREATE UNIQUE INDEX library_derivative_preparation_work_activity
  ON carlina.library_derivative_preparation_work_items(run_id,operation_id)
  WHERE classification='scheduled';
CREATE INDEX library_derivative_preparation_work_operation_reverse
  ON carlina.library_derivative_preparation_work_items(operation_id,run_id)
  WHERE classification='scheduled';
-- The execution aggregate streams exact linked member publication state by
-- operation identity.  blob_id is included so its count can remain index-only
-- rather than materializing a large joined member set under Status.
CREATE INDEX derivatives_operation_execution_activity
  ON carlina.derivatives(operation_id) INCLUDE (blob_id);

-- Replaces schema 56's pre-operation immutable witness guard.  A work item
-- may make exactly one transition from unclassified/no-link to one terminal
-- classification.  Only scheduled work carries an immutable operation link.
CREATE OR REPLACE FUNCTION carlina.guard_library_derivative_preparation_work_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.run_id IS DISTINCT FROM OLD.run_id OR NEW.ordinal IS DISTINCT FROM OLD.ordinal
    OR NEW.library_id IS DISTINCT FROM OLD.library_id OR NEW.asset_id IS DISTINCT FROM OLD.asset_id
    OR NEW.revision_id IS DISTINCT FROM OLD.revision_id OR NEW.source_blob_id IS DISTINCT FROM OLD.source_blob_id
    OR NEW.source_store_id IS DISTINCT FROM OLD.source_store_id OR NEW.source_sha256 IS DISTINCT FROM OLD.source_sha256
    OR NEW.source_attachment_generation IS DISTINCT FROM OLD.source_attachment_generation
    OR NEW.source_binding_id IS DISTINCT FROM OLD.source_binding_id
    OR NEW.source_binding_authority_revision IS DISTINCT FROM OLD.source_binding_authority_revision
    OR NEW.source_selection_generation IS DISTINCT FROM OLD.source_selection_generation
    OR NEW.source_selection_digest IS DISTINCT FROM OLD.source_selection_digest
    OR NEW.source_byte_length IS DISTINCT FROM OLD.source_byte_length OR NEW.source_width IS DISTINCT FROM OLD.source_width
    OR NEW.source_height IS DISTINCT FROM OLD.source_height OR NEW.width IS DISTINCT FROM OLD.width
    OR NEW.height IS DISTINCT FROM OLD.height OR NEW.orientation IS DISTINCT FROM OLD.orientation
    OR NEW.focal_revision IS DISTINCT FROM OLD.focal_revision OR NEW.plan_digest IS DISTINCT FROM OLD.plan_digest
    OR NEW.created_at IS DISTINCT FROM OLD.created_at OR OLD.classification IS NOT NULL
    OR OLD.operation_id IS NOT NULL OR NEW.classification IS NULL
  THEN RAISE EXCEPTION 'historical derivative preparation work witness is immutable' USING ERRCODE='55000'; END IF;
  RETURN NEW;
END; $$;

-- A scheduled link must be the operation selected by the exact frozen scope,
-- witnesses and ordered variant plan.  The coordinator-lease guard from
-- schema 56 still fences the transition itself; this deferred proof seals the
-- causal object against direct SQL substitution.
CREATE FUNCTION carlina.validate_library_derivative_preparation_work_operation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.classification IS DISTINCT FROM 'scheduled' THEN
    RETURN NULL;
  END IF;
  -- Hold the parent operation/job, then its ordered members, through commit.
  -- This is the scheduler's canonical parent-before-members lock order and
  -- prevents a reusable operation from being rewritten between selection and
  -- deferred link publication.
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
    JOIN carlina.derivative_policy_v2_definitions definition
      ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest
    WHERE run_row.run_id=NEW.run_id AND run_row.library_id=NEW.library_id
      AND operation.library_id=NEW.library_id AND operation.asset_id=NEW.asset_id
      AND operation.revision_id=NEW.revision_id AND operation.policy_id=run_row.derivative_policy_id
      AND operation.derivative_policy_binding_id=run_row.derivative_policy_binding_id
      AND operation.derivative_policy_binding_generation=run_row.derivative_policy_binding_generation
      AND operation.policy_definition_digest=run_row.derivative_policy_definition_digest
      AND operation.plan_digest=NEW.plan_digest AND operation.source_focal_revision=NEW.focal_revision
      AND operation.source_blob_id=NEW.source_blob_id AND operation.source_sha256=NEW.source_sha256
      -- This closes the operation to the only production generator contract.
      -- The memory witness uses the exact corrected dimensions frozen in this
      -- work item: 512 MiB fixed overhead plus min(pixels*8, 2 GiB), rounded
      -- up to MiB exactly as derivativeOperationMemoryEstimate does.
      AND policy.version=2 AND operation.render_contract='libvips-v1'
      AND definition.definition ->> 'render_contract'=operation.render_contract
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

CREATE CONSTRAINT TRIGGER library_derivative_preparation_work_operation_valid
  AFTER INSERT OR UPDATE OF classification,operation_id
  ON carlina.library_derivative_preparation_work_items
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
  EXECUTE FUNCTION carlina.validate_library_derivative_preparation_work_operation();

-- Publication may fill an artifact, but it must never rewrite the exact
-- member subset that a scheduled work link attests.  Operation-backed members
-- are admitted only with their newly created parent in one transaction.  That
-- is the scheduler's actual publication shape and rules out late/member-vs-link
-- races even before a work link exists; exact attempts remain operation-less.
CREATE FUNCTION carlina.guard_derivative_preparation_operation_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'automatic derivative operation is immutable' USING ERRCODE='55000';
END; $$;
CREATE TRIGGER derivative_preparation_operation_immutable_guard
  BEFORE UPDATE OR DELETE ON carlina.derivative_operations
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_derivative_preparation_operation_immutable();

CREATE FUNCTION carlina.guard_linked_derivative_preparation_operation_member() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE operation_identity uuid; prior_operation_identity uuid; linked boolean;
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.operation_id IS NOT NULL THEN
      -- Lock the newly inserted parent through commit.  The same-transaction
      -- witness is stronger than a lockless scheduled-link EXISTS: an old
      -- reusable operation can never gain a member after its own creation.
      PERFORM 1 FROM carlina.derivative_operations operation
        WHERE operation.operation_id=NEW.operation_id
          AND operation.xmin::text::xid8=pg_current_xact_id()
        FOR KEY SHARE;
      IF NOT FOUND THEN
        RAISE EXCEPTION 'operation-backed derivative members require a newly inserted parent operation' USING ERRCODE='55000';
      END IF;
    END IF;
    RETURN NEW;
  ELSIF TG_OP='DELETE' THEN
    operation_identity:=OLD.operation_id;
  ELSE
    operation_identity:=NEW.operation_id;
    prior_operation_identity:=OLD.operation_id;
  END IF;
  SELECT EXISTS (
    SELECT 1 FROM carlina.library_derivative_preparation_work_items work
    WHERE (work.operation_id=operation_identity OR work.operation_id=prior_operation_identity)
      AND work.classification='scheduled'
  ) INTO linked;
  IF NOT linked THEN
    RETURN CASE WHEN TG_OP='DELETE' THEN OLD ELSE NEW END;
  END IF;
  IF TG_OP='DELETE' OR NEW.revision_id IS DISTINCT FROM OLD.revision_id
    OR NEW.asset_id IS DISTINCT FROM OLD.asset_id OR NEW.library_id IS DISTINCT FROM OLD.library_id
    OR NEW.variant_id IS DISTINCT FROM OLD.variant_id OR NEW.generation IS DISTINCT FROM OLD.generation
    OR NEW.source_focal_revision IS DISTINCT FROM OLD.source_focal_revision
    OR NEW.job_id IS DISTINCT FROM OLD.job_id OR NEW.operation_id IS DISTINCT FROM OLD.operation_id
    OR NEW.ordinal IS DISTINCT FROM OLD.ordinal OR NEW.service_level IS DISTINCT FROM OLD.service_level
    OR NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id
    OR NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation
  THEN RAISE EXCEPTION 'linked historical derivative preparation operation member identity is immutable' USING ERRCODE='55000'; END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER linked_derivative_preparation_operation_member_guard
  BEFORE INSERT OR UPDATE OR DELETE ON carlina.derivatives
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_linked_derivative_preparation_operation_member();

CREATE FUNCTION carlina.guard_linked_derivative_preparation_operation_job_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM carlina.derivative_operations operation
    JOIN carlina.library_derivative_preparation_work_items work ON work.operation_id=operation.operation_id
      AND work.classification='scheduled'
    WHERE operation.job_id=OLD.job_id
  ) AND (NEW.queue IS DISTINCT FROM OLD.queue OR NEW.kind IS DISTINCT FROM OLD.kind
    OR NEW.payload IS DISTINCT FROM OLD.payload OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key)
  THEN RAISE EXCEPTION 'linked historical derivative preparation operation job identity is immutable' USING ERRCODE='55000'; END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER linked_derivative_preparation_operation_job_identity_guard
  BEFORE UPDATE OF queue,kind,payload,idempotency_key ON carlina.jobs
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_linked_derivative_preparation_operation_job_identity();

COMMENT ON COLUMN carlina.library_derivative_preparation_work_items.operation_id IS
  'Private exact derivative operation causally issued for scheduled historical preparation work; never expose outside aggregate activity counts.';
INSERT INTO carlina.domain_recovered_job_kinds(queue,kind)
  VALUES('media','media.derivative_preparation_execution_projection') ON CONFLICT DO NOTHING;

-- Status never scans a historical workset.  Execution activity is a private,
-- sharded projection rebuilt by a bounded media continuation whenever a
-- library visibility epoch advances.
CREATE TABLE carlina.library_derivative_preparation_execution_visibility_epochs (
  library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
  generation bigint NOT NULL DEFAULT 0 CHECK(generation>=0),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE carlina.library_derivative_preparation_execution_states (
  run_id uuid PRIMARY KEY REFERENCES carlina.library_derivative_preparation_runs(run_id) ON DELETE RESTRICT,
  library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
  observed_visibility_generation bigint NOT NULL DEFAULT 0 CHECK(observed_visibility_generation>=0),
  state text NOT NULL DEFAULT 'refreshing' CHECK(state IN ('refreshing','clean')),
  cursor_ordinal bigint NOT NULL DEFAULT -1 CHECK(cursor_ordinal>=-1),
  projection_job_id uuid UNIQUE REFERENCES carlina.jobs(job_id) ON DELETE RESTRICT,
	projection_lease_token uuid,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  CHECK((state='clean' AND projection_job_id IS NULL AND projection_lease_token IS NULL) OR state='refreshing')
);
CREATE TABLE carlina.library_derivative_preparation_execution_shards (
  run_id uuid NOT NULL REFERENCES carlina.library_derivative_preparation_runs(run_id) ON DELETE RESTRICT,
  shard smallint NOT NULL CHECK(shard BETWEEN 0 AND 63),
  queued_count bigint NOT NULL DEFAULT 0 CHECK(queued_count>=0),
  running_count bigint NOT NULL DEFAULT 0 CHECK(running_count>=0),
  partial_count bigint NOT NULL DEFAULT 0 CHECK(partial_count>=0),
  completed_count bigint NOT NULL DEFAULT 0 CHECK(completed_count>=0),
  failed_count bigint NOT NULL DEFAULT 0 CHECK(failed_count>=0),
  superseded_count bigint NOT NULL DEFAULT 0 CHECK(superseded_count>=0),
  PRIMARY KEY(run_id,shard)
);
CREATE TABLE carlina.library_derivative_preparation_execution_items (
  run_id uuid NOT NULL,
  ordinal bigint NOT NULL,
  library_id uuid NOT NULL REFERENCES carlina.libraries(library_id) ON DELETE RESTRICT,
  operation_id uuid NOT NULL REFERENCES carlina.derivative_operations(operation_id) ON DELETE RESTRICT,
  bucket text NOT NULL CHECK(bucket IN ('queued','running','partial','completed','failed','superseded')),
  visibility_generation bigint NOT NULL CHECK(visibility_generation>=0),
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(run_id,ordinal),
  UNIQUE(run_id,operation_id),
  FOREIGN KEY(run_id,ordinal) REFERENCES carlina.library_derivative_preparation_work_items(run_id,ordinal) ON DELETE RESTRICT
);
CREATE INDEX library_derivative_preparation_execution_items_operation
  ON carlina.library_derivative_preparation_execution_items(operation_id,run_id);
ALTER TABLE carlina.library_derivative_preparation_runs
  ADD CONSTRAINT library_derivative_preparation_runs_run_library_unique UNIQUE(run_id,library_id);
ALTER TABLE carlina.library_derivative_preparation_work_items
  ADD CONSTRAINT library_derivative_preparation_work_run_ordinal_library_unique UNIQUE(run_id,ordinal,library_id);
ALTER TABLE carlina.library_derivative_preparation_execution_states
  ADD CONSTRAINT library_derivative_preparation_execution_states_run_library_fk
  FOREIGN KEY(run_id,library_id) REFERENCES carlina.library_derivative_preparation_runs(run_id,library_id) ON DELETE RESTRICT;
ALTER TABLE carlina.library_derivative_preparation_execution_items
  ADD CONSTRAINT library_derivative_preparation_execution_items_work_library_fk
  FOREIGN KEY(run_id,ordinal,library_id) REFERENCES carlina.library_derivative_preparation_work_items(run_id,ordinal,library_id) ON DELETE RESTRICT;

CREATE FUNCTION carlina.publish_library_derivative_preparation_execution_item() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE epoch_generation bigint; item_bucket text; item_shard smallint;
BEGIN
  IF NEW.classification<>'scheduled' OR NEW.operation_id IS NULL THEN RETURN NEW; END IF;
  INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id)
    VALUES(NEW.library_id) ON CONFLICT DO NOTHING;
  SELECT generation INTO epoch_generation FROM carlina.library_derivative_preparation_execution_visibility_epochs
    WHERE library_id=NEW.library_id FOR SHARE;
  INSERT INTO carlina.library_derivative_preparation_execution_states(run_id,library_id,observed_visibility_generation,state)
    VALUES(NEW.run_id,NEW.library_id,epoch_generation,'clean') ON CONFLICT DO NOTHING;
  INSERT INTO carlina.library_derivative_preparation_execution_shards(run_id,shard)
    SELECT NEW.run_id,series::smallint FROM generate_series(0,63) series ON CONFLICT DO NOTHING;
  SELECT CASE job.state WHEN 'succeeded' THEN 'completed' WHEN 'running' THEN 'running' ELSE 'queued' END
    INTO item_bucket FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id
    WHERE operation.operation_id=NEW.operation_id;
  item_shard:=mod(abs(hashtextextended(NEW.operation_id::text,0)),64)::smallint;
  INSERT INTO carlina.library_derivative_preparation_execution_items(run_id,ordinal,library_id,operation_id,bucket,visibility_generation)
    VALUES(NEW.run_id,NEW.ordinal,NEW.library_id,NEW.operation_id,item_bucket,epoch_generation);
  EXECUTE format('UPDATE carlina.library_derivative_preparation_execution_shards SET %I=%I+1 WHERE run_id=$1 AND shard=$2',item_bucket||'_count',item_bucket||'_count') USING NEW.run_id,item_shard;
  RETURN NEW;
END; $$;
CREATE TRIGGER library_derivative_preparation_execution_item_publish
  AFTER INSERT OR UPDATE OF classification,operation_id ON carlina.library_derivative_preparation_work_items
  FOR EACH ROW EXECUTE FUNCTION carlina.publish_library_derivative_preparation_execution_item();

CREATE FUNCTION carlina.refresh_library_derivative_preparation_execution_operation(candidate_operation uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE item record; next_bucket text; old_bucket text; member_count bigint; published_count bigint; target_count smallint; job_state text; item_shard smallint;
BEGIN
  SELECT operation.target_count,job.state INTO target_count,job_state FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.operation_id=candidate_operation;
  IF NOT FOUND THEN RETURN; END IF;
  SELECT count(*),count(*) FILTER(WHERE blob_id IS NOT NULL) INTO member_count,published_count FROM (SELECT blob_id FROM carlina.derivatives WHERE operation_id=candidate_operation LIMIT 22) member;
  IF member_count<>target_count OR published_count>target_count THEN RAISE EXCEPTION 'execution operation membership is malformed' USING ERRCODE='23514'; END IF;
  next_bucket:=CASE WHEN job_state IN ('queued','waiting') AND published_count=0 THEN 'queued' WHEN job_state='running' AND published_count=0 THEN 'running' WHEN job_state IN ('queued','waiting','running') AND published_count>0 THEN 'partial' WHEN job_state='succeeded' AND published_count=target_count THEN 'completed' WHEN job_state IN ('dead','cancelled') THEN 'failed' ELSE NULL END;
  IF next_bucket IS NULL THEN RAISE EXCEPTION 'execution operation state is malformed' USING ERRCODE='23514'; END IF;
  FOR item IN SELECT execution.run_id,execution.ordinal,execution.bucket FROM carlina.library_derivative_preparation_execution_items execution JOIN carlina.library_derivative_preparation_states state ON state.latest_run_id=execution.run_id WHERE execution.operation_id=candidate_operation LOOP
    old_bucket:=item.bucket; IF old_bucket=next_bucket THEN CONTINUE; END IF;
    item_shard:=mod(abs(hashtextextended(candidate_operation::text,0)),64)::smallint;
    UPDATE carlina.library_derivative_preparation_execution_items SET bucket=next_bucket,updated_at=clock_timestamp() WHERE run_id=item.run_id AND ordinal=item.ordinal;
    EXECUTE format('UPDATE carlina.library_derivative_preparation_execution_shards SET %I=%I-1,%I=%I+1 WHERE run_id=$1 AND shard=$2',old_bucket||'_count',old_bucket||'_count',next_bucket||'_count',next_bucket||'_count') USING item.run_id,item_shard;
  END LOOP;
END; $$;
CREATE FUNCTION carlina.refresh_library_derivative_preparation_execution_job() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE operation_id uuid;
BEGIN
  SELECT operation.operation_id INTO operation_id FROM carlina.derivative_operations operation WHERE operation.job_id=NEW.job_id;
  IF operation_id IS NOT NULL THEN PERFORM carlina.refresh_library_derivative_preparation_execution_operation(operation_id); END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER library_derivative_preparation_execution_job_refresh AFTER UPDATE OF state ON carlina.jobs FOR EACH ROW EXECUTE FUNCTION carlina.refresh_library_derivative_preparation_execution_job();
CREATE FUNCTION carlina.refresh_library_derivative_preparation_execution_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.operation_id IS NOT NULL THEN PERFORM carlina.refresh_library_derivative_preparation_execution_operation(NEW.operation_id); END IF;
  RETURN NEW;
END; $$;
CREATE TRIGGER library_derivative_preparation_execution_member_refresh AFTER UPDATE OF blob_id ON carlina.derivatives FOR EACH ROW EXECUTE FUNCTION carlina.refresh_library_derivative_preparation_execution_member();

CREATE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid;
BEGIN
  IF TG_OP='DELETE' THEN affected_library:=OLD.library_id; ELSE affected_library:=NEW.library_id; END IF;
  IF affected_library IS NULL THEN RETURN COALESCE(NEW,OLD); END IF;
  INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id)
    VALUES(affected_library) ON CONFLICT(library_id) DO UPDATE SET generation=carlina.library_derivative_preparation_execution_visibility_epochs.generation+1,updated_at=clock_timestamp();
  UPDATE carlina.library_derivative_preparation_execution_states projection SET state='refreshing',updated_at=clock_timestamp()
    FROM carlina.library_derivative_preparation_states state
    WHERE state.latest_run_id=projection.run_id AND projection.library_id=affected_library;
  RETURN COALESCE(NEW,OLD);
END; $$;
CREATE TRIGGER assets_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,current_revision_id,focal_revision,source_attachment_generation ON carlina.assets
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.current_revision_id IS DISTINCT FROM NEW.current_revision_id OR OLD.focal_revision IS DISTINCT FROM NEW.focal_revision OR OLD.source_attachment_generation IS DISTINCT FROM NEW.source_attachment_generation)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER revisions_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,blob_id,sha256 ON carlina.asset_revisions
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.blob_id IS DISTINCT FROM NEW.blob_id OR OLD.sha256 IS DISTINCT FROM NEW.sha256)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER blobs_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state ON carlina.blobs
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_bindings_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,runtime_available,authority_revision,selection_generation,active_policy_id ON carlina.source_bindings
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.runtime_available IS DISTINCT FROM NEW.runtime_available OR OLD.authority_revision IS DISTINCT FROM NEW.authority_revision OR OLD.selection_generation IS DISTINCT FROM NEW.selection_generation OR OLD.active_policy_id IS DISTINCT FROM NEW.active_policy_id)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_assets_derivative_preparation_execution_visibility_epoch
  AFTER INSERT OR UPDATE OR DELETE ON carlina.source_assets
  FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_objects_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,mutation_state,is_collection,etag,content_length,media_type,name,modified_at ON carlina.source_objects
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.mutation_state IS DISTINCT FROM NEW.mutation_state OR OLD.is_collection IS DISTINCT FROM NEW.is_collection OR OLD.etag IS DISTINCT FROM NEW.etag OR OLD.content_length IS DISTINCT FROM NEW.content_length OR OLD.media_type IS DISTINCT FROM NEW.media_type OR OLD.name IS DISTINCT FROM NEW.name OR OLD.modified_at IS DISTINCT FROM NEW.modified_at)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_materializations_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,revision_id,source_etag,source_byte_length,source_media_type,source_binding_id,source_object_id,asset_id,library_id ON carlina.source_materializations
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.revision_id IS DISTINCT FROM NEW.revision_id OR OLD.source_etag IS DISTINCT FROM NEW.source_etag OR OLD.source_byte_length IS DISTINCT FROM NEW.source_byte_length OR OLD.source_media_type IS DISTINCT FROM NEW.source_media_type OR OLD.source_binding_id IS DISTINCT FROM NEW.source_binding_id OR OLD.source_object_id IS DISTINCT FROM NEW.source_object_id OR OLD.asset_id IS DISTINCT FROM NEW.asset_id OR OLD.library_id IS DISTINCT FROM NEW.library_id)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_grants_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,grant_revision,connector_account_id,library_id,source_grant_id ON carlina.source_grants
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.grant_revision IS DISTINCT FROM NEW.grant_revision OR OLD.connector_account_id IS DISTINCT FROM NEW.connector_account_id OR OLD.library_id IS DISTINCT FROM NEW.library_id OR OLD.source_grant_id IS DISTINCT FROM NEW.source_grant_id)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_grants_dprep_exec_id
  AFTER INSERT OR DELETE ON carlina.source_grants FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_objects_dprep_exec_id
  AFTER INSERT OR DELETE ON carlina.source_objects FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER source_materializations_dprep_exec_id
  AFTER INSERT OR DELETE ON carlina.source_materializations FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER blobs_dprep_exec_purpose
  AFTER UPDATE OF purpose ON carlina.blobs FOR EACH ROW WHEN (OLD.purpose IS DISTINCT FROM NEW.purpose)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();

-- A source visibility change never makes the last aggregate a promise.  It
-- advances a private library epoch, publishes a single durable media
-- continuation for that epoch, and makes Status return refreshing until that
-- continuation has rechecked the frozen work set.  The idempotency key is
-- deliberately epoch-scoped: a later change cannot be coalesced into a job
-- which observed an older authority snapshot.
CREATE FUNCTION carlina.queue_library_derivative_preparation_execution_projection(affected_library uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE generation_value bigint; latest_run uuid; queued_job uuid;
BEGIN
  IF affected_library IS NULL THEN RETURN; END IF;
  -- Row-level source/catalog triggers may touch a 140k library in one
  -- transaction.  This transaction-local, ON COMMIT DELETE ROWS ledger makes
  -- the first affected row publish the epoch/job and coalesces all later rows
  -- without retaining application data or depending on a caller GUC.
  IF to_regclass('pg_temp.derivative_preparation_execution_dirty_libraries') IS NULL THEN
    CREATE TEMP TABLE derivative_preparation_execution_dirty_libraries(
      library_id uuid PRIMARY KEY
    ) ON COMMIT DELETE ROWS;
  END IF;
  INSERT INTO derivative_preparation_execution_dirty_libraries(library_id)
    VALUES(affected_library) ON CONFLICT DO NOTHING;
  IF NOT FOUND THEN RETURN; END IF;
  INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id)
    VALUES(affected_library) ON CONFLICT(library_id) DO UPDATE
    SET generation=carlina.library_derivative_preparation_execution_visibility_epochs.generation+1,
        updated_at=clock_timestamp()
    RETURNING generation INTO generation_value;
  SELECT state.latest_run_id INTO latest_run
  FROM carlina.library_derivative_preparation_states state
  JOIN carlina.library_derivative_preparation_execution_states execution ON execution.run_id=state.latest_run_id
  WHERE state.library_id=affected_library FOR UPDATE OF execution;
  IF latest_run IS NULL THEN RETURN; END IF;
  INSERT INTO carlina.jobs(queue,kind,payload,priority,max_attempts,idempotency_key)
    VALUES('media','media.derivative_preparation_execution_projection',
      jsonb_build_object('library_id',affected_library::text,'run_id',latest_run::text,'epoch',generation_value),
      -20,5,'media.derivative_preparation_execution_projection:'||latest_run::text||':'||generation_value::text||':0')
    ON CONFLICT(idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING
    RETURNING job_id INTO queued_job;
  IF queued_job IS NULL THEN
    SELECT job_id INTO queued_job FROM carlina.jobs
    WHERE idempotency_key='media.derivative_preparation_execution_projection:'||latest_run::text||':'||generation_value::text||':0';
  END IF;
  UPDATE carlina.library_derivative_preparation_execution_states
  SET state='refreshing',cursor_ordinal=-1,projection_job_id=queued_job,projection_lease_token=NULL,updated_at=clock_timestamp()
  WHERE run_id=latest_run AND library_id=affected_library;
END; $$;

CREATE OR REPLACE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid;
BEGIN
  FOR affected_library IN SELECT DISTINCT value::uuid FROM jsonb_array_elements_text(
    CASE WHEN TG_OP='INSERT' THEN jsonb_build_array((to_jsonb(NEW)->>'library_id'))
      WHEN TG_OP='DELETE' THEN jsonb_build_array((to_jsonb(OLD)->>'library_id'))
      ELSE jsonb_build_array((to_jsonb(OLD)->>'library_id'),(to_jsonb(NEW)->>'library_id')) END
  ) LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
  RETURN COALESCE(NEW,OLD);
END; $$;

-- These paths are all read by CurrentAssetSourceVisibilitySQL but do not
-- necessarily advance a source-binding authority revision.  Keep the update
-- columns narrow: scans and credential use update ordinary observations and
-- last_used_at frequently, neither of which should permanently dirty status.
CREATE FUNCTION carlina.bump_library_derivative_preparation_execution_connector_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE account uuid; affected_library uuid;
BEGIN
  FOR account IN SELECT DISTINCT value::uuid FROM jsonb_array_elements_text(CASE WHEN TG_OP='INSERT' THEN jsonb_build_array((to_jsonb(NEW)->>'connector_account_id')) WHEN TG_OP='DELETE' THEN jsonb_build_array((to_jsonb(OLD)->>'connector_account_id')) ELSE jsonb_build_array((to_jsonb(OLD)->>'connector_account_id'),(to_jsonb(NEW)->>'connector_account_id')) END) LOOP
    FOR affected_library IN SELECT DISTINCT source_grant.library_id FROM carlina.source_grants source_grant WHERE source_grant.connector_account_id=account LOOP
      PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
    END LOOP;
  END LOOP;
  RETURN COALESCE(NEW,OLD);
END; $$;
CREATE TRIGGER connector_accounts_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,user_id ON carlina.connector_accounts
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.user_id IS DISTINCT FROM NEW.user_id)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_connector_epoch();
CREATE TRIGGER connector_credentials_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,secret_kind,connector_account_id ON carlina.connector_credentials
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.secret_kind IS DISTINCT FROM NEW.secret_kind OR OLD.connector_account_id IS DISTINCT FROM NEW.connector_account_id)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_connector_epoch();
CREATE TRIGGER connector_credentials_dprep_exec_id
  AFTER INSERT OR DELETE ON carlina.connector_credentials FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_connector_epoch();

CREATE FUNCTION carlina.bump_library_derivative_preparation_execution_user_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid; affected_user uuid;
BEGIN
  affected_user:=CASE WHEN TG_OP='DELETE' THEN OLD.user_id ELSE NEW.user_id END;
  FOR affected_library IN
    SELECT DISTINCT source_grant.library_id FROM carlina.connector_accounts account JOIN carlina.source_grants source_grant ON source_grant.connector_account_id=account.connector_account_id WHERE account.user_id=affected_user
    UNION
    SELECT DISTINCT binding.library_id FROM carlina.source_bindings binding WHERE binding.created_by=affected_user
  LOOP PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library); END LOOP;
  RETURN COALESCE(NEW,OLD);
END; $$;
CREATE TRIGGER users_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state ON carlina.users FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_user_epoch();
CREATE TRIGGER library_memberships_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF state,role,user_id,library_id ON carlina.library_memberships
  FOR EACH ROW WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.role IS DISTINCT FROM NEW.role OR OLD.user_id IS DISTINCT FROM NEW.user_id OR OLD.library_id IS DISTINCT FROM NEW.library_id)
  EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE TRIGGER library_memberships_dprep_exec_id
  AFTER INSERT OR DELETE ON carlina.library_memberships FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();

CREATE FUNCTION carlina.bump_library_derivative_preparation_execution_selection_epoch() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid; binding uuid;
BEGIN
  FOR binding IN SELECT DISTINCT value::uuid FROM jsonb_array_elements_text(CASE WHEN TG_OP='INSERT' THEN jsonb_build_array(NEW.source_binding_id::text) WHEN TG_OP='DELETE' THEN jsonb_build_array(OLD.source_binding_id::text) ELSE jsonb_build_array(OLD.source_binding_id::text,NEW.source_binding_id::text) END) LOOP
    SELECT library_id INTO affected_library FROM carlina.source_bindings WHERE source_binding_id=binding;
    PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
  END LOOP;
  RETURN COALESCE(NEW,OLD);
END; $$;
CREATE TRIGGER source_selection_decisions_derivative_preparation_execution_visibility_epoch
  AFTER INSERT OR DELETE OR UPDATE OF policy_id,source_binding_id,action ON carlina.source_selection_decisions
  FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_selection_epoch();

CREATE TRIGGER library_derivative_policy_states_derivative_preparation_execution_visibility_epoch
  AFTER INSERT OR UPDATE OF current_binding_id,generation,policy_id,policy_definition_digest ON carlina.library_derivative_policy_states
  FOR EACH ROW EXECUTE FUNCTION carlina.bump_library_derivative_preparation_execution_visibility_epoch();
CREATE FUNCTION carlina.bump_all_library_derivative_preparation_execution_runtime_epochs() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE affected_library uuid;
BEGIN
  FOR affected_library IN SELECT DISTINCT execution.library_id FROM carlina.library_derivative_preparation_execution_states execution LOOP
    PERFORM carlina.queue_library_derivative_preparation_execution_projection(affected_library);
  END LOOP;
  RETURN NEW;
END; $$;
CREATE TRIGGER installation_media_runtime_derivative_preparation_execution_visibility_epoch
  AFTER UPDATE OF media_runtime_activation_generation,media_runtime_profile_id,media_runtime_profile_version,media_runtime_profile_digest ON carlina.installation
  FOR EACH ROW WHEN (OLD.media_runtime_activation_generation IS DISTINCT FROM NEW.media_runtime_activation_generation OR OLD.media_runtime_profile_id IS DISTINCT FROM NEW.media_runtime_profile_id OR OLD.media_runtime_profile_version IS DISTINCT FROM NEW.media_runtime_profile_version OR OLD.media_runtime_profile_digest IS DISTINCT FROM NEW.media_runtime_profile_digest)
  EXECUTE FUNCTION carlina.bump_all_library_derivative_preparation_execution_runtime_epochs();

-- Projection storage is private mutable state, not an administrative data
-- surface.  Only the exact running continuation selected by its state row may
-- rebuild it; synchronous operation publication uses the narrowly-scoped hot
-- marker below and never runs while a visibility refresh is outstanding.
CREATE FUNCTION carlina.has_library_derivative_preparation_execution_projection_proof(candidate_run uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT EXISTS (
    SELECT 1 FROM carlina.library_derivative_preparation_execution_states execution
    JOIN carlina.jobs job ON job.job_id=execution.projection_job_id
    JOIN carlina.job_attempts attempt ON attempt.job_id=job.job_id AND attempt.lease_token=execution.projection_lease_token
    WHERE execution.run_id=candidate_run
      AND job.queue='media' AND job.kind='media.derivative_preparation_execution_projection'
      AND job.payload->>'run_id'=candidate_run::text
      AND job.payload->>'library_id'=execution.library_id::text
      AND job.state='running' AND job.lease_token=execution.projection_lease_token AND job.lease_expires_at>clock_timestamp()
      AND attempt.status='running' AND attempt.xmin::text::xid8=pg_current_xact_id()
  );
$$;
CREATE FUNCTION carlina.has_library_derivative_preparation_execution_claim_proof(candidate_job uuid,candidate_lease uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT candidate_job IS NOT NULL AND candidate_lease IS NOT NULL AND EXISTS(
    SELECT 1 FROM carlina.jobs job JOIN carlina.job_attempts attempt ON attempt.job_id=job.job_id AND attempt.lease_token=candidate_lease
    WHERE job.job_id=candidate_job AND job.queue='media' AND job.kind='media.derivative_preparation_execution_projection'
      AND job.state='running' AND job.lease_token=candidate_lease AND job.lease_expires_at>clock_timestamp()
      AND attempt.status='running' AND attempt.xmin::text::xid8=pg_current_xact_id()
  );
$$;
CREATE FUNCTION carlina.has_library_derivative_preparation_execution_new_job_proof(candidate_run uuid,candidate_library uuid,candidate_job uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT candidate_job IS NOT NULL AND EXISTS (
    SELECT 1 FROM carlina.jobs job
    JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch ON epoch.library_id=candidate_library
    WHERE job.job_id=candidate_job AND job.queue='media' AND job.kind='media.derivative_preparation_execution_projection'
      AND job.state='queued' AND job.payload->>'run_id'=candidate_run::text
      AND job.payload->>'library_id'=candidate_library::text
      AND job.payload->>'epoch'=epoch.generation::text
      AND job.xmin::text::xid8=pg_current_xact_id()
  );
$$;
CREATE FUNCTION carlina.guard_library_derivative_preparation_execution_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE candidate_run uuid;
BEGIN
  candidate_run:=CASE WHEN TG_OP='DELETE' THEN OLD.run_id ELSE NEW.run_id END;
	IF TG_TABLE_NAME='library_derivative_preparation_execution_shards' AND pg_trigger_depth()>1 THEN RETURN COALESCE(NEW,OLD); END IF;
  IF TG_TABLE_NAME='library_derivative_preparation_execution_states' AND TG_OP='INSERT'
    AND EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_work_items work WHERE work.run_id=NEW.run_id AND work.library_id=(to_jsonb(NEW)->>'library_id')::uuid AND work.classification='scheduled' AND work.xmin::text::xid8=pg_current_xact_id()) THEN RETURN NEW; END IF;
  IF TG_TABLE_NAME='library_derivative_preparation_execution_states'
    AND TG_OP='UPDATE' AND carlina.has_library_derivative_preparation_execution_new_job_proof(NEW.run_id,(to_jsonb(NEW)->>'library_id')::uuid,(to_jsonb(NEW)->>'projection_job_id')::uuid) THEN RETURN NEW; END IF;
  IF TG_TABLE_NAME='library_derivative_preparation_execution_states' AND TG_OP='UPDATE'
    AND carlina.has_library_derivative_preparation_execution_claim_proof((to_jsonb(NEW)->>'projection_job_id')::uuid,(to_jsonb(NEW)->>'projection_lease_token')::uuid) THEN RETURN NEW; END IF;
  IF NOT carlina.has_library_derivative_preparation_execution_projection_proof(candidate_run) THEN
    RAISE EXCEPTION 'historical derivative preparation execution projection requires its live lease' USING ERRCODE='55000';
  END IF;
  RETURN COALESCE(NEW,OLD);
END; $$;
CREATE FUNCTION carlina.guard_library_derivative_preparation_execution_item_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE candidate_run uuid;
BEGIN
  IF TG_OP='INSERT' AND EXISTS (SELECT 1 FROM carlina.library_derivative_preparation_work_items work
    WHERE work.run_id=NEW.run_id AND work.ordinal=NEW.ordinal
      AND work.classification='scheduled' AND work.operation_id=NEW.operation_id
      AND work.xmin::text::xid8=pg_current_xact_id()) THEN RETURN NEW; END IF;
  candidate_run:=CASE WHEN TG_OP='DELETE' THEN OLD.run_id ELSE NEW.run_id END;
  IF pg_trigger_depth()>1 THEN RETURN COALESCE(NEW,OLD); END IF;
  IF NOT carlina.has_library_derivative_preparation_execution_projection_proof(candidate_run) THEN
    RAISE EXCEPTION 'historical derivative preparation execution projection requires its live lease' USING ERRCODE='55000';
  END IF;
  RETURN COALESCE(NEW,OLD);
END; $$;
CREATE TRIGGER library_derivative_preparation_execution_states_guard BEFORE UPDATE OR DELETE ON carlina.library_derivative_preparation_execution_states FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_execution_mutation();
CREATE TRIGGER library_derivative_preparation_execution_states_insert_guard BEFORE INSERT ON carlina.library_derivative_preparation_execution_states FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_execution_mutation();
CREATE TRIGGER library_derivative_preparation_execution_items_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.library_derivative_preparation_execution_items FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_execution_item_mutation();
CREATE TRIGGER library_derivative_preparation_execution_shards_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.library_derivative_preparation_execution_shards FOR EACH ROW EXECUTE FUNCTION carlina.guard_library_derivative_preparation_execution_mutation();

CREATE OR REPLACE FUNCTION carlina.refresh_library_derivative_preparation_execution_operation(candidate_operation uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE item record; next_bucket text; old_bucket text; member_count bigint; published_count bigint; target_count smallint; job_state text; item_shard smallint;
BEGIN
  SELECT operation.target_count,job.state INTO target_count,job_state FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.operation_id=candidate_operation;
  IF NOT FOUND THEN RETURN; END IF;
  SELECT count(*),count(*) FILTER(WHERE blob_id IS NOT NULL) INTO member_count,published_count FROM (SELECT blob_id FROM carlina.derivatives WHERE operation_id=candidate_operation LIMIT 22) member;
  IF member_count<>target_count OR published_count>target_count THEN RAISE EXCEPTION 'execution operation membership is malformed' USING ERRCODE='23514'; END IF;
  next_bucket:=CASE WHEN job_state IN ('queued','waiting') AND published_count=0 THEN 'queued' WHEN job_state='running' AND published_count=0 THEN 'running' WHEN job_state IN ('queued','waiting','running') AND published_count>0 THEN 'partial' WHEN job_state='succeeded' AND published_count=target_count THEN 'completed' WHEN job_state IN ('dead','cancelled') THEN 'failed' ELSE NULL END;
  IF next_bucket IS NULL THEN RAISE EXCEPTION 'execution operation state is malformed' USING ERRCODE='23514'; END IF;
  FOR item IN SELECT execution.run_id,execution.ordinal,execution.bucket FROM carlina.library_derivative_preparation_execution_items execution
    JOIN carlina.library_derivative_preparation_states state ON state.latest_run_id=execution.run_id
    JOIN carlina.library_derivative_preparation_execution_states projection ON projection.run_id=execution.run_id AND projection.state='clean'
    JOIN carlina.library_derivative_preparation_execution_visibility_epochs epoch ON epoch.library_id=projection.library_id AND epoch.generation=projection.observed_visibility_generation
    WHERE execution.operation_id=candidate_operation LOOP
    old_bucket:=item.bucket; IF old_bucket=next_bucket THEN CONTINUE; END IF;
    item_shard:=mod(abs(hashtextextended(candidate_operation::text,0)),64)::smallint;
	UPDATE carlina.library_derivative_preparation_execution_items SET bucket=next_bucket,updated_at=clock_timestamp() WHERE run_id=item.run_id AND ordinal=item.ordinal;
	EXECUTE format('UPDATE carlina.library_derivative_preparation_execution_shards SET %I=%I-1,%I=%I+1 WHERE run_id=$1 AND shard=$2',old_bucket||'_count',old_bucket||'_count',next_bucket||'_count',next_bucket||'_count') USING item.run_id,item_shard;
  END LOOP;
END; $$;
