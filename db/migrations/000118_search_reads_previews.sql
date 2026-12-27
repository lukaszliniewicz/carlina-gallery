-- Search by meaning reads the medium preview of a photo. A vector belongs to a
-- revision of a photo and a model: another preview of the same revision shows
-- the same picture, so it never needs another vector. The preview that a vector
-- was made from is only recorded.

DROP TRIGGER asset_embeddings_policy_scope_guard ON carlina.asset_embeddings;
DROP TRIGGER asset_embeddings_policy_scope_delete_guard ON carlina.asset_embeddings;
DROP TRIGGER embedding_facts_guard ON carlina.embedding_facts;
DROP TRIGGER embedding_run_items_policy_scope_success_guard ON carlina.embedding_run_items;
DROP TRIGGER embedding_runs_policy_binding_scope_guard ON carlina.embedding_runs;
DROP TRIGGER jobs_embedding_policy_scope_success_guard ON carlina.jobs;
DROP FUNCTION carlina.guard_asset_embedding_policy_scope(),
    carlina.guard_asset_embedding_delete_policy_scope(),
    carlina.guard_embedding_fact(),
    carlina.guard_embedding_run_item_success_policy_scope(),
    carlina.guard_embedding_run_policy_binding_scope(),
    carlina.guard_embedding_job_success_policy_scope(),
    carlina.require_embedding_publication(uuid, uuid, uuid, uuid, uuid, character, bigint, bigint, boolean);

ALTER TABLE carlina.embedding_runs
    DROP COLUMN derivative_policy_id,
    DROP COLUMN derivative_policy_binding_id,
    DROP COLUMN derivative_policy_binding_generation,
    DROP COLUMN derivative_policy_definition_digest;

ALTER TABLE carlina.embedding_run_items
    DROP COLUMN input_sha256,
    DROP COLUMN input_byte_length,
    DROP COLUMN input_focal_revision;

ALTER TABLE carlina.asset_embeddings
    DROP CONSTRAINT asset_embeddings_fact_identity_fk,
    DROP COLUMN input_sha256,
    DROP COLUMN input_byte_length,
    DROP COLUMN input_focal_revision,
    DROP COLUMN reused_from_run_id;

ALTER TABLE carlina.embedding_facts
    DROP COLUMN input_byte_length,
    DROP COLUMN origin_focal_revision,
    DROP COLUMN derivative_policy_id,
    DROP COLUMN derivative_policy_binding_id,
    DROP COLUMN derivative_policy_binding_generation,
    DROP COLUMN derivative_policy_definition_digest;

-- Until now a revision could have several vectors of one model.
CREATE TEMPORARY TABLE kept_vectors ON COMMIT DROP AS
SELECT DISTINCT ON (space_id, revision_id) space_id, revision_id, fact_id
FROM carlina.embedding_facts
ORDER BY space_id, revision_id, created_at DESC, fact_id;
UPDATE carlina.asset_embeddings AS embedding SET fact_id = kept.fact_id
FROM kept_vectors AS kept
WHERE kept.space_id = embedding.space_id AND kept.revision_id = embedding.revision_id AND kept.fact_id <> embedding.fact_id;
DELETE FROM carlina.embedding_facts WHERE fact_id NOT IN (SELECT fact_id FROM kept_vectors);

ALTER TABLE carlina.embedding_facts
    ADD CONSTRAINT embedding_facts_one_per_revision UNIQUE (space_id, revision_id),
    ADD CONSTRAINT embedding_facts_identity UNIQUE (fact_id, library_id, space_id, asset_id, revision_id, dimension);
ALTER TABLE carlina.asset_embeddings
    ADD CONSTRAINT asset_embeddings_fact_fk
    FOREIGN KEY (fact_id, library_id, space_id, asset_id, revision_id, dimension)
    REFERENCES carlina.embedding_facts (fact_id, library_id, space_id, asset_id, revision_id, dimension);

