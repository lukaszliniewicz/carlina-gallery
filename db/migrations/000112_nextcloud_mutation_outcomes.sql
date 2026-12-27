-- A trash or restore in Nextcloud ends when Nextcloud has refused it, or when a
-- look shows no effect although the request is too old to still have one. The
-- person learns which of these it was.
ALTER TABLE carlina.asset_lifecycle_events
    DROP CONSTRAINT asset_lifecycle_events_failure_code,
    ADD CONSTRAINT asset_lifecycle_events_failure_code CHECK (
        failure_code IS NULL OR failure_code IN (
            'source.authority_lost', 'source.execution_failed', 'source.cancelled',
            'source.refused', 'source.busy', 'source.outcome_unknown'
        )
    );

-- nextcloud_mutation_remote_shape already says which times belong to which state.
CREATE OR REPLACE FUNCTION carlina.validate_nextcloud_mutation_remote_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'not_sent' OR NEW.generation <> 0 THEN
            RAISE EXCEPTION 'nextcloud mutation remote state must initialize not_sent' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.mutation_id <> OLD.mutation_id OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'nextcloud remote state requires one CAS generation step' USING ERRCODE = '23514';
    END IF;
    IF OLD.state = 'not_sent' AND NEW.state = 'request_started' AND EXISTS (
        SELECT FROM carlina.jobs AS job
        JOIN carlina.job_attempts AS attempt
          ON attempt.job_id = job.job_id AND attempt.attempt_number = NEW.request_started_attempt
         AND attempt.lease_token = NEW.request_started_lease_token AND attempt.status = 'running'
        WHERE job.job_id = NEW.request_started_job_id AND job.queue = 'source' AND job.kind = 'source.mutation'
          AND job.idempotency_key = 'source.mutation.' || NEW.mutation_id::text
          AND job.state = 'running' AND job.lease_token = NEW.request_started_lease_token
    ) THEN
        RETURN NEW;
    END IF;
    -- Nextcloud refused the request. Only the attempt that sent it can know that.
    IF OLD.state = 'request_started' AND NEW.state = 'not_sent' AND EXISTS (
        SELECT FROM carlina.jobs AS job
        WHERE job.job_id = OLD.request_started_job_id AND job.state = 'running'
          AND job.lease_token = OLD.request_started_lease_token
    ) THEN
        RETURN NEW;
    END IF;
    IF OLD.state IN ('request_started', 'reconcile_required')
       AND NEW.request_started_at = OLD.request_started_at
       AND NEW.request_started_job_id = OLD.request_started_job_id
       AND NEW.request_started_attempt = OLD.request_started_attempt
       AND NEW.request_started_lease_token = OLD.request_started_lease_token
       AND (
           NEW.state IN ('reconcile_required', 'verified')
           -- A younger request may still take effect.
           OR (NEW.state IN ('not_applied', 'given_up')
               AND NEW.request_started_at <= clock_timestamp() - interval '10 minutes')
           -- Without the account nobody can ask any more.
           OR (NEW.state = 'given_up' AND EXISTS (
               SELECT FROM carlina.nextcloud_mutation_targets AS target
               JOIN carlina.connector_accounts AS account
                 ON account.connector_account_id = target.connector_account_id
               WHERE target.mutation_id = NEW.mutation_id AND account.state = 'revoked'
           ))
       ) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'nextcloud remote state transition is invalid or rewinds remote truth' USING ERRCODE = '23514';
END;
$$;
