-- What the camera and other programs wrote into a file. There is one row for
-- every version of a file that was read since this table exists. An empty field
-- is not in the file, or its value made no sense.
CREATE TABLE carlina.photo_details (
    revision_id uuid PRIMARY KEY,
    library_id uuid NOT NULL,
    camera_make text,
    camera_model text,
    lens text,
    focal_length_mm double precision,
    focal_length_35mm integer,
    aperture double precision,
    exposure_seconds double precision,
    iso integer,
    flash_fired boolean,
    software text,
    title text,
    description text,
    creator text,
    copyright text,
    rating smallint CHECK (rating BETWEEN -1 AND 5),
    altitude_m double precision,
    direction double precision CHECK (direction >= 0 AND direction < 360),
    FOREIGN KEY (revision_id, library_id) REFERENCES carlina.asset_revisions (revision_id, library_id)
);
COMMENT ON COLUMN carlina.photo_details.rating IS 'Stars from 0 to 5, or -1 for a rejected photo.';
COMMENT ON COLUMN carlina.photo_details.altitude_m IS 'Belongs to the place in the file. Nobody sees it who may not see the exact place.';
