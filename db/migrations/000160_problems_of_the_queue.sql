-- Why the gallery does not get on with an entry for which it asks a provider itself,
-- since when, and until when it rests before the next attempt.
ALTER TABLE carlina.queue_entries
    ADD COLUMN problem text CHECK (problem IN ('no_answer', 'refused', 'not_allowed', 'limit')),
    ADD COLUMN problem_since timestamptz,
    ADD COLUMN rests_until timestamptz,
    ADD CHECK ((problem IS NULL) = (problem_since IS NULL) AND (problem IS NULL) = (rests_until IS NULL));
