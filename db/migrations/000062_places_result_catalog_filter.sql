-- Phase 6C: a Places result freezes the same canonical catalogue selector
-- that authorized its map token. Result scopes are five-minute, private
-- development authorities, so v1 scopes are deliberately drained instead of
-- carrying a compatibility bridge into the v2 contract.

DELETE FROM carlina.places_result_scopes;

ALTER TABLE carlina.places_result_scopes
    ADD COLUMN selector_document jsonb NOT NULL;

ALTER TABLE carlina.places_result_scopes
    ALTER COLUMN selector_version SET DEFAULT 'places-result-v2',
    DROP CONSTRAINT places_result_scopes_selector_version,
    ADD CONSTRAINT places_result_scopes_selector_version CHECK (selector_version = 'places-result-v2'),
    ADD CONSTRAINT places_result_scopes_selector_document CHECK (jsonb_typeof(selector_document) = 'object');

COMMENT ON COLUMN carlina.places_result_scopes.selector_document IS
    'Private canonical catalog-filter-v7 selector; never project it, its digest, or viewport geometry to the browser.';
