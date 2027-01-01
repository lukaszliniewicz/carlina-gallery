-- A model that looks again at the best results of a search and sorts them anew. It is connected
-- like the others, so that people can say which photos it may have.
ALTER TABLE carlina.embedding_provider_profiles DROP CONSTRAINT embedding_provider_profiles_kind_value;
ALTER TABLE carlina.embedding_provider_profiles ADD CONSTRAINT embedding_provider_profiles_kind_value
    CHECK (kind IN ('vertex', 'llama_cpp', 'openai_multimodal', 'openai_compatible', 'second_look', 'own'));
