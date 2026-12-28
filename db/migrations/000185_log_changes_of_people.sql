-- What programs change about people is in the log, too. The entry has the ID of the
-- step in people_steps, which has what is needed to take it back.
ALTER TABLE carlina.change_log
    DROP CONSTRAINT change_log_about_check,
    ADD CONSTRAINT change_log_about_check CHECK (about IN ('photos', 'album', 'tag', 'file', 'setting', 'description', 'person'));
