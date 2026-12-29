-- A program that sends a file has changed something, too. The entry has the ID of the
-- upload. It is written as soon as the file has arrived, and knows the photo, which
-- can go to the trash, as soon as there is one. For a file in Nextcloud that is later,
-- and somebody else's work.
CREATE FUNCTION carlina.log_upload_of_a_program() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO carlina.change_log (change_id, session_id, user_id, about, change, photos, sample)
    SELECT NEW.upload_id, session_id, NEW.actor_user_id, 'file', jsonb_build_object('what', 'created', 'name', NEW.filename), 0, '{}'
    FROM carlina.programs WHERE session_id = NEW.actor_session_id
    ON CONFLICT (change_id) DO NOTHING;
    WITH entry AS (
        UPDATE carlina.change_log SET photos = 1, sample = ARRAY[NEW.asset_id]
        WHERE change_id = NEW.upload_id AND photos = 0 AND NEW.asset_id IS NOT NULL
        RETURNING change_id
    )
    INSERT INTO carlina.change_log_undo (change_id, photos, change) SELECT change_id, ARRAY[NEW.asset_id], '{"trash": true}' FROM entry;
    RETURN NULL;
END;
$$;

CREATE TRIGGER upload_intents_log AFTER UPDATE OF remote_outcome, asset_id ON carlina.upload_intents
FOR EACH ROW WHEN (NEW.asset_id IS NOT NULL AND OLD.asset_id IS NULL OR NEW.remote_outcome = 'verified' AND OLD.remote_outcome <> 'verified')
EXECUTE FUNCTION carlina.log_upload_of_a_program();
