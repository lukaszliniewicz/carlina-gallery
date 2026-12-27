-- Independent processing scopes never change general source visibility.
CREATE TABLE carlina.source_processing_policies (
    policy_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE,
    purpose text NOT NULL CHECK (purpose IN ('embedding', 'visual_analysis')),
    version integer NOT NULL CHECK (version > 0),
    definition jsonb NOT NULL CHECK (jsonb_typeof(definition) = 'object' AND octet_length(definition::text) <= 262144),
    definition_digest character(64) NOT NULL CHECK (definition_digest ~ '^[0-9a-f]{64}$'),
    created_by uuid NOT NULL REFERENCES carlina.users(user_id),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(source_binding_id, purpose, version),
    UNIQUE(source_binding_id, purpose, definition_digest),
    UNIQUE(policy_id, source_binding_id, purpose)
);
CREATE TRIGGER source_processing_policies_immutable
    BEFORE UPDATE OR DELETE ON carlina.source_processing_policies
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_source_selection_mutation();

CREATE TABLE carlina.source_processing_bindings (
    source_binding_id uuid NOT NULL REFERENCES carlina.source_bindings(source_binding_id) ON DELETE CASCADE,
    purpose text NOT NULL CHECK (purpose IN ('embedding', 'visual_analysis')),
    active_policy_id uuid,
    generation bigint NOT NULL CHECK (generation >= 1),
    activated_by uuid NOT NULL REFERENCES carlina.users(user_id),
    activated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(source_binding_id, purpose),
    FOREIGN KEY(active_policy_id, source_binding_id, purpose)
        REFERENCES carlina.source_processing_policies(policy_id, source_binding_id, purpose)
);
CREATE FUNCTION carlina.guard_source_processing_head()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF pg_trigger_depth() > 1 THEN RETURN OLD; END IF;
        RAISE EXCEPTION 'processing selection heads must be reset by advancing generation' USING ERRCODE = '55000';
    ELSIF TG_OP = 'INSERT' THEN
        IF NEW.generation <> 1 THEN
            RAISE EXCEPTION 'processing selection initial generation must be one' USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.source_binding_id IS DISTINCT FROM OLD.source_binding_id
        OR NEW.purpose IS DISTINCT FROM OLD.purpose
        OR NEW.generation <> OLD.generation + 1 THEN
        RAISE EXCEPTION 'processing selection generation must advance by one' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER source_processing_bindings_generation
    BEFORE INSERT OR UPDATE OR DELETE ON carlina.source_processing_bindings
    FOR EACH ROW EXECUTE FUNCTION carlina.guard_source_processing_head();
COMMENT ON TABLE carlina.source_processing_policies IS 'Immutable root-relative processing rules, evaluated on demand without a per-object decision matrix.';
COMMENT ON TABLE carlina.source_processing_bindings IS 'Independent processing purpose heads. Missing means follow general inclusion at generation zero; reset retains and advances the head.';
