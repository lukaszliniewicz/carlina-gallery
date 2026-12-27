-- A photo whose restore failed stays in the trash of the gallery. When a scan
-- finds its file in the folder after all, the photo is back.
ALTER TABLE carlina.asset_lifecycle_events
    DROP CONSTRAINT asset_lifecycle_events_transition,
    DROP CONSTRAINT asset_lifecycle_events_failure_shape,
    ADD CONSTRAINT asset_lifecycle_events_transition CHECK (
        transition IN ('requested', 'completed', 'rolled_back', 'found')
    ),
    ADD CONSTRAINT asset_lifecycle_events_failure_shape CHECK (
        (transition = 'rolled_back') = (failure_code IS NOT NULL)
    );

-- Photo and file leave the trash together, with an event that says why, and only
-- after somebody has asked for the photo.
CREATE FUNCTION carlina.validate_found_nextcloud_photo()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    restore_id uuid := COALESCE(to_jsonb(NEW)->>'lifecycle_mutation_id', to_jsonb(NEW)->>'mutation_id');
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.source_mutation_intents AS restore
        JOIN carlina.nextcloud_mutation_targets AS target ON target.mutation_id = restore.mutation_id
        JOIN carlina.assets AS photo
          ON photo.asset_id = restore.asset_id AND photo.lifecycle_mutation_id = restore.mutation_id
        JOIN carlina.source_objects AS file
          ON file.source_object_id = target.source_object_id AND file.mutation_id = restore.mutation_id
        JOIN carlina.asset_lifecycle_events AS event
          ON event.mutation_id = restore.mutation_id AND event.generation = photo.lifecycle_generation
        WHERE restore.mutation_id = restore_id AND restore.operation = 'restore'
          AND photo.lifecycle_generation = restore.execution_generation + 2
          AND file.mutation_generation = photo.lifecycle_generation
          AND photo.state = 'active' AND file.mutation_state = 'active'
          AND event.transition = 'found' AND event.from_state = 'trashed' AND event.to_state = 'active'
    ) THEN
        RAISE EXCEPTION 'a photo leaves the trash by a restore, or when a scan finds it after one' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

-- Every other change goes through a pending state, which these check.
DROP TRIGGER assets_source_mutation_transition ON carlina.assets;
CREATE CONSTRAINT TRIGGER assets_source_mutation_transition
    AFTER UPDATE OF state, lifecycle_generation, lifecycle_mutation_id ON carlina.assets
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.lifecycle_purge_id IS NULL AND NEW.lifecycle_purge_id IS NULL
        AND NOT (OLD.state = 'trashed' AND NEW.state = 'active'))
    EXECUTE FUNCTION carlina.validate_source_mutation_asset_transition();
CREATE CONSTRAINT TRIGGER assets_found_again
    AFTER UPDATE OF state, lifecycle_generation, lifecycle_mutation_id ON carlina.assets
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.state = 'trashed' AND NEW.state = 'active')
    EXECUTE FUNCTION carlina.validate_found_nextcloud_photo();

DROP TRIGGER source_objects_nextcloud_mutation_transition ON carlina.source_objects;
CREATE TRIGGER source_objects_nextcloud_mutation_transition
    BEFORE UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects
    FOR EACH ROW
    WHEN (NOT (OLD.mutation_state = 'trashed' AND NEW.mutation_state = 'active'))
    EXECUTE FUNCTION carlina.validate_nextcloud_mutation_object_transition();
CREATE CONSTRAINT TRIGGER source_objects_found_again
    AFTER UPDATE OF mutation_generation, mutation_state, mutation_id ON carlina.source_objects
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
    WHEN (OLD.mutation_state = 'trashed' AND NEW.mutation_state = 'active')
    EXECUTE FUNCTION carlina.validate_found_nextcloud_photo();
