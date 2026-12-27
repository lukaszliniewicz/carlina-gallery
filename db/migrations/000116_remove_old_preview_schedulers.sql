-- Previews were prepared for recent photos by a coordinator per library, with a
-- profile that owners could change, and for the neighbours of an open photo by a
-- list per session. The table carlina.previews and its jobs replaced both.

DROP TRIGGER libraries_create_default_background_pregeneration_profile ON carlina.libraries;

DROP TABLE carlina.library_background_pregeneration_wakes, carlina.library_background_pregeneration_jobs,
    carlina.library_background_pregeneration_current, carlina.library_background_pregeneration_profiles,
    carlina.review_pregeneration_claims, carlina.review_pregeneration_origins, carlina.review_pregeneration_windows;

DROP FUNCTION carlina.create_default_background_pregeneration_profile(),
    carlina.guard_background_pregeneration_current(),
    carlina.guard_background_pregeneration_job(),
    carlina.guard_background_pregeneration_wake_generation(),
    carlina.guard_review_pregeneration_origin(),
    carlina.guard_review_pregeneration_window(),
    carlina.reject_background_pregeneration_profile_rewrite(),
    carlina.reject_background_pregeneration_truncate(),
    carlina.reject_review_pregeneration_claim_update(),
    carlina.require_background_pregeneration_profile_authority(uuid, bigint, uuid, uuid, uuid, bigint, text),
    carlina.validate_background_pregeneration_profile(),
    carlina.validate_review_pregeneration_origin(),
    carlina.validate_review_pregeneration_window();

-- No worker knows these jobs any more. Search asks for what a cancelled
-- operation did not finish.
UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running' AND job.queue = 'media'
  AND job.kind IN ('media.derivative_operation', 'media.derivative_background_pregeneration');
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE queue = 'media' AND state IN ('queued', 'waiting', 'running')
  AND kind IN ('media.derivative_operation', 'media.derivative_background_pregeneration');
DELETE FROM carlina.domain_recovered_job_kinds
WHERE queue = 'media' AND kind = 'media.derivative_background_pregeneration';
