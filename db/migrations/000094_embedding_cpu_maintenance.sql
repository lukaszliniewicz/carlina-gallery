-- Opt-in snapshot maintenance. Historical/manual runs remain unassociated.
CREATE TABLE carlina.embedding_cpu_maintenance (
  library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id),
  generation bigint NOT NULL CHECK(generation>0),
  enabled boolean NOT NULL,
  actor_id uuid NOT NULL REFERENCES carlina.users(user_id),
  space_id uuid REFERENCES carlina.embedding_spaces(space_id),
  allow_managed boolean NOT NULL DEFAULT false,
  source_binding_ids uuid[] NOT NULL DEFAULT '{}',
  processing_scope_digest character(64),
  current_run_id uuid,
  observed_epoch bigint NOT NULL DEFAULT 0 CHECK(observed_epoch>=0),
  consumed_epoch bigint NOT NULL DEFAULT 0 CHECK(consumed_epoch>=0 AND consumed_epoch<=observed_epoch),
  pending_since timestamptz,
  quiet_since timestamptz,
  last_start_at timestamptz,
  next_check_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  state text NOT NULL,
  reason text,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  FOREIGN KEY(current_run_id,library_id,space_id) REFERENCES carlina.embedding_runs(run_id,library_id,space_id),
  CHECK(cardinality(source_binding_ids)<=256 AND array_position(source_binding_ids,NULL) IS NULL),
  CHECK(processing_scope_digest IS NULL OR processing_scope_digest ~ '^[0-9a-f]{64}$'),
  CHECK(processing_scope_digest IS NOT NULL OR (NOT enabled AND state='paused')),
  CHECK((pending_since IS NULL)=(quiet_since IS NULL)),
  CHECK(quiet_since IS NULL OR quiet_since>=pending_since),
  CHECK(state IN ('paused','watching','batching','building','waiting')),
  CHECK(reason IS NULL OR reason IN ('provider_unavailable','source_changed','authorization_lost','index_changed','build_failed','build_cancelled','manual_control','user_paused')),
  CHECK((enabled AND space_id IS NOT NULL AND state<>'paused') OR (NOT enabled AND state='paused'))
);
CREATE INDEX embedding_cpu_maintenance_due ON carlina.embedding_cpu_maintenance(next_check_at,library_id) WHERE enabled;
ALTER TABLE carlina.embedding_runs ADD COLUMN maintenance_generation bigint CHECK(maintenance_generation>0);
CREATE INDEX embedding_runs_cpu_maintenance_history ON carlina.embedding_runs(library_id,generation DESC) WHERE maintenance_generation IS NOT NULL;

CREATE FUNCTION carlina.require_embedding_cpu_maintenance(p_run uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE r record;
BEGIN
 SELECT library_id,space_id,created_by,maintenance_generation INTO r FROM carlina.embedding_runs WHERE run_id=p_run;
 IF r.maintenance_generation IS NULL THEN RETURN; END IF;
 PERFORM 1 FROM carlina.embedding_cpu_maintenance m WHERE m.library_id=r.library_id AND m.enabled
   AND m.generation=r.maintenance_generation AND m.actor_id=r.created_by AND m.space_id=r.space_id
   AND m.current_run_id=p_run FOR SHARE;
 IF NOT FOUND THEN RAISE EXCEPTION 'CPU maintenance generation is stale' USING ERRCODE='23514'; END IF;
END; $$;

CREATE FUNCTION carlina.guard_embedding_cpu_run() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND NEW.maintenance_generation IS DISTINCT FROM OLD.maintenance_generation THEN
  RAISE EXCEPTION 'CPU maintenance run ownership is immutable' USING ERRCODE='55000';
 END IF;
 IF NEW.maintenance_generation IS NULL THEN RETURN NEW; END IF;
 IF TG_OP='INSERT' THEN
  PERFORM 1 FROM carlina.embedding_cpu_maintenance m WHERE m.library_id=NEW.library_id AND m.enabled
    AND m.generation=NEW.maintenance_generation AND m.space_id=NEW.space_id AND m.actor_id=NEW.created_by
    AND m.allow_managed=NEW.allow_managed AND NOT NEW.disclosure_approved FOR SHARE;
  IF NOT FOUND THEN RAISE EXCEPTION 'CPU maintenance run requires current intent' USING ERRCODE='23514'; END IF;
 ELSIF OLD.state NOT IN ('ready','ready_partial') AND NEW.state IN ('ready','ready_partial') THEN
  PERFORM carlina.require_embedding_cpu_maintenance(NEW.run_id);
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER embedding_runs_z_cpu_maintenance_guard BEFORE INSERT OR UPDATE ON carlina.embedding_runs
 FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_cpu_run();
CREATE FUNCTION carlina.guard_embedding_cpu_publication() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_TABLE_NAME='embedding_run_items' THEN
  IF NEW.state<>'succeeded' OR OLD.state='succeeded' THEN RETURN NEW; END IF;
 END IF;
 PERFORM carlina.require_embedding_cpu_maintenance(NEW.run_id);
 RETURN NEW;
END; $$;
CREATE TRIGGER asset_embeddings_z_cpu_maintenance_guard BEFORE INSERT ON carlina.asset_embeddings
 FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_cpu_publication();
CREATE TRIGGER embedding_run_items_z_cpu_maintenance_guard BEFORE UPDATE OF state ON carlina.embedding_run_items
 FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_cpu_publication();
