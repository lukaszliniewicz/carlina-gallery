-- Faces in photos, for galleries in which an administrator has switched the
-- search for them on. Nothing here says who somebody is.
--
-- As with previews, nothing deletes these rows by cascade. The code that removes
-- a photo has to say what happens to the files, and fails if it forgets.

-- The versions of photos that have been searched. One without a face has a row too.
CREATE TABLE carlina.face_searches (
    revision_id uuid PRIMARY KEY,
    asset_id uuid NOT NULL,
    library_id uuid NOT NULL,
    -- internal/media.FaceDetector at that time. Under another one, the photo is
    -- searched again.
    detector text NOT NULL CHECK (detector <> ''),
    searched_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    FOREIGN KEY (asset_id, library_id) REFERENCES carlina.assets (asset_id, library_id),
    FOREIGN KEY (asset_id, revision_id) REFERENCES carlina.asset_revisions (asset_id, revision_id)
);

CREATE INDEX face_searches_asset ON carlina.face_searches (asset_id);

-- Positions and lengths are fractions of the width or height of the upright photo.
CREATE TABLE carlina.faces (
    face_id uuid PRIMARY KEY,
    revision_id uuid NOT NULL REFERENCES carlina.face_searches (revision_id),
    x real NOT NULL CHECK (x BETWEEN 0 AND 1),
    y real NOT NULL CHECK (y BETWEEN 0 AND 1),
    width real NOT NULL CHECK (width > 0 AND width <= 1),
    height real NOT NULL CHECK (height > 0 AND height <= 1),
    -- x and y of the eye on the left of the picture, the other eye, the tip of the
    -- nose, and the corners of the mouth on the left and right of the picture. A
    -- point of a face that is cut off can lie outside the photo.
    landmarks real[] NOT NULL CHECK (cardinality(landmarks) = 10 AND array_position(landmarks, NULL) IS NULL),
    -- How sure the detector was, up to 1. Below 0.75, many finds are no faces.
    score real NOT NULL CHECK (score > 0 AND score <= 1),
    -- The longer side of the face in the original.
    pixels integer NOT NULL CHECK (pixels > 0),
    -- The cut-out is a JPEG in the store of the previews, at
    -- faces/<first two characters of face_id>/<face_id>.jpg. It shows this part of
    -- the photo.
    store_id uuid NOT NULL REFERENCES carlina.stores (store_id),
    cutout_x real NOT NULL CHECK (cutout_x BETWEEN 0 AND 1),
    cutout_y real NOT NULL CHECK (cutout_y BETWEEN 0 AND 1),
    cutout_width real NOT NULL CHECK (cutout_width > 0 AND cutout_width <= 1),
    cutout_height real NOT NULL CHECK (cutout_height > 0 AND cutout_height <= 1),
    byte_length bigint NOT NULL CHECK (byte_length > 0),
    sha256 text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$')
);

CREATE INDEX faces_revision ON carlina.faces (revision_id);
