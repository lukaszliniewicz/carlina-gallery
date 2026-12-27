-- Services with the interface of OpenAI, which people run or rent themselves, describe
-- photos. They have no model for search.
ALTER TABLE carlina.embedding_provider_profiles
    DROP CONSTRAINT embedding_provider_profiles_kind_value,
    ADD CONSTRAINT embedding_provider_profiles_kind_value CHECK (
        kind IN ('openclip', 'vertex', 'llama_cpp', 'openai_multimodal', 'openai_compatible')
    );
