-- For a close look at a photo, the page shows the original. Where a browser cannot show that, as
-- with RAW files, it gets one more preview that has all pixels. Until now, the photo was cut into
-- up to 4,096 pieces for that, and each had a row and a file of its own.
ALTER TABLE carlina.previews DROP CONSTRAINT previews_size_check;
ALTER TABLE carlina.previews ADD CONSTRAINT previews_size_check CHECK (size IN ('small', 'medium', 'large', 'full'));
-- Those in full size go after a month.
CREATE INDEX previews_full ON carlina.previews (created_at) WHERE size = 'full';

DROP TABLE carlina.deep_zoom_eviction_blobs, carlina.deep_zoom_evictions, carlina.deep_zoom_tiles, carlina.deep_zoom_pyramids;
DROP FUNCTION carlina.reject_purged_blob_reference_eviction(), carlina.reject_purged_blob_reference_eviction_head(),
    carlina.reject_purged_blob_reference_source(), carlina.reject_purged_blob_reference_tile();

-- Without this, each deleted blob makes PostgreSQL read all uploads.
CREATE INDEX managed_ingests_blob ON carlina.managed_ingests (blob_id);

-- A backup that is restored within a week still finds the files.
WITH piece AS (
    DELETE FROM carlina.blobs AS blob
    WHERE blob.purpose = 'cache' AND blob.object_key LIKE 'libraries/%/deep-zoom/%'
      AND NOT EXISTS (SELECT FROM carlina.asset_revisions AS revision WHERE revision.blob_id = blob.blob_id)
      AND NOT EXISTS (SELECT FROM carlina.source_materializations AS copy WHERE copy.cache_blob_id = blob.blob_id)
    RETURNING blob.store_id, blob.object_key
)
INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
SELECT store_id, object_key, statement_timestamp() + interval '7 days' FROM piece
ON CONFLICT DO NOTHING;

-- Nobody does this work any more. What still holds an original ends when somebody takes it.
DELETE FROM carlina.jobs AS job
WHERE job.kind IN ('media.deep_zoom_pyramid', 'media.deep_zoom_reclaim')
  AND NOT EXISTS (SELECT FROM carlina.source_input_holds AS hold WHERE hold.job_id = job.job_id);