-- A vector is shown under the photo only while the job that publishes it holds
-- its lease, its run is still being built, and the photo is the one that was
-- asked for. p_shared says that the job of the run takes over a vector that is
-- already there.
CREATE FUNCTION carlina.require_embedding_publication(
    p_run uuid, p_asset uuid, p_revision uuid, p_job uuid, p_token uuid, p_shared boolean
) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    run carlina.embedding_runs;
    item carlina.embedding_run_items;
    job carlina.jobs;
BEGIN
    SELECT * INTO run FROM carlina.embedding_runs WHERE run_id = p_run AND state = 'building';
    SELECT * INTO item FROM carlina.embedding_run_items
    WHERE run_id = p_run AND asset_id = p_asset AND revision_id = p_revision;
    SELECT * INTO job FROM carlina.jobs WHERE job_id = p_job;
    IF run.run_id IS NULL OR item.run_id IS NULL OR item.generation_token <> run.generation_token
        OR NOT item.processing_eligible
        OR job.job_id IS NULL OR job.queue <> 'embedding' OR job.state <> 'running' OR job.lease_owner IS NULL
        OR job.lease_token IS DISTINCT FROM p_token OR job.lease_expires_at <= clock_timestamp()
        OR job.cancel_requested_at IS NOT NULL
        OR NOT EXISTS (
            SELECT FROM carlina.assets AS asset
            WHERE asset.asset_id = p_asset AND asset.library_id = run.library_id
              AND asset.current_revision_id = p_revision AND asset.state = 'active'
        ) THEN
        RAISE EXCEPTION 'a vector needs a current photo and a live lease' USING ERRCODE = '23514';
    END IF;
    IF p_shared THEN
        IF job.kind <> 'embedding.run_build' OR job.payload ->> 'run_id' IS DISTINCT FROM p_run::text
            OR job.payload ->> 'generation_token' IS DISTINCT FROM run.generation_token::text
            OR item.state <> 'pending' OR item.job_id IS NOT NULL
            OR NOT EXISTS (
                SELECT FROM carlina.embedding_spaces AS space
                JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
                WHERE space.space_id = run.space_id AND space.state = 'active' AND provider.state = 'active'
            ) THEN
            RAISE EXCEPTION 'only the job of a run with a working provider takes over vectors' USING ERRCODE = '23514';
        END IF;
    ELSIF job.kind <> 'embedding.asset' OR item.state <> 'running' OR item.job_id IS DISTINCT FROM p_job THEN
        RAISE EXCEPTION 'a vector is published by the job of its photo' USING ERRCODE = '23514';
    END IF;
    PERFORM carlina.require_embedding_cpu_maintenance(p_run);
    PERFORM carlina.require_embedding_processing_item(p_run, p_asset, p_revision);
END;
$$;

CREATE FUNCTION carlina.guard_embedding_fact() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'vectors are immutable' USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (SELECT FROM carlina.asset_embeddings WHERE fact_id = OLD.fact_id) THEN
            RAISE EXCEPTION 'a vector that an index uses cannot be deleted' USING ERRCODE = '55000';
        END IF;
        RETURN OLD;
    END IF;
    PERFORM carlina.require_embedding_publication(
        NEW.origin_run_id, NEW.asset_id, NEW.revision_id, NEW.origin_job_id, NEW.origin_lease_token, false);
    IF NOT EXISTS (
        SELECT FROM carlina.embedding_runs AS run
        JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
        JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
        WHERE run.run_id = NEW.origin_run_id AND run.library_id = NEW.library_id AND run.space_id = NEW.space_id
          AND run.dimension = NEW.dimension AND run.created_by = NEW.origin_actor_id
          AND provider.config_digest = NEW.provider_config_digest
          AND NEW.origin_processing_scope = carlina.embedding_fact_processing_origin(run.run_id, NEW.asset_id)
    ) THEN
        RAISE EXCEPTION 'a vector must name the run and the provider it comes from' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER embedding_facts_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.embedding_facts
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_fact();

