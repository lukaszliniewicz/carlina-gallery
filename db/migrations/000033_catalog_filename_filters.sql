-- Catalog filter v1 uses literal, case-insensitive filename substrings.
-- These indexes deliberately do not claim to accelerate effective-date
-- selection: its authority is a dynamic date-fact selector, not a stored
-- captured_at column.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE INDEX asset_revisions_ready_filename_trgm
    ON carlina.asset_revisions
    USING gin (lower(normalize(source_filename, NFC)) gin_trgm_ops)
    WHERE state = 'ready';
