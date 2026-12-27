-- Somebody lets a program work with the gallery in their name. Its key is a session
-- of another kind, so whatever checks a session checks a key as well, and the history
-- of a photo says which program it was.
ALTER TABLE carlina.sessions
    ADD COLUMN kind text NOT NULL DEFAULT 'browser' CONSTRAINT sessions_kind_value CHECK (kind IN ('browser', 'program'));

CREATE TABLE carlina.programs (
    session_id uuid PRIMARY KEY REFERENCES carlina.sessions (session_id) ON DELETE CASCADE,
    name text NOT NULL CHECK (name = btrim(name) AND length(name) BETWEEN 1 AND 100),
    -- What the key is for. identity.Scopes has them all.
    scopes text[] NOT NULL CHECK (cardinality(scopes) > 0)
);

-- Whether this person may connect programs. Administrators always may.
ALTER TABLE carlina.users ADD COLUMN programs boolean NOT NULL DEFAULT FALSE;
