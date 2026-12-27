-- Candidate decisions are prepared under the old policy. Only complete current
-- inventory coverage permits the atomic selection/authority switch.
CREATE TABLE carlina.source_selection_activation_work (
    work_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE,
    policy_id uuid NOT NULL,
    previous_policy_id uuid NOT NULL,
    expected_selection_generation bigint NOT NULL CHECK (expected_selection_generation > 0),
    expected_authority_revision bigint NOT NULL CHECK (expected_authority_revision > 0),
    actor_user_id uuid NOT NULL REFERENCES carlina.users(user_id),
    actor_session_id uuid NOT NULL,
    request_id text NOT NULL CHECK (octet_length(request_id) BETWEEN 1 AND 200),
    state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','cleaning','completed','cancelled','failed')),
    cursor_source_object_id uuid,
    sequence bigint NOT NULL DEFAULT 1 CHECK (sequence > 0),
    checks_completed bigint NOT NULL DEFAULT 0 CHECK (checks_completed >= 0),
    passes integer NOT NULL DEFAULT 1 CHECK (passes > 0),
    job_id uuid NOT NULL UNIQUE REFERENCES carlina.jobs(job_id),
    evaluation jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(evaluation)='object'),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    completed_at timestamptz,
    failure_code text CHECK (failure_code IS NULL OR failure_code ~ '^[a-z][a-z0-9._-]{0,99}$'),
    FOREIGN KEY (policy_id,source_binding_id) REFERENCES carlina.source_selection_policies(policy_id,source_binding_id),
    FOREIGN KEY (previous_policy_id,source_binding_id) REFERENCES carlina.source_selection_policies(policy_id,source_binding_id),
    CHECK ((state IN ('queued','running','cleaning') AND completed_at IS NULL AND failure_code IS NULL)
       OR (state IN ('completed','cancelled') AND completed_at IS NOT NULL AND failure_code IS NULL)
       OR (state='failed' AND completed_at IS NOT NULL AND failure_code IS NOT NULL))
);
CREATE UNIQUE INDEX source_selection_activation_one_pending
    ON carlina.source_selection_activation_work(source_binding_id)
    WHERE state IN ('queued','running','cleaning');
CREATE INDEX source_selection_activation_binding_created
    ON carlina.source_selection_activation_work(source_binding_id,created_at DESC,work_id DESC);
CREATE INDEX source_objects_selection_activation_frontier
    ON carlina.source_objects(source_binding_id,source_object_id)
    WHERE state='active' AND mutation_state='active';

-- Resumption may advance progress but cannot reinterpret the requested intent.
CREATE FUNCTION carlina.guard_source_selection_activation_intent()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF ROW(NEW.work_id,NEW.source_binding_id,NEW.policy_id,NEW.previous_policy_id,
           NEW.expected_selection_generation,NEW.expected_authority_revision,
           NEW.actor_user_id,NEW.actor_session_id,NEW.request_id,NEW.created_at)
       IS DISTINCT FROM
       ROW(OLD.work_id,OLD.source_binding_id,OLD.policy_id,OLD.previous_policy_id,
           OLD.expected_selection_generation,OLD.expected_authority_revision,
           OLD.actor_user_id,OLD.actor_session_id,OLD.request_id,OLD.created_at) THEN
        RAISE EXCEPTION 'source selection activation intent is immutable' USING ERRCODE='55000';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER source_selection_activation_intent_immutable
    BEFORE UPDATE ON carlina.source_selection_activation_work
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_source_selection_activation_intent();
