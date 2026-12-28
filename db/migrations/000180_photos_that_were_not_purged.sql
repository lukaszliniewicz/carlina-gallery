-- A purge that did not happen leaves the photo in the trash, and the photo remembers
-- which purge that was. So far, this kept every other change away from it: nobody could
-- take it out of the trash or delete it for good after all. Now the checks of a purge
-- are about the steps of a purge, and all others are the moves to the trash and back.
CREATE OR REPLACE FUNCTION carlina.validate_managed_purge_asset_transition()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE i record; transition_name text;
BEGIN
  IF NEW.asset_id<>OLD.asset_id OR NEW.library_id<>OLD.library_id OR NEW.current_revision_id IS DISTINCT FROM OLD.current_revision_id
     OR NEW.lifecycle_generation<>OLD.lifecycle_generation+1 OR NEW.lifecycle_purge_id IS NULL THEN
    RAISE EXCEPTION 'managed purge lifecycle provenance is immutable and generation fenced' USING ERRCODE='23514';
  END IF;
  SELECT * INTO i FROM carlina.managed_purge_intents WHERE purge_id=NEW.lifecycle_purge_id FOR SHARE;
  IF NOT FOUND OR i.asset_id<>NEW.asset_id OR i.library_id<>NEW.library_id OR i.observed_revision_id<>NEW.current_revision_id THEN
    RAISE EXCEPTION 'managed purge lifecycle lacks exact intent provenance' USING ERRCODE='23514';
  END IF;
  IF OLD.state='trashed' AND NEW.state='purge_pending'
     AND (OLD.lifecycle_purge_id IS NULL OR EXISTS(SELECT 1 FROM carlina.managed_purge_intents earlier WHERE earlier.purge_id=OLD.lifecycle_purge_id AND earlier.state='rolled_back'))
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NULL AND NEW.lifecycle_generation=i.execution_generation THEN
    transition_name:='requested';
  ELSIF OLD.state='purge_pending' AND NEW.state='purged' AND OLD.lifecycle_purge_id=NEW.lifecycle_purge_id
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NOT NULL AND NEW.lifecycle_generation=i.execution_generation+1 AND i.state='completed'
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=i.purge_id AND (p.verified_at IS NULL OR b.state<>'purged')) THEN
    transition_name:='completed';
  ELSIF OLD.state='purge_pending' AND NEW.state='trashed' AND OLD.lifecycle_purge_id=NEW.lifecycle_purge_id
     AND OLD.purged_at IS NULL AND NEW.purged_at IS NULL AND NEW.lifecycle_generation=i.execution_generation+1 AND i.state='rolled_back'
     AND NOT EXISTS(SELECT 1 FROM carlina.managed_purge_plan_items p JOIN carlina.blobs b ON b.blob_id=p.blob_id AND b.library_id=p.library_id WHERE p.purge_id=i.purge_id AND (p.delete_started_at IS NOT NULL OR b.state<>'available')) THEN
    transition_name:='rolled_back';
  ELSE
    RAISE EXCEPTION 'managed purge lifecycle transition is not permitted' USING ERRCODE='23514';
  END IF;
  IF NOT EXISTS(SELECT 1 FROM carlina.managed_purge_events e WHERE e.purge_id=i.purge_id AND e.asset_id=NEW.asset_id AND e.library_id=NEW.library_id AND e.transition=transition_name AND e.generation=NEW.lifecycle_generation AND e.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.audit_events a WHERE a.actor_user_id=i.created_by_user_id AND a.actor_session_id=i.created_by_session_id AND a.library_id=NEW.library_id AND a.event_type='managed_purge.'||transition_name AND a.subject_type='managed_purge' AND a.subject_id=i.purge_id::text AND a.outcome='success' AND a.request_id=i.request_id AND (a.details->>'generation')=NEW.lifecycle_generation::text AND a.xmin::text::xid8=pg_current_xact_id())
     OR NOT EXISTS(SELECT 1 FROM carlina.trash_library_projection_states p WHERE p.library_id=NEW.library_id AND p.last_projection_xid=pg_current_xact_id()) THEN
    RAISE EXCEPTION 'managed purge lifecycle requires same-transaction event audit and Trash epoch' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END; $$;

DROP TRIGGER assets_managed_purge_transition ON carlina.assets;
CREATE CONSTRAINT TRIGGER assets_managed_purge_transition
AFTER UPDATE OF state, lifecycle_generation, lifecycle_purge_id, purged_at ON carlina.assets
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (old.state IN ('purge_pending', 'purged') OR new.state IN ('purge_pending', 'purged')
    OR old.lifecycle_purge_id IS DISTINCT FROM new.lifecycle_purge_id OR old.purged_at IS DISTINCT FROM new.purged_at)
EXECUTE FUNCTION carlina.validate_managed_purge_asset_transition();

DROP TRIGGER assets_source_mutation_transition ON carlina.assets;
CREATE CONSTRAINT TRIGGER assets_source_mutation_transition
AFTER UPDATE OF state, lifecycle_generation, lifecycle_mutation_id ON carlina.assets
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (NOT (old.state IN ('purge_pending', 'purged') OR new.state IN ('purge_pending', 'purged')
        OR old.lifecycle_purge_id IS DISTINCT FROM new.lifecycle_purge_id OR old.purged_at IS DISTINCT FROM new.purged_at)
    AND NOT (old.state = 'trashed' AND new.state = 'active'))
EXECUTE FUNCTION carlina.validate_source_mutation_asset_transition();
