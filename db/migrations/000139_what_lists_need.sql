-- What the pages of a list, the numbers beside it and a search for names need,
-- so that they read an index and not every photo.

-- The gallery fills the list again when it starts.
TRUNCATE carlina.listed_photos;
ALTER TABLE carlina.listed_photos ADD COLUMN proportion real NOT NULL;
COMMENT ON COLUMN carlina.listed_photos.proportion IS
    'Width divided by height, from 0.5 to 2.5. Their sum says how tall a month is on a page before it is loaded.';

DROP INDEX carlina.listed_photos_taken, carlina.listed_photos_added, carlina.listed_photos_folder;
CREATE INDEX listed_photos_taken ON carlina.listed_photos (taken_at DESC, asset_id DESC) INCLUDE (origin_id, taken_from, proportion);
CREATE INDEX listed_photos_added ON carlina.listed_photos (added_at DESC, asset_id DESC) INCLUDE (origin_id, proportion);
CREATE INDEX listed_photos_folder ON carlina.listed_photos (folder_id, lower(normalize(name, NFC)), asset_id);
CREATE INDEX listed_photos_name ON carlina.listed_photos USING gin (lower(normalize(name, NFC)) gin_trgm_ops);
