-- Which photos still have to be imported follows from their files: those that
-- the gallery does not show in their present version, and has not given up. The
-- preparation, which walked through every photo after every scan to find that
-- out, is no longer needed.
DROP TABLE carlina.source_preparation_stage_projections, carlina.source_preparations CASCADE;

-- With the functions go their triggers on eleven other tables.
DROP FUNCTION carlina.mark_source_preparation_stage_projection_binding_dirty(uuid),
    carlina.mark_source_preparation_stage_projection_dirty(uuid),
    carlina.source_preparation_stage_projection_asset_dirty(),
    carlina.source_preparation_stage_projection_authority_dirty(),
    carlina.source_preparation_stage_projection_binding_dirty(),
    carlina.source_preparation_stage_projection_blob_dirty(),
    carlina.source_preparation_stage_projection_decisions_dirty(),
    carlina.source_preparation_stage_projection_from_preparation(),
    carlina.source_preparation_stage_projection_is_current(uuid),
    carlina.source_preparation_stage_projection_job_dirty(),
    carlina.source_preparation_stage_projection_materialization_dirty(),
    carlina.source_preparation_stage_projection_materialization_lookup(text, uuid),
    carlina.source_preparation_stage_projection_objects_dirty(),
    carlina.source_preparation_stage_projection_revision_dirty() CASCADE;

UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running'
  AND job.kind IN ('source.prepare', 'source.preparation_stage_projection');
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE state IN ('queued', 'waiting', 'running')
  AND kind IN ('source.prepare', 'source.preparation_stage_projection');

-- Why the present content of a file could not be imported. The ETag says which
-- content that was, so that any change of the file ends it.
ALTER TABLE carlina.source_objects
    ADD COLUMN failed_etag text,
    ADD COLUMN failure text,
    ADD COLUMN failed_at timestamptz,
    ADD CONSTRAINT source_objects_failure_shape
        CHECK (num_nulls(failed_etag, failure, failed_at) IN (0, 3)),
    ADD CONSTRAINT source_objects_failure_format
        CHECK (failure ~ '^[a-z][a-z_]{0,39}$');

DROP INDEX carlina.source_objects_preparation_frontier;
-- The newest photos to import, and those that failed.
CREATE INDEX source_objects_to_import
    ON carlina.source_objects (source_binding_id, modified_at DESC NULLS LAST, source_object_id)
    WHERE state = 'active' AND mutation_state = 'active' AND NOT is_collection
      AND handled_version IS DISTINCT FROM version AND failed_etag IS DISTINCT FROM COALESCE(etag, '');
CREATE INDEX source_objects_failed
    ON carlina.source_objects (source_binding_id, failed_at DESC, source_object_id)
    WHERE state = 'active' AND mutation_state = 'active'
      AND handled_version IS DISTINCT FROM version AND failed_etag = COALESCE(etag, '');

-- An import belongs to a version of a file. What the file was called, who asked
-- for it and which folders were selected then no longer matters: whether a photo
-- may come in is decided when it does.
DROP TRIGGER source_materializations_populate_selection_snapshot ON carlina.source_materializations;
DROP FUNCTION carlina.populate_source_materialization_selection_snapshot();
DROP TRIGGER source_materializations_mutation_fence ON carlina.source_materializations;
ALTER TABLE carlina.source_materializations
    DROP COLUMN requested_by, DROP COLUMN request_revision,
    DROP COLUMN source_etag, DROP COLUMN source_byte_length, DROP COLUMN source_media_type,
    DROP COLUMN source_name, DROP COLUMN source_modified_at,
    DROP COLUMN selection_policy_id, DROP COLUMN selection_generation, DROP COLUMN selection_digest;
CREATE TRIGGER source_materializations_mutation_fence
    BEFORE INSERT OR UPDATE OF state, revision_id ON carlina.source_materializations
    FOR EACH ROW EXECUTE FUNCTION carlina.validate_source_materialization_mutation_fence();
DROP INDEX carlina.source_materializations_stage_projection_asset,
    carlina.source_materializations_stage_projection_inspection_job,
    carlina.source_materializations_state_updated;
ALTER INDEX carlina.source_materializations_stage_projection_revision RENAME TO source_materializations_revision;
CREATE INDEX source_materializations_under_way
    ON carlina.source_materializations (source_binding_id) WHERE state = 'requested';

-- The worker shares its time between the sources, so a job says which one it is for.
UPDATE carlina.jobs AS job
SET payload = job.payload || jsonb_build_object('source_id', import.source_binding_id)
FROM carlina.source_materializations AS import
WHERE import.materialization_job_id = job.job_id AND job.kind = 'source.materialize'
  AND job.state IN ('queued', 'waiting', 'running');

-- A new choice of folders is done when it applies. It used to cancel the imports
-- of the old one afterwards, which could fail; they now end by themselves.
UPDATE carlina.source_selection_activation_work AS work
SET state = 'completed', failure_code = NULL, completed_at = COALESCE(work.completed_at, clock_timestamp())
FROM carlina.source_bindings AS source
WHERE source.source_binding_id = work.source_binding_id
  AND (work.state = 'cleaning' OR work.state = 'failed' AND work.policy_id = source.active_policy_id);
ALTER TABLE carlina.source_selection_activation_work
    DROP CONSTRAINT source_selection_activation_work_state_check,
    ADD CONSTRAINT source_selection_activation_work_state_check
        CHECK (state IN ('queued', 'running', 'completed', 'cancelled', 'failed'));

-- A photo whose file was edited keeps its old picture until the new one is ready.
CREATE OR REPLACE FUNCTION carlina.asset_source_permitted(photo uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT FROM carlina.source_assets AS source_asset
        JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
        JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
        JOIN carlina.source_selection_decisions AS decision
          ON decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
        JOIN carlina.users AS owner ON owner.user_id = source.created_by
        JOIN carlina.library_memberships AS membership
          ON membership.library_id = source.library_id AND membership.user_id = source.created_by
        WHERE source_asset.asset_id = photo
          AND file.state = 'active' AND file.mutation_state = 'active'
          AND source.state <> 'revoked' AND decision.action = 'include'
          AND owner.state = 'active' AND membership.state = 'active'
          AND (source.kind = 'nextcloud_dav' OR membership.role IN ('owner', 'manager', 'contributor'))
    ) OR EXISTS (
        SELECT FROM carlina.assets AS asset
        JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
        JOIN carlina.blobs AS original ON original.blob_id = revision.blob_id
        WHERE asset.asset_id = photo AND original.purpose = 'original'
          AND NOT EXISTS (SELECT FROM carlina.source_assets WHERE asset_id = photo)
    )
$$;
