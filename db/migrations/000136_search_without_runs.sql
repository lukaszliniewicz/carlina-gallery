-- Search by meaning had an index for every library, built in runs: a run listed
-- all photos, had a job for each, and replaced the index when it was done. Now
-- there is one vector for a version of a photo and a model, and the photo can be
-- found as soon as that exists. One model answers for all libraries.

-- Half precision finds the same photos in a third of the space. MAIN keeps the
-- vector in the row, which makes reading all of them several times faster.
CREATE TABLE carlina.photo_vectors (
    revision_id uuid NOT NULL REFERENCES carlina.asset_revisions (revision_id) ON DELETE CASCADE,
    space_id uuid NOT NULL REFERENCES carlina.embedding_spaces (space_id) ON DELETE CASCADE,
    embedding halfvec,
    -- Without a vector, the row says why. Either the model failed: retry_at is
    -- empty once it was tried often enough. Or the folder rules of the source
    -- leave the photo out: this is the hash of the rules and its path.
    failure text CHECK (failure ~ '^[a-z][a-z0-9._-]{0,99}$'),
    attempts smallint NOT NULL DEFAULT 0,
    retry_at timestamptz,
    excluded_by text,
    PRIMARY KEY (revision_id, space_id),
    CHECK (num_nonnulls(embedding, failure, excluded_by) = 1),
    CHECK (retry_at IS NULL OR failure IS NOT NULL)
);
ALTER TABLE carlina.photo_vectors ALTER COLUMN embedding SET STORAGE MAIN;
INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding)
SELECT revision_id, space_id, embedding::halfvec FROM carlina.embedding_facts;

-- The model that answers, and the one that replaces it as soon as it knows all
-- photos. The vectors of a model that is neither are deleted after a week.
ALTER TABLE carlina.installation
    ADD COLUMN search_space_id uuid REFERENCES carlina.embedding_spaces (space_id),
    ADD COLUMN next_search_space_id uuid REFERENCES carlina.embedding_spaces (space_id),
    ADD CONSTRAINT installation_search_models_differ
        CHECK (next_search_space_id IS NULL OR next_search_space_id IS DISTINCT FROM search_space_id);
ALTER TABLE carlina.embedding_spaces ADD COLUMN unused_since timestamptz;
UPDATE carlina.installation SET search_space_id = (
    SELECT space.space_id
    FROM carlina.embedding_spaces AS space
    JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
    WHERE space.state <> 'retired' AND provider.state <> 'disabled'
    ORDER BY (SELECT count(*) FROM carlina.library_embedding_bindings AS binding WHERE binding.space_id = space.space_id) DESC,
        (SELECT count(*) FROM carlina.photo_vectors AS vector WHERE vector.space_id = space.space_id) DESC, space.created_at
    LIMIT 1
);
UPDATE carlina.embedding_spaces SET unused_since = now()
WHERE space_id IS DISTINCT FROM (SELECT search_space_id FROM carlina.installation);

-- Search goes on for a library only as long as the person who switched it on
-- still manages it.
CREATE TABLE carlina.library_search (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    enabled boolean NOT NULL,
    changed_by uuid NOT NULL REFERENCES carlina.users (user_id),
    changed_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO carlina.library_search (library_id, enabled, changed_by)
SELECT library_id, true, activated_by FROM carlina.library_embedding_bindings;

-- What a model outside the house may get: the uploaded photos of a library (the
-- row without a source), or those of one source. It counts for the address and
-- the key that the provider had at the time, and until somebody changes the
-- source or its folders, which makes one of the numbers grow. An earlier approval
-- was for one run. It does not count for photos that come later.
CREATE TABLE carlina.search_approvals (
    library_id uuid NOT NULL REFERENCES carlina.libraries (library_id) ON DELETE CASCADE,
    space_id uuid NOT NULL REFERENCES carlina.embedding_spaces (space_id) ON DELETE CASCADE,
    source_binding_id uuid REFERENCES carlina.source_bindings (source_binding_id) ON DELETE CASCADE,
    provider_config_digest character(64) NOT NULL,
    authority_revision bigint NOT NULL DEFAULT 0,
    selection_generation bigint NOT NULL DEFAULT 0,
    processing_generation bigint NOT NULL DEFAULT 0,
    approved_by uuid NOT NULL REFERENCES carlina.users (user_id),
    approved_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE NULLS NOT DISTINCT (library_id, space_id, source_binding_id)
);

DROP TRIGGER jobs_embedding_success_guard ON carlina.jobs;
DROP TRIGGER jobs_embedding_processing_scope_success_guard ON carlina.jobs;
DROP TRIGGER search_result_scopes_publication ON carlina.search_result_scopes;
ALTER TABLE carlina.search_result_scope_items DROP CONSTRAINT search_result_scope_items_binding_fk;
DROP TABLE carlina.search_result_scope_bindings, carlina.asset_embeddings, carlina.embedding_facts,
    carlina.embedding_run_items, carlina.embedding_run_source_scopes, carlina.library_embedding_bindings,
    carlina.embedding_cpu_maintenance, carlina.embedding_runs CASCADE;
DROP FUNCTION carlina.embedding_fact_processing_origin(uuid, uuid),
    carlina.guard_asset_embedding(),
    carlina.guard_embedding_cpu_publication(),
    carlina.guard_embedding_cpu_run(),
    carlina.guard_embedding_fact(),
    carlina.guard_embedding_item_processing_tuple(),
    carlina.guard_embedding_item_success(),
    carlina.guard_embedding_job_success(),
    carlina.guard_embedding_processing_job_publication(),
    carlina.guard_embedding_processing_publication(),
    carlina.guard_embedding_processing_scope(),
    carlina.guard_embedding_run_identity(),
    carlina.guard_embedding_source_scope_insert(),
    carlina.require_embedding_cpu_maintenance(uuid),
    carlina.require_embedding_processing_item(uuid, uuid, uuid),
    carlina.require_embedding_publication(uuid, uuid, uuid, uuid, uuid, boolean),
    carlina.validate_search_result_scope_publication();
DELETE FROM carlina.jobs WHERE queue = 'embedding';

-- The result of a search stays as long as the session.
DELETE FROM carlina.search_result_scopes;
ALTER TABLE carlina.search_result_scope_items DROP COLUMN run_id, DROP COLUMN space_id;
ALTER TABLE carlina.search_result_scopes DROP COLUMN fusion_version;
CREATE INDEX search_result_scopes_session ON carlina.search_result_scopes (session_id, created_at DESC);
