-- The limits for importing are a record in carlina.settings. The budget row of a
-- store only serialises reservations now.
ALTER TABLE carlina.source_input_budgets
    DROP COLUMN byte_limit,
    DROP COLUMN object_limit,
    DROP COLUMN idle_seconds;

COMMENT ON TABLE carlina.source_input_budgets IS
    'The row that is locked while temporary source inputs of a local store are reserved or removed';
