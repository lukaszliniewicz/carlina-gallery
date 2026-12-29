-- Many photos at once went to the trash in a batch of their own, with commands to
-- cancel and repeat it. Now every change of many photos goes the same way.
DROP TABLE carlina.source_mutation_batch_item_states, carlina.source_mutation_batch_items, carlina.source_mutation_batch_jobs,
    carlina.source_mutation_batch_commands, carlina.source_mutation_batches;
DROP FUNCTION carlina.source_mutation_batch_immutable(), carlina.validate_source_mutation_batch_command(),
    carlina.validate_source_mutation_batch_final_state(), carlina.validate_source_mutation_batch_initial_publication(),
    carlina.validate_source_mutation_batch_item_insert(), carlina.validate_source_mutation_batch_item_state(),
    carlina.validate_source_mutation_batch_job(), carlina.validate_source_mutation_batch_update();

-- A move answered a repeated request with what became of the first one.
ALTER TABLE carlina.source_mutation_intents DROP COLUMN idempotency_key, DROP COLUMN command_sha256;

-- No worker knows the jobs of a batch any more. The photos it had already come to
-- have jobs of their own, which go on.
UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running'
  AND job.queue = 'source' AND job.kind = 'source.mutation.batch';
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE queue = 'source' AND state IN ('queued', 'waiting', 'running') AND kind = 'source.mutation.batch';
DELETE FROM carlina.domain_recovered_job_kinds WHERE queue = 'source' AND kind = 'source.mutation.batch';
