-- An analysis reads the medium or the large preview of a photo. A run may start
-- before the picture is there, and the picture may be made again while the run is
-- going on. So a run only names the photos, and every claim records the picture
-- that it was given.

DROP TRIGGER analysis_item_identity ON carlina.analysis_run_items;
DROP FUNCTION carlina.guard_analysis_item_identity();

ALTER TABLE carlina.analysis_batch_items DISABLE TRIGGER USER;
-- The file of a preview that was replaced stays for a week, so there is no
-- reference to carlina.previews.
ALTER TABLE carlina.analysis_batch_items
    ADD COLUMN preview_id uuid,
    ADD COLUMN store_id uuid REFERENCES carlina.stores (store_id),
    ADD COLUMN input_sha256 character(64) CHECK (input_sha256 ~ '^[0-9a-f]{64}$'),
    ADD COLUMN input_bytes bigint CHECK (input_bytes BETWEEN 1 AND 4194304),
    ADD COLUMN width integer CHECK (width > 0),
    ADD COLUMN height integer CHECK (height > 0);
UPDATE carlina.analysis_batch_items AS claimed
SET preview_id = item.derivative_id, store_id = picture.store_id, input_sha256 = item.input_sha256,
    input_bytes = item.input_bytes, width = item.width, height = item.height
FROM carlina.analysis_run_items AS item
JOIN carlina.derivatives AS derivative ON derivative.derivative_id = item.derivative_id
JOIN carlina.blobs AS picture ON picture.blob_id = derivative.blob_id
WHERE item.item_id = claimed.item_id;
ALTER TABLE carlina.analysis_batch_items
    ALTER COLUMN preview_id SET NOT NULL,
    ALTER COLUMN store_id SET NOT NULL,
    ALTER COLUMN input_sha256 SET NOT NULL,
    ALTER COLUMN input_bytes SET NOT NULL,
    ALTER COLUMN width SET NOT NULL,
    ALTER COLUMN height SET NOT NULL,
    ENABLE TRIGGER USER;

ALTER TABLE carlina.analysis_run_items
    DROP COLUMN derivative_id,
    DROP COLUMN input_sha256,
    DROP COLUMN input_bytes,
    DROP COLUMN width,
    DROP COLUMN height,
    DROP COLUMN focal_revision;

ALTER TABLE carlina.analysis_runs
    DROP COLUMN policy_binding_id,
    DROP COLUMN policy_generation,
    DROP COLUMN policy_id,
    DROP COLUMN policy_digest;

-- The choice between the two pictures was called a recipe.
CREATE FUNCTION pg_temp.named_picture(document jsonb) RETURNS jsonb LANGUAGE sql AS $$
    SELECT document - 'recipe' || jsonb_build_object('picture',
        CASE document ->> 'recipe' WHEN 'screen' THEN 'large' ELSE 'medium' END)
$$;
ALTER TABLE carlina.analysis_access_grants DISABLE TRIGGER USER;
ALTER TABLE carlina.analysis_access_grants DROP CONSTRAINT analysis_access_grants_recipe_check;
ALTER TABLE carlina.analysis_access_grants RENAME COLUMN recipe TO picture;
UPDATE carlina.analysis_access_grants SET picture = CASE picture WHEN 'screen' THEN 'large' ELSE 'medium' END;
ALTER TABLE carlina.analysis_access_grants
    ADD CONSTRAINT analysis_access_grants_picture_check CHECK (picture IN ('medium', 'large')),
    ENABLE TRIGGER USER;
ALTER TABLE carlina.analysis_runs DISABLE TRIGGER USER;
UPDATE carlina.analysis_runs SET manifest = pg_temp.named_picture(manifest);
ALTER TABLE carlina.analysis_runs ENABLE TRIGGER USER;
ALTER TABLE carlina.asset_analysis_projections DISABLE TRIGGER USER;
UPDATE carlina.asset_analysis_projections
SET provenance = (SELECT jsonb_object_agg(key, pg_temp.named_picture(value)) FROM jsonb_each(provenance))
WHERE provenance <> '{}';
ALTER TABLE carlina.asset_analysis_projections ENABLE TRIGGER USER;
DROP FUNCTION pg_temp.named_picture(jsonb);

