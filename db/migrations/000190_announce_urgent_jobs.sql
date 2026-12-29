-- The workers look for jobs every two seconds, and an opened photo needs up to three
-- looks: at its preview, at its original and at the preview again. So the database tells
-- them of a job that somebody waits for. 850 is PriorityNext of package previews.
CREATE FUNCTION carlina.announce_urgent_job() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('carlina_jobs', NEW.queue);
    RETURN NULL;
END
$$;

CREATE TRIGGER jobs_announce_urgent AFTER INSERT OR UPDATE OF state, priority, available_at ON carlina.jobs
    FOR EACH ROW WHEN (NEW.state = 'queued' AND NEW.priority >= 850 AND NEW.available_at <= clock_timestamp())
    EXECUTE FUNCTION carlina.announce_urgent_job();
