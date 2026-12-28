-- The gallery can run a model for search by meaning itself. It is a provider without an
-- address, and photos do not leave the house for it.
ALTER TABLE carlina.embedding_provider_profiles
    DROP CONSTRAINT embedding_provider_profiles_kind_value,
    ADD CONSTRAINT embedding_provider_profiles_kind_value CHECK (
        kind IN ('openclip', 'vertex', 'llama_cpp', 'openai_multimodal', 'openai_compatible', 'own')
    );

-- How long a photo took lately, if the gallery has measured it. That tells people how
-- long all of them will take.
ALTER TABLE carlina.embedding_spaces ADD COLUMN seconds_per_photo real CHECK (seconds_per_photo > 0);
