-- The trash is a list like every other, with pictures.

-- The gallery fills the list again when it starts.
TRUNCATE carlina.listed_photos;
ALTER TABLE carlina.listed_photos ADD COLUMN trashed_at timestamptz;
COMMENT ON COLUMN carlina.listed_photos.trashed_at IS
    'When somebody moved the photo to the trash. It is null for all others, and as soon as somebody takes the photo out again.';

-- No other list reads what is in the trash.
DROP INDEX carlina.listed_photos_taken, carlina.listed_photos_added, carlina.listed_photos_folder, carlina.listed_photos_name;
CREATE INDEX listed_photos_taken ON carlina.listed_photos (taken_at DESC, asset_id DESC) INCLUDE (origin_id, taken_from, proportion)
    WHERE trashed_at IS NULL;
CREATE INDEX listed_photos_added ON carlina.listed_photos (added_at DESC, asset_id DESC) INCLUDE (origin_id, proportion)
    WHERE trashed_at IS NULL;
CREATE INDEX listed_photos_folder ON carlina.listed_photos (folder_id, lower(normalize(name, NFC)), asset_id) WHERE trashed_at IS NULL;
CREATE INDEX listed_photos_name ON carlina.listed_photos USING gin (lower(normalize(name, NFC)) gin_trgm_ops) WHERE trashed_at IS NULL;
CREATE INDEX listed_photos_trashed ON carlina.listed_photos (trashed_at DESC, asset_id DESC) INCLUDE (origin_id, proportion)
    WHERE trashed_at IS NOT NULL;

-- Final deletion works by itself and knows no lists.
CREATE FUNCTION carlina.unlist_purged_photo() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM carlina.listed_photos WHERE asset_id = NEW.asset_id;
    RETURN NULL;
END;
$$;
CREATE TRIGGER assets_unlist_purged AFTER UPDATE OF state ON carlina.assets
    FOR EACH ROW WHEN (NEW.state = 'purged') EXECUTE FUNCTION carlina.unlist_purged_photo();

-- For what is on its way to the trash or back, and what went wrong there.
CREATE INDEX assets_moving ON carlina.assets (asset_id) WHERE state IN ('trash_pending', 'restore_pending');
CREATE INDEX source_mutation_intents_person ON carlina.source_mutation_intents (created_by_user_id, created_at);
