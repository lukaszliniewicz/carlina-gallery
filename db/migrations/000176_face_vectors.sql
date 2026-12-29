-- What a model makes of a face: a direction in space. Two faces of the same person
-- point in nearly the same one. The vectors of two models cannot be compared, so a
-- face can have one of each. That way another model can work through the library
-- while the present one stays in use.
--
-- There is no file to a vector, so it can go together with its face.
CREATE TABLE carlina.face_vectors (
    face_id uuid NOT NULL REFERENCES carlina.faces (face_id) ON DELETE CASCADE,
    -- Such as internal/media.SFace. All vectors of a model are equally long.
    model text NOT NULL CHECK (model <> ''),
    -- Its length is 1.
    embedding halfvec NOT NULL,
    PRIMARY KEY (face_id, model)
);
-- As with photos, the vector stays in the row, which makes reading all of them
-- several times faster.
ALTER TABLE carlina.face_vectors ALTER COLUMN embedding SET STORAGE MAIN;
