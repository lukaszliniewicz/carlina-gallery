-- The IDs of people who were joined into somebody else, so that an album, a search or
-- an address with one of them goes on working. Each of them leads straight to the
-- person who is there now, also after several joins.
CREATE TABLE carlina.people_joined (
    gone_id uuid PRIMARY KEY,
    person_id uuid NOT NULL REFERENCES carlina.people (person_id) ON DELETE CASCADE
);
CREATE INDEX people_joined_person ON carlina.people_joined (person_id);
