-- Which photos an AI service outside the house may have, for search by meaning and
-- for descriptions: the uploaded photos of a library (the row without a source), or
-- those of one source. It counts for the address and the key that the provider had at
-- the time, and until somebody changes the source or its folders, which makes one of
-- the numbers grow. The folder rules for search and for descriptions are counted
-- apart, so that a change of one does not stop the other.
--
-- Until now this was about one model and about search only. Nobody has allowed
-- descriptions with it, so it is not carried over.
CREATE TABLE carlina.consents (
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    provider_id uuid NOT NULL REFERENCES carlina.embedding_provider_profiles (provider_id) ON DELETE CASCADE,
    source_binding_id uuid REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    provider_config_digest character(64) NOT NULL,
    authority_revision bigint NOT NULL DEFAULT 0,
    selection_generation bigint NOT NULL DEFAULT 0,
    search_generation bigint NOT NULL DEFAULT 0,
    description_generation bigint NOT NULL DEFAULT 0,
    given_by uuid NOT NULL REFERENCES carlina.users (user_id),
    given_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE NULLS NOT DISTINCT (library_id, provider_id, source_binding_id)
);
DROP TABLE carlina.search_approvals;
