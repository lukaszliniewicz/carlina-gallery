-- Availability events survive coalescing with a live newest-first cursor.
-- These counters are scheduling hints, never source or policy authority.
CREATE TABLE carlina.library_background_pregeneration_wakes (
    library_id uuid PRIMARY KEY REFERENCES carlina.libraries(library_id) ON DELETE CASCADE,
    generation bigint NOT NULL DEFAULT 0 CHECK(generation >= 0)
);

ALTER TABLE carlina.library_background_pregeneration_jobs
    ADD COLUMN wake_generation bigint NOT NULL DEFAULT 0 CHECK(wake_generation >= 0);

CREATE FUNCTION carlina.guard_background_pregeneration_wake_generation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.wake_generation IS DISTINCT FROM OLD.wake_generation THEN
        RAISE EXCEPTION 'background pregeneration captured wake generation is immutable' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER library_background_pregeneration_jobs_wake_generation_guard
    BEFORE UPDATE ON carlina.library_background_pregeneration_jobs
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_background_pregeneration_wake_generation();
