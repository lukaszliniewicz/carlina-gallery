-- Schema 55 makes semantic embedding execution an explicitly scoped
-- derivative-policy consumer.  A run names the immutable library binding that
-- supplied its input derivative; it is never retargeted to a later binding.
-- Old rows deliberately remain unscoped and readable, but cannot resume work.

ALTER TABLE carlina.embedding_runs
  ADD COLUMN derivative_policy_binding_id uuid,
  ADD COLUMN derivative_policy_binding_generation bigint,
  ADD COLUMN derivative_policy_definition_digest character(64),
  ADD CONSTRAINT embedding_runs_policy_binding_scope_shape CHECK (
    (derivative_policy_binding_id IS NULL
      AND derivative_policy_binding_generation IS NULL
      AND derivative_policy_definition_digest IS NULL)
    OR
    (derivative_policy_binding_id IS NOT NULL
      AND derivative_policy_binding_generation > 0
      AND derivative_policy_definition_digest ~ '^[0-9a-f]{64}$')
  ),
  ADD CONSTRAINT embedding_runs_policy_binding_scope_fk FOREIGN KEY
    (derivative_policy_binding_id, library_id, derivative_policy_binding_generation,
      derivative_policy_id, derivative_policy_definition_digest)
    REFERENCES carlina.library_derivative_policy_bindings
      (binding_id, library_id, generation, policy_id, policy_definition_digest)
    ON DELETE RESTRICT;

ALTER TABLE carlina.asset_embeddings
  ADD COLUMN embedding_job_id uuid REFERENCES carlina.jobs (job_id),
  ADD COLUMN embedding_lease_token uuid,
  ADD CONSTRAINT asset_embeddings_embedding_lease_shape CHECK (
    (embedding_job_id IS NULL AND embedding_lease_token IS NULL)
    OR (embedding_job_id IS NOT NULL AND embedding_lease_token IS NOT NULL)
  );

-- The binding tuple is a run's provenance, not mutable configuration.  The
-- deferred publication guards below allow old historical rows to remain
-- readable while requiring an exact current executable tuple for new work.
CREATE FUNCTION carlina.guard_embedding_run_policy_binding_scope() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'UPDATE' AND (
    NEW.library_id IS DISTINCT FROM OLD.library_id OR
    NEW.space_id IS DISTINCT FROM OLD.space_id OR
    NEW.derivative_policy_id IS DISTINCT FROM OLD.derivative_policy_id OR
    NEW.derivative_policy_binding_id IS DISTINCT FROM OLD.derivative_policy_binding_id OR
    NEW.derivative_policy_binding_generation IS DISTINCT FROM OLD.derivative_policy_binding_generation OR
    NEW.derivative_policy_definition_digest IS DISTINCT FROM OLD.derivative_policy_definition_digest OR
    NEW.dimension IS DISTINCT FROM OLD.dimension OR NEW.generation IS DISTINCT FROM OLD.generation
  ) THEN
    RAISE EXCEPTION 'embedding run policy binding scope is immutable' USING ERRCODE='55000';
  END IF;
  -- Only a new run, or a completed run made usable by search, publishes a
  -- policy-dependent fact.  Cancellation/failure/purge bookkeeping remains
  -- possible after authority has changed.
  IF TG_OP = 'UPDATE' AND NOT (
    OLD.state NOT IN ('ready', 'ready_partial')
    AND NEW.state IN ('ready', 'ready_partial')
  ) THEN
    RETURN NEW;
  END IF;
  IF NEW.derivative_policy_binding_id IS NULL THEN
    RAISE EXCEPTION 'new embedding execution requires exact policy binding scope' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(
    NEW.library_id, NEW.derivative_policy_binding_id,
    NEW.derivative_policy_binding_generation, NEW.derivative_policy_id,
    NEW.derivative_policy_definition_digest);
  IF NOT EXISTS (
    SELECT 1 FROM carlina.embedding_spaces AS space
    JOIN carlina.derivative_variants AS variant ON variant.policy_id=NEW.derivative_policy_id
    JOIN carlina.derivative_recipes AS recipe
      ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
    JOIN carlina.derivative_formats AS format
      ON format.format_id=variant.format_id AND format.policy_id=variant.policy_id
    WHERE space.space_id=NEW.space_id
      AND recipe.recipe_key=space.input_recipe_key
      AND format.format_key=space.input_format_key
  ) THEN
    RAISE EXCEPTION 'embedding run scope requires its space input derivative variant' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER embedding_runs_policy_binding_scope_guard
  BEFORE INSERT OR UPDATE ON carlina.embedding_runs
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_run_policy_binding_scope();

