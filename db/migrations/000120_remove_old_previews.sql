-- The gallery, search by meaning and the analysis read carlina.previews. These
-- tables held several sizes and formats of every photo before. Their files in the
-- folder libraries/<library>/derivatives are not used any more.

DROP TRIGGER jobs_derivative_policy_binding_success_guard ON carlina.jobs;
DROP TABLE carlina.derivatives, carlina.derivative_operations;
DROP FUNCTION carlina.guard_derivative_job_success_policy_binding_scope(),
    carlina.guard_derivative_member_policy_binding_scope(),
    carlina.guard_derivative_operation_policy_binding_scope(),
    carlina.reject_purged_blob_reference_derivative();

-- No worker knows these jobs any more.
UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running'
  AND job.queue = 'media' AND job.kind = 'media.derivative';
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE queue = 'media' AND kind = 'media.derivative' AND state IN ('queued', 'waiting', 'running');

DELETE FROM carlina.blobs WHERE purpose = 'derivative';
ALTER TABLE carlina.blobs DROP CONSTRAINT blobs_purpose_value,
    ADD CONSTRAINT blobs_purpose_value CHECK (purpose IN ('original', 'cache', 'source'));
