-- How long a change in a source can go unnoticed. It is zero while the system tells the
-- gallery of changes in a folder on this server, and empty before the first scan.
ALTER TABLE carlina.source_bindings
    ADD COLUMN changes_after_seconds integer CHECK (changes_after_seconds >= 0);
