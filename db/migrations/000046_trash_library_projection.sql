-- Phase 2D: metadata-only Trash list cursor authority.  This is deliberately
-- separate from source-mutation history: a projection epoch invalidates a
-- list cursor whenever the current lifecycle head changes, without exposing
-- a mutable or browser-visible retention policy.

CREATE TABLE carlina.trash_library_projection_states (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0,
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_projection_xid xid8 NOT NULL DEFAULT '0'::xid8,
    CONSTRAINT trash_library_projection_states_generation_nonnegative CHECK (generation >= 0)
);

CREATE INDEX assets_library_trash
    ON carlina.assets(library_id, trashed_at DESC, asset_id DESC)
    WHERE state IN ('trash_pending','trashed','restore_pending');

-- `trashed_at` is a presentation/keyset value, not a retention deadline.  It
-- must nevertheless be immutable outside an exact lifecycle head transition:
-- otherwise a direct timestamp update could silently reorder a valid cursor.
CREATE FUNCTION carlina.validate_asset_trashed_at_lifecycle_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.trashed_at IS DISTINCT FROM NEW.trashed_at
     AND (NEW.lifecycle_generation<>OLD.lifecycle_generation+1
          OR NEW.state IS NOT DISTINCT FROM OLD.state) THEN
    RAISE EXCEPTION 'asset trashed_at may change only with an exact lifecycle transition' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE TRIGGER assets_trashed_at_lifecycle_change
BEFORE UPDATE OF trashed_at ON carlina.assets
FOR EACH ROW EXECUTE FUNCTION carlina.validate_asset_trashed_at_lifecycle_change();

CREATE FUNCTION carlina.validate_trash_library_projection_state() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP='INSERT' THEN
    IF NEW.generation<>0 OR NEW.last_projection_xid<>'0'::xid8 THEN
      RAISE EXCEPTION 'trash library projection must initialize empty' USING ERRCODE='23514';
    END IF;
  ELSIF NEW.library_id IS DISTINCT FROM OLD.library_id
     OR NEW.generation<>OLD.generation+1 THEN
    RAISE EXCEPTION 'trash library projection must advance one generation' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER trash_library_projection_states_valid
AFTER INSERT OR UPDATE ON carlina.trash_library_projection_states
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION carlina.validate_trash_library_projection_state();

CREATE FUNCTION carlina.stamp_trash_library_projection_xid() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.last_projection_xid:=pg_current_xact_id();
  NEW.updated_at:=clock_timestamp();
  RETURN NEW;
END;
$$;
CREATE TRIGGER trash_library_projection_states_stamp_xid
BEFORE UPDATE ON carlina.trash_library_projection_states
FOR EACH ROW EXECUTE FUNCTION carlina.stamp_trash_library_projection_xid();

CREATE FUNCTION carlina.reject_trash_library_projection_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- The root library cascade is the only legal deletion.  This mirrors the
  -- existing per-library cursor-authority tables.
  IF pg_trigger_depth()>1
     AND NOT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=OLD.library_id) THEN
    RETURN OLD;
  END IF;
  RAISE EXCEPTION 'trash library projection cannot be deleted or reinitialized' USING ERRCODE='55000';
END;
$$;
CREATE TRIGGER trash_library_projection_states_delete_guard
BEFORE DELETE ON carlina.trash_library_projection_states
FOR EACH ROW EXECUTE FUNCTION carlina.reject_trash_library_projection_delete();

CREATE FUNCTION carlina.validate_trash_library_projection_event_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- A non-initial epoch is meaningful only when it is paired with a real
  -- append-only lifecycle transition in this exact transaction.  This blocks
  -- arbitrary cursor invalidation while still allowing several transitions in
  -- one library transaction to share one epoch advance.
  IF TG_OP='UPDATE' AND NOT EXISTS(
    SELECT 1 FROM carlina.asset_lifecycle_events e
    WHERE e.library_id=NEW.library_id
      AND e.xmin::text::xid8=pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'trash library projection requires same-transaction lifecycle event' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER trash_library_projection_states_event_link
AFTER UPDATE ON carlina.trash_library_projection_states
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
EXECUTE FUNCTION carlina.validate_trash_library_projection_event_link();

CREATE FUNCTION carlina.validate_asset_trash_projection_epoch_link() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- Schema 43/45 remain the authority for the exact transition and event
  -- proof.  This extra fence makes its current lifecycle head and the Trash
  -- cursor epoch atomically visible to readers.
  IF NOT EXISTS(
    SELECT 1 FROM carlina.trash_library_projection_states p
    WHERE p.library_id=NEW.library_id
      AND p.last_projection_xid=pg_current_xact_id()
  ) THEN
    RAISE EXCEPTION 'asset lifecycle transition requires same-transaction trash projection epoch advance' USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END;
$$;
CREATE CONSTRAINT TRIGGER assets_trash_projection_epoch_link
AFTER UPDATE OF state,lifecycle_generation,lifecycle_mutation_id,trashed_at ON carlina.assets
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
WHEN (OLD.state IS DISTINCT FROM NEW.state OR OLD.lifecycle_generation IS DISTINCT FROM NEW.lifecycle_generation OR OLD.lifecycle_mutation_id IS DISTINCT FROM NEW.lifecycle_mutation_id)
EXECUTE FUNCTION carlina.validate_asset_trash_projection_epoch_link();

CREATE FUNCTION carlina.seed_trash_library_projection_after_library_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO carlina.trash_library_projection_states(library_id) VALUES(NEW.library_id);
  RETURN NEW;
END;
$$;
CREATE TRIGGER libraries_trash_library_projection_seed
AFTER INSERT ON carlina.libraries FOR EACH ROW
EXECUTE FUNCTION carlina.seed_trash_library_projection_after_library_insert();

INSERT INTO carlina.trash_library_projection_states(library_id)
SELECT library_id FROM carlina.libraries ON CONFLICT DO NOTHING;

COMMENT ON TABLE carlina.trash_library_projection_states IS 'Monotonic per-library Trash cursor authority; no retention or source identity is stored here.';
