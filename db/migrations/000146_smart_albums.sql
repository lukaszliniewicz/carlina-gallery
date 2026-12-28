-- A smart album has no rows in album_photos. Its selection finds the photos, with
-- the rights of each person who looks.
ALTER TABLE carlina.albums
    ADD COLUMN selection jsonb CHECK (jsonb_typeof(selection) = 'object'),
    ADD CONSTRAINT albums_smart_arrange_themselves CHECK (selection IS NULL OR photo_order = 'date' AND cover_id IS NULL);