CREATE FUNCTION carlina.guard_analysis_item_job() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (
        SELECT FROM carlina.jobs AS job
        WHERE job.job_id = NEW.job_id AND job.queue = 'analysis-' || replace(NEW.run_id::text, '-', '')
          AND job.kind = 'analysis-asset-v1' AND job.payload = jsonb_build_object('item_id', NEW.item_id::text)
          AND job.max_attempts IN (1, 3)
    ) THEN
        RAISE EXCEPTION 'a photo of an analysis needs a job of its own' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER analysis_run_items_job BEFORE INSERT ON carlina.analysis_run_items
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_analysis_item_job();

CREATE OR REPLACE FUNCTION carlina.guard_analysis_publication() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    run record;
    item record;
    batch record;
    access record;
BEGIN
    SELECT * INTO run FROM carlina.analysis_runs WHERE run_id = NEW.run_id;
    SELECT * INTO item FROM carlina.analysis_run_items WHERE item_id = NEW.item_id AND run_id = NEW.run_id;
    SELECT * INTO batch FROM carlina.analysis_batches WHERE batch_id = NEW.batch_id AND run_id = NEW.run_id;
    SELECT * INTO access FROM carlina.analysis_access_grants WHERE access_id = run.access_id;
    IF run IS NULL OR item IS NULL OR batch IS NULL OR access IS NULL
        OR EXISTS (SELECT FROM carlina.analysis_submissions WHERE submission_id = NEW.submission_id)
        OR NOT (run.manifest -> 'components' ? NEW.component)
        OR access.expires_at <= clock_timestamp()
        OR EXISTS (SELECT FROM carlina.analysis_access_revocations WHERE access_id = access.access_id)
        OR NOT carlina.analysis_grant_sources_current(access.access_id)
        OR NOT EXISTS (
            SELECT FROM carlina.users AS person
            JOIN carlina.library_memberships AS membership
              ON membership.user_id = person.user_id AND membership.library_id = run.library_id
            WHERE person.user_id = access.user_id AND person.state = 'active' AND person.auth_revision = access.auth_revision
              AND membership.state = 'active' AND membership.role IN ('owner', 'manager')
        )
        OR NOT carlina.analysis_current_asset_visible(item.asset_id, run.library_id)
        OR NOT EXISTS (
            SELECT FROM carlina.assets AS asset
            JOIN carlina.asset_revisions AS revision
              ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
            WHERE asset.asset_id = item.asset_id AND asset.library_id = run.library_id
              AND asset.state = 'active' AND revision.state = 'ready' AND revision.revision_id = item.revision_id
              AND asset.source_attachment_generation = item.source_attachment_generation
        )
        OR NOT (
            (access.allow_managed AND item.source_attachment_generation = 0 AND NOT EXISTS (
                SELECT FROM carlina.source_assets AS attached
                WHERE attached.asset_id = item.asset_id AND attached.library_id = run.library_id))
            OR EXISTS (
                SELECT FROM carlina.source_assets AS attached
                CROSS JOIN LATERAL jsonb_array_elements(access.approved_sources) AS approved
                WHERE attached.asset_id = item.asset_id AND attached.library_id = run.library_id
                  AND attached.source_binding_id = (approved ->> 'id')::uuid)
        )
        OR NOT EXISTS (
            SELECT FROM carlina.analysis_run_states AS state
            WHERE state.run_id = run.run_id AND state.cancelled_at IS NULL
              AND state.generation = batch.generation AND state.publication_generation = NEW.publication_generation
        )
        OR NOT EXISTS (
            SELECT FROM carlina.analysis_batch_items AS claimed
            JOIN carlina.jobs AS job ON job.job_id = claimed.job_id
            JOIN carlina.job_attempts AS attempt
              ON attempt.job_id = job.job_id AND attempt.attempt_number = claimed.attempt AND attempt.lease_token = claimed.lease_token
            WHERE claimed.batch_id = batch.batch_id AND claimed.item_id = item.item_id AND claimed.job_id = item.job_id
              AND job.state = 'running' AND job.cancel_requested_at IS NULL AND job.lease_owner = batch.worker_id
              AND job.lease_token = claimed.lease_token AND job.attempt_count = claimed.attempt
              AND job.lease_expires_at > clock_timestamp() AND attempt.status = 'running'
              AND job.queue = 'analysis-' || replace(run.run_id::text, '-', '') AND job.kind = 'analysis-asset-v1'
              AND job.payload = jsonb_build_object('item_id', item.item_id::text)
        )
        OR NOT EXISTS (
            SELECT FROM carlina.taxonomy_states
            WHERE library_id = run.library_id AND active_taxonomy_version_id = run.taxonomy_version_id
        ) THEN
        RAISE EXCEPTION 'an analysis result needs a current photo, a valid permission and a live lease' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
