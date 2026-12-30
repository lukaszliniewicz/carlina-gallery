-- An assistant can ask whether two people are the same one, and says why. Such a question can
-- also be about two with names.
ALTER TABLE carlina.people_pairs ADD COLUMN reason text NOT NULL DEFAULT '' CHECK (char_length(reason) <= 500);
