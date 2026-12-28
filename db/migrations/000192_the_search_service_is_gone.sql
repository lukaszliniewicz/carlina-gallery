-- The gallery runs a model for search itself now, and the service that people could start
-- beside it is gone. It leaves as if an administrator had removed it: a model that was to
-- follow it does so at once, and search stays switched on in the libraries until there is
-- another one. Its vectors go now and not after a week, because nothing can use them.
CREATE TEMPORARY TABLE service_spaces ON COMMIT DROP AS
SELECT space_id FROM carlina.embedding_spaces JOIN carlina.embedding_provider_profiles USING (provider_id) WHERE kind = 'openclip';

UPDATE carlina.installation SET next_search_space_id = NULL
WHERE next_search_space_id IN (SELECT space_id FROM service_spaces);
UPDATE carlina.installation SET search_space_id = next_search_space_id, next_search_space_id = NULL
WHERE search_space_id IN (SELECT space_id FROM service_spaces);

UPDATE carlina.settings
SET value = jsonb_set(value, '{providers}', jsonb_path_query_array(value, '$.providers[*] ? (@.kind != "openclip")')), version = version + 1
WHERE topic = 'ai' AND value -> 'providers' @> '[{"kind": "openclip"}]';
DELETE FROM carlina.ai_provider_credentials
WHERE provider_key IN (SELECT provider_key FROM carlina.embedding_provider_profiles WHERE kind = 'openclip');

ALTER TABLE carlina.embedding_spaces DISABLE TRIGGER embedding_spaces_immutable;
DELETE FROM carlina.embedding_spaces WHERE space_id IN (SELECT space_id FROM service_spaces);
ALTER TABLE carlina.embedding_spaces ENABLE TRIGGER embedding_spaces_immutable;
DELETE FROM carlina.embedding_provider_profiles WHERE kind = 'openclip';

ALTER TABLE carlina.embedding_provider_profiles
    DROP CONSTRAINT embedding_provider_profiles_kind_value,
    ADD CONSTRAINT embedding_provider_profiles_kind_value CHECK (
        kind IN ('vertex', 'llama_cpp', 'openai_multimodal', 'openai_compatible', 'own')
    );
