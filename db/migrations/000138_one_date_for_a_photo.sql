-- A photo has one date: the time that a clock showed where it was taken. It is
-- in the list of photos, and internal/photos says where it comes from.

-- Only the date of a file needs a time zone, because a file knows no clock.
ALTER TABLE carlina.libraries ADD COLUMN time_zone text NOT NULL DEFAULT 'UTC';
UPDATE carlina.libraries AS library SET time_zone = policy.canonical_zone
FROM carlina.capture_timezone_policy_states AS state
JOIN carlina.capture_timezone_policy_revisions AS policy ON policy.policy_revision_id = state.active_policy_revision_id
WHERE state.library_id = library.library_id
  AND policy.canonical_zone IN (SELECT name FROM pg_timezone_names);

-- The camera's time is in captured_local already, with or without an offset.
-- Only the oldest photos have nothing but a moment.
UPDATE carlina.asset_revisions AS revision SET captured_local = revision.captured_at AT TIME ZONE library.time_zone
FROM carlina.libraries AS library
WHERE library.library_id = revision.library_id AND revision.captured_local IS NULL AND revision.captured_at IS NOT NULL;

ALTER TABLE carlina.asset_revisions
    ADD COLUMN name_date timestamp,
    ADD COLUMN name_date_is_day boolean NOT NULL DEFAULT false;
COMMENT ON COLUMN carlina.asset_revisions.name_date IS 'The date in the name of the file, if there is exactly one.';
UPDATE carlina.asset_revisions AS revision SET name_date = fact.captured_local, name_date_is_day = fact.precision = 'day'
FROM carlina.asset_revision_date_facts AS fact
WHERE fact.revision_id = revision.revision_id AND fact.source = 'filename';

ALTER TABLE carlina.asset_revisions
    DROP CONSTRAINT asset_revisions_capture_offset_shape,
    ADD CONSTRAINT asset_revisions_capture_offset_shape CHECK (
        captured_offset_minutes IS NULL OR captured_local IS NOT NULL AND captured_offset_minutes BETWEEN -840 AND 840),
    DROP COLUMN captured_at;

UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running'
  AND job.kind IN ('media.capture_date_reprocess', 'media.capture_date_candidate_backfill');
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE state IN ('queued', 'waiting', 'running')
  AND kind IN ('media.capture_date_reprocess', 'media.capture_date_candidate_backfill');

DROP TABLE carlina.capture_timezone_policy_results, carlina.capture_timezone_reprocess_jobs,
    carlina.capture_timezone_reprocess_work_items, carlina.capture_timezone_reprocess_runs,
    carlina.capture_timezone_policy_states, carlina.capture_timezone_policy_revisions,
    carlina.capture_date_candidate_backfill_jobs, carlina.capture_date_candidate_backfill_commands,
    carlina.capture_date_candidate_backfill_work_items, carlina.capture_date_candidate_backfill_runs,
    carlina.capture_date_candidate_backfill_library_states, carlina.asset_revision_date_facts;
DROP FUNCTION carlina.capture_timezone_immutable(), carlina.capture_date_candidate_backfill_immutable(),
    carlina.validate_capture_date_candidate_backfill_work_item();

-- The gallery fills the list again when it starts.
TRUNCATE carlina.listed_photos;
ALTER TABLE carlina.listed_photos
    ADD COLUMN taken_at timestamp NOT NULL,
    ADD COLUMN taken_from text NOT NULL CHECK (taken_from IN ('correction', 'camera', 'name', 'day in name', 'file', 'import')),
    ADD COLUMN taken_offset smallint;
COMMENT ON COLUMN carlina.listed_photos.taken_at IS
    'What a clock showed where the photo was taken. A photo without a date has the time of its import, 2,000 years earlier, so that it comes last.';
COMMENT ON COLUMN carlina.listed_photos.taken_offset IS 'Minutes of that clock ahead of UTC, if somebody knows them.';
CREATE INDEX listed_photos_taken ON carlina.listed_photos (taken_at DESC, asset_id DESC) INCLUDE (origin_id);
