-- People in photos. Somebody without a name is a group of faces that the gallery
-- takes for one person, so there is one kind of thing, with a name or without.
CREATE TABLE carlina.people (
    person_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    -- Two people in a library can have the same name. To refuse the second one would
    -- tell somebody about a person whose photos they do not see.
    name text NOT NULL DEFAULT '' CHECK (char_length(name) <= 120),
    hidden boolean NOT NULL DEFAULT FALSE,
    -- The face that somebody has chosen to stand for the person.
    cover_id uuid REFERENCES carlina.faces (face_id) ON DELETE SET NULL,
    -- Since when the gallery is to look at their faces, if it is.
    waiting_since timestamptz,
    -- The last one of people_steps that has changed this row.
    step_id uuid
);
CREATE INDEX people_waiting ON carlina.people (library_id, waiting_since, person_id) WHERE waiting_since IS NOT NULL;
CREATE INDEX people_cover ON carlina.people (cover_id) WHERE cover_id IS NOT NULL;

-- Whose each face is. A face that is certain and has a vector always belongs to
-- somebody, even if it is their only one. Uncertain finds are not here.
CREATE TABLE carlina.person_faces (
    face_id uuid PRIMARY KEY REFERENCES carlina.faces (face_id) ON DELETE CASCADE,
    person_id uuid NOT NULL REFERENCES carlina.people (person_id),
    -- The photo and its origin_id in listed_photos, or none while it is in the trash
    -- or not listed. With that, the faces that somebody may see can be counted
    -- without their photos. internal/photos keeps it up to date.
    asset_id uuid NOT NULL,
    origin_id uuid,
    -- Somebody has said that this is the person. Otherwise the gallery thinks so.
    confirmed boolean NOT NULL DEFAULT FALSE,
    -- How much the face was like others of the person when it came to them.
    likeness real NOT NULL DEFAULT 0,
    -- Another face of the person in the same photo counts for the photo already.
    again boolean NOT NULL DEFAULT FALSE,
    step_id uuid
);
CREATE INDEX person_faces_person ON carlina.person_faces (person_id, likeness);
CREATE INDEX person_faces_photo ON carlina.person_faces (asset_id);

-- The faces that new ones are compared with: up to a hundred of each person. The
-- vectors are copies of those in face_vectors. Those of another model than the one in
-- use do not count.
CREATE TABLE carlina.exemplars (
    face_id uuid PRIMARY KEY REFERENCES carlina.person_faces (face_id) ON DELETE CASCADE,
    person_id uuid NOT NULL REFERENCES carlina.people (person_id) ON DELETE CASCADE,
    library_id uuid NOT NULL,
    confirmed boolean NOT NULL,
    model text NOT NULL,
    embedding halfvec NOT NULL
);
ALTER TABLE carlina.exemplars ALTER COLUMN embedding SET STORAGE MAIN;
CREATE INDEX exemplars_person ON carlina.exemplars (person_id);

-- Faces that somebody has taken from a person. They never come back by themselves.
CREATE TABLE carlina.faces_taken_away (
    face_id uuid NOT NULL REFERENCES carlina.faces (face_id) ON DELETE CASCADE,
    person_id uuid NOT NULL REFERENCES carlina.people (person_id) ON DELETE CASCADE,
    PRIMARY KEY (face_id, person_id)
);
CREATE INDEX faces_taken_away_person ON carlina.faces_taken_away (person_id);

-- Two who may be the same person, which is a question for somebody, or who are not,
-- because somebody has said so.
CREATE TABLE carlina.people_pairs (
    pair_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    one uuid NOT NULL REFERENCES carlina.people (person_id) ON DELETE CASCADE,
    other uuid NOT NULL REFERENCES carlina.people (person_id) ON DELETE CASCADE,
    likeness real NOT NULL,
    different boolean NOT NULL DEFAULT FALSE,
    CHECK (one < other),
    UNIQUE (one, other)
);
CREATE INDEX people_pairs_other ON carlina.people_pairs (other);

-- What somebody has done to people, and what was there before, so that they can take
-- it back.
CREATE TABLE carlina.people_steps (
    step_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL REFERENCES carlina.users (user_id),
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id),
    at timestamptz NOT NULL DEFAULT clock_timestamp(),
    before jsonb NOT NULL DEFAULT '{}'
);
CREATE INDEX people_steps_at ON carlina.people_steps (at);
