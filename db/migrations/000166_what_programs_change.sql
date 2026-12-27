-- What programs change in the name of a person, and what takes it back. An entry is
-- written together with the change, and both tables forget after 90 days.
CREATE TABLE carlina.change_log (
    change_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The key of the program.
    session_id uuid NOT NULL REFERENCES carlina.programs (session_id) ON DELETE CASCADE,
    user_id uuid NOT NULL,
    at timestamptz NOT NULL DEFAULT clock_timestamp(),
    about text NOT NULL CHECK (about IN ('photos', 'album', 'tag', 'file', 'setting', 'description')),
    -- As the program has asked for it. For anything but photos, "what" and "name".
    change jsonb NOT NULL,
    photos integer NOT NULL,
    refused integer NOT NULL DEFAULT 0,
    -- The first three of the photos.
    sample uuid[] NOT NULL,
    undone_at timestamptz,
    FOREIGN KEY (session_id, user_id) REFERENCES carlina.sessions (session_id, user_id)
);
CREATE INDEX change_log_of_a_person ON carlina.change_log (user_id, at DESC, change_id DESC);

-- The steps that take a change back. They go when somebody has done so.
CREATE TABLE carlina.change_log_undo (
    change_id uuid NOT NULL REFERENCES carlina.change_log (change_id) ON DELETE CASCADE,
    step bigint GENERATED ALWAYS AS IDENTITY,
    photos uuid[] NOT NULL,
    -- A short hash of what the program has made of each photo. A photo that is
    -- different by now has been changed by somebody else, and stays as it is.
    left_as bigint[],
    change jsonb NOT NULL,
    PRIMARY KEY (change_id, step)
);
