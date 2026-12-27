-- A file can have coordinates in it that the gallery cannot use and other programs can.
ALTER TABLE carlina.photo_details ADD COLUMN mentions_place boolean NOT NULL DEFAULT true;
COMMENT ON COLUMN carlina.photo_details.mentions_place IS
    'The file has coordinates in it, so its original is only for people who may know the exact place. True as long as nobody has looked.';