-- A vector has value only if it was produced by the exact active run item and
-- its still-live embedding lease.  The trigger intentionally runs before the
-- worker completes the job: vector and item publication precede queue success.
CREATE FUNCTION carlina.guard_asset_embedding_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE run_row record;
BEGIN
  IF TG_OP='UPDATE' THEN
    RAISE EXCEPTION 'embedding vectors are immutable' USING ERRCODE='55000';
  END IF;
  SELECT run.library_id, run.derivative_policy_binding_id,
    run.derivative_policy_binding_generation, run.derivative_policy_id,
    run.derivative_policy_definition_digest
  INTO run_row
  FROM carlina.embedding_runs AS run
  WHERE run.run_id=NEW.run_id AND run.library_id=NEW.library_id
    AND run.space_id=NEW.space_id AND run.state='building';
  IF run_row.library_id IS NULL OR run_row.derivative_policy_binding_id IS NULL THEN
    RAISE EXCEPTION 'embedding vector requires a scoped building run' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(
    run_row.library_id, run_row.derivative_policy_binding_id,
    run_row.derivative_policy_binding_generation, run_row.derivative_policy_id,
    run_row.derivative_policy_definition_digest);
  IF NOT EXISTS (
    SELECT 1 FROM carlina.embedding_run_items AS item
    JOIN carlina.embedding_runs AS run ON run.run_id=item.run_id
    JOIN carlina.jobs AS job ON job.job_id=item.job_id
    WHERE item.run_id=NEW.run_id AND item.library_id=NEW.library_id
      AND item.space_id=NEW.space_id AND item.asset_id=NEW.asset_id
      AND item.revision_id=NEW.revision_id AND item.state='running'
      AND item.generation_token=run.generation_token
      AND NEW.embedding_job_id=item.job_id AND NEW.embedding_lease_token=job.lease_token
      AND job.queue='embedding' AND job.kind='embedding.asset'
      AND job.state='running' AND job.lease_owner IS NOT NULL
      AND job.lease_token IS NOT NULL AND job.lease_expires_at>clock_timestamp()
  ) THEN
    RAISE EXCEPTION 'embedding vector requires exact live item job lease' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER asset_embeddings_policy_scope_guard
  BEFORE INSERT OR UPDATE ON carlina.asset_embeddings
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_asset_embedding_policy_scope();

CREATE FUNCTION carlina.guard_asset_embedding_delete_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM carlina.embedding_runs AS run
    WHERE run.run_id=OLD.run_id AND run.library_id=OLD.library_id
      AND run.space_id=OLD.space_id AND run.state='purging'
  ) THEN
    RAISE EXCEPTION 'embedding vectors may be removed only by a purging run' USING ERRCODE='55000';
  END IF;
  RETURN OLD;
END;
$$;

CREATE TRIGGER asset_embeddings_policy_scope_delete_guard
  BEFORE DELETE ON carlina.asset_embeddings
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_asset_embedding_delete_policy_scope();

