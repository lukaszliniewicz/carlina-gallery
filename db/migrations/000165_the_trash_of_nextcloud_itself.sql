-- Somebody can restore a file in Nextcloud itself, and Nextcloud empties its trash
-- after some time. The gallery notices both.
ALTER TABLE carlina.source_objects
    ADD COLUMN trash_emptied_at timestamptz,
    ADD CONSTRAINT source_objects_trash_emptied CHECK (trash_emptied_at IS NULL OR mutation_state = 'trashed');
COMMENT ON COLUMN carlina.source_objects.trash_emptied_at IS
    'When a scan noticed that Nextcloud no longer keeps the file in its trash. Nobody can restore it then.';
ALTER TABLE carlina.source_bindings ADD COLUMN trash_checked_at timestamptz;
CREATE INDEX source_objects_trashed ON carlina.source_objects (source_binding_id) WHERE mutation_state = 'trashed';

-- Photo and file leave the trash together, with an event that says why. Whether
-- somebody asked for the photo in the gallery does not matter any more.
CREATE OR REPLACE FUNCTION carlina.validate_found_nextcloud_photo()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    move_id uuid := COALESCE(to_jsonb(NEW)->>'lifecycle_mutation_id', to_jsonb(NEW)->>'mutation_id');
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.source_mutation_intents AS move
        JOIN carlina.nextcloud_mutation_targets AS target ON target.mutation_id = move.mutation_id
        JOIN carlina.assets AS photo
          ON photo.asset_id = move.asset_id AND photo.lifecycle_mutation_id = move.mutation_id
        JOIN carlina.source_objects AS file
          ON file.source_object_id = target.source_object_id AND file.mutation_id = move.mutation_id
        JOIN carlina.asset_lifecycle_events AS event
          ON event.mutation_id = move.mutation_id AND event.generation = photo.lifecycle_generation
        WHERE move.mutation_id = move_id
          AND photo.lifecycle_generation = move.execution_generation + 2
          AND file.mutation_generation = photo.lifecycle_generation
          AND photo.state = 'active' AND file.mutation_state = 'active'
          AND event.transition = 'found' AND event.from_state = 'trashed' AND event.to_state = 'active'
    ) THEN
        RAISE EXCEPTION 'a photo leaves the trash by a restore, or when a scan finds its file' USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;
