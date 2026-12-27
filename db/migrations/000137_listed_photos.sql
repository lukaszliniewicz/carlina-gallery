-- One row for every photo that can be shown, with what decides its place in a
-- list. A list then reads only the rows of its page, and not the whole library.
-- internal/photos says what belongs into it and brings it up to date in the same
-- transaction as every change.
CREATE TABLE carlina.listed_photos (
    asset_id uuid PRIMARY KEY REFERENCES carlina.assets (asset_id) ON DELETE CASCADE,
    revision_id uuid NOT NULL,
    -- The source, or the library for photos that the gallery keeps itself.
    origin_id uuid NOT NULL,
    folder_id uuid REFERENCES carlina.source_folders (folder_id) ON DELETE SET NULL,
    name text NOT NULL,
    added_at timestamptz NOT NULL
);
CREATE INDEX listed_photos_added ON carlina.listed_photos (added_at DESC, asset_id DESC) INCLUDE (origin_id);
CREATE INDEX listed_photos_folder ON carlina.listed_photos (folder_id, name, asset_id);