CREATE FUNCTION carlina.guard_embedding_run_item_success_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE run_row record;
BEGIN
  IF NEW.state<>'succeeded' OR OLD.state='succeeded' THEN RETURN NEW; END IF;
  SELECT run.library_id, run.derivative_policy_binding_id,
    run.derivative_policy_binding_generation, run.derivative_policy_id,
    run.derivative_policy_definition_digest
  INTO run_row
  FROM carlina.embedding_runs AS run
  WHERE run.run_id=NEW.run_id AND run.library_id=NEW.library_id
    AND run.space_id=NEW.space_id AND run.state='building'
    AND NEW.generation_token=run.generation_token;
  IF run_row.library_id IS NULL OR run_row.derivative_policy_binding_id IS NULL THEN
    RAISE EXCEPTION 'embedding item success requires a scoped building run' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(
    run_row.library_id, run_row.derivative_policy_binding_id,
    run_row.derivative_policy_binding_generation, run_row.derivative_policy_id,
    run_row.derivative_policy_definition_digest);
  IF NOT EXISTS (
    SELECT 1 FROM carlina.jobs AS job
    WHERE job.job_id=NEW.job_id AND job.queue='embedding' AND job.kind='embedding.asset'
      AND job.state='running' AND job.lease_owner IS NOT NULL
      AND job.lease_token IS NOT NULL AND job.lease_expires_at>clock_timestamp()
  ) OR NOT EXISTS (
    SELECT 1 FROM carlina.asset_embeddings AS embedding
    WHERE embedding.run_id=NEW.run_id AND embedding.library_id=NEW.library_id
      AND embedding.space_id=NEW.space_id AND embedding.asset_id=NEW.asset_id
      AND embedding.revision_id=NEW.revision_id
      AND embedding.embedding_job_id=NEW.job_id AND embedding.embedding_lease_token=(
        SELECT job.lease_token FROM carlina.jobs AS job WHERE job.job_id=NEW.job_id
      )
  ) THEN
    RAISE EXCEPTION 'embedding item success requires vector publication under its live lease' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER embedding_run_items_policy_scope_success_guard
  BEFORE UPDATE OF state ON carlina.embedding_run_items
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_run_item_success_policy_scope();

-- Completing an embedding job is the final durable acknowledgement, after
-- both vector and item success have been recorded.  Direct SQL cannot bypass
-- that ordering or complete work for a stale policy scope.
CREATE FUNCTION carlina.guard_embedding_job_success_policy_scope() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE run_row record;
BEGIN
  IF NEW.state<>'succeeded' OR OLD.state='succeeded' OR NEW.queue<>'embedding'
    OR NEW.kind<>'embedding.asset' OR COALESCE(NEW.result->>'embedded','false')<>'true'
  THEN RETURN NEW; END IF;
  SELECT run.library_id, run.derivative_policy_binding_id,
    run.derivative_policy_binding_generation, run.derivative_policy_id,
    run.derivative_policy_definition_digest
  INTO run_row
  FROM carlina.embedding_run_items AS item
  JOIN carlina.embedding_runs AS run ON run.run_id=item.run_id
  WHERE item.job_id=NEW.job_id AND item.state='succeeded'
    AND item.generation_token=run.generation_token;
  IF run_row.library_id IS NULL OR run_row.derivative_policy_binding_id IS NULL THEN
    RAISE EXCEPTION 'embedding job success requires scoped item publication' USING ERRCODE='23514';
  END IF;
  PERFORM carlina.require_executable_derivative_policy_binding(
    run_row.library_id, run_row.derivative_policy_binding_id,
    run_row.derivative_policy_binding_generation, run_row.derivative_policy_id,
    run_row.derivative_policy_definition_digest);
  IF OLD.lease_owner IS NULL OR OLD.lease_token IS NULL OR OLD.lease_expires_at<=clock_timestamp()
    OR NOT EXISTS (
      SELECT 1 FROM carlina.embedding_run_items AS item
      JOIN carlina.asset_embeddings AS embedding
        ON embedding.run_id=item.run_id AND embedding.library_id=item.library_id
       AND embedding.space_id=item.space_id AND embedding.asset_id=item.asset_id
       AND embedding.revision_id=item.revision_id
      WHERE item.job_id=NEW.job_id AND item.state='succeeded'
        AND embedding.embedding_job_id=NEW.job_id
        AND embedding.embedding_lease_token=OLD.lease_token
    ) THEN
    RAISE EXCEPTION 'embedding job success requires exact live lease publication witness' USING ERRCODE='23514';
  END IF;
  RETURN NEW;
END;
$$;

CREATE TRIGGER jobs_embedding_policy_scope_success_guard
  BEFORE UPDATE OF state ON carlina.jobs
  FOR EACH ROW EXECUTE FUNCTION carlina.guard_embedding_job_success_policy_scope();

COMMENT ON COLUMN carlina.embedding_runs.derivative_policy_binding_id IS
  'Private immutable schema-54 executable binding scope for post-schema-55 embedding execution; NULL denotes historical non-executable work.';