CREATE FUNCTION carlina.guard_asset_embedding() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'the vectors of an index are immutable' USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF NOT EXISTS (SELECT FROM carlina.embedding_runs WHERE run_id = OLD.run_id AND state = 'purging') THEN
            RAISE EXCEPTION 'only an index that is being deleted loses its vectors' USING ERRCODE = '55000';
        END IF;
        RETURN OLD;
    END IF;
    PERFORM carlina.require_embedding_publication(
        NEW.run_id, NEW.asset_id, NEW.revision_id, NEW.publication_job_id, NEW.publication_lease_token,
        EXISTS (SELECT FROM carlina.jobs WHERE job_id = NEW.publication_job_id AND kind = 'embedding.run_build'));
    RETURN NEW;
END;
$$;
CREATE TRIGGER asset_embeddings_guard BEFORE INSERT OR UPDATE OR DELETE ON carlina.asset_embeddings
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_asset_embedding();

CREATE FUNCTION carlina.guard_embedding_item_success() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state <> 'succeeded' OR OLD.state = 'succeeded' THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT FROM carlina.embedding_runs AS run
        JOIN carlina.asset_embeddings AS embedding ON embedding.run_id = run.run_id
        JOIN carlina.jobs AS job ON job.job_id = embedding.publication_job_id
        WHERE run.run_id = NEW.run_id AND run.state = 'building' AND run.generation_token = NEW.generation_token
          AND embedding.asset_id = NEW.asset_id AND embedding.revision_id = NEW.revision_id
          AND job.queue = 'embedding' AND job.state = 'running' AND job.lease_owner IS NOT NULL
          AND job.lease_token = embedding.publication_lease_token AND job.lease_expires_at > clock_timestamp()
          AND ((job.kind = 'embedding.asset' AND NEW.job_id = job.job_id AND OLD.state = 'running')
            OR (job.kind = 'embedding.run_build' AND NEW.job_id IS NULL AND OLD.job_id IS NULL AND OLD.state = 'pending'
                AND job.payload ->> 'run_id' = NEW.run_id::text
                AND job.payload ->> 'generation_token' = NEW.generation_token::text))
    ) THEN
        RAISE EXCEPTION 'a photo is done once its vector is published under a live lease' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER embedding_run_items_success_guard BEFORE UPDATE OF state ON carlina.embedding_run_items
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_item_success();

CREATE FUNCTION carlina.guard_embedding_job_success() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.state <> 'succeeded' OR OLD.state = 'succeeded' OR NEW.queue <> 'embedding'
        OR NEW.kind <> 'embedding.asset' OR COALESCE(NEW.result ->> 'embedded', 'false') <> 'true' THEN
        RETURN NEW;
    END IF;
    IF OLD.lease_owner IS NULL OR OLD.lease_token IS NULL OR OLD.lease_expires_at <= clock_timestamp()
        OR NOT EXISTS (
            SELECT FROM carlina.embedding_run_items AS item
            JOIN carlina.embedding_runs AS run
              ON run.run_id = item.run_id AND run.generation_token = item.generation_token
            JOIN carlina.asset_embeddings AS embedding
              ON embedding.run_id = item.run_id AND embedding.asset_id = item.asset_id AND embedding.revision_id = item.revision_id
            WHERE item.job_id = NEW.job_id AND item.state = 'succeeded'
              AND embedding.publication_job_id = NEW.job_id AND embedding.publication_lease_token = OLD.lease_token
        ) THEN
        RAISE EXCEPTION 'a job for a vector succeeds only after it has published it' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER jobs_embedding_success_guard BEFORE UPDATE OF state ON carlina.jobs
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_job_success();

CREATE FUNCTION carlina.guard_embedding_run_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'a run keeps its library and its model' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER embedding_runs_identity_guard BEFORE UPDATE ON carlina.embedding_runs
    FOR EACH ROW WHEN ((NEW.library_id, NEW.space_id, NEW.dimension, NEW.generation)
        IS DISTINCT FROM (OLD.library_id, OLD.space_id, OLD.dimension, OLD.generation))
    EXECUTE FUNCTION carlina.guard_embedding_run_identity();
