-- Migration 17 recorded the immutable maximum_quality v1 root with a digest
-- that did not match its documented canonical definition. The migration is
-- already released, so repair that one known row forward after proving the
-- exact predecessor ledger and policy shape. The surrounding transaction
-- restores the immutable trigger automatically if any assertion fails.
DO $$
DECLARE
    predecessor_checksum text;
    policy_count bigint;
    recipe_count bigint;
    format_count bigint;
    variant_count bigint;
BEGIN
    SELECT btrim(checksum) INTO predecessor_checksum
    FROM carlina.schema_migrations
    WHERE version = 17 AND name = 'derivative_onboarding_presets';

    IF predecessor_checksum IS DISTINCT FROM
        'b768e4017d91d8bcd1bceba22cc78065a13bc57594885b90bcafec8849101c2a' THEN
        RAISE EXCEPTION 'migration 18 requires the exact migration 17 predecessor'
            USING ERRCODE = '55000';
    END IF;

    SELECT count(*) INTO policy_count
    FROM carlina.derivative_policies
    WHERE policy_id = 'ca710103-0000-4000-8000-000000000001'::uuid
      AND policy_key = 'maximum_quality'
      AND version = 1
      AND name = 'Maximum quality'
      AND definition_digest =
          '3805b062da4f1f7e0d06f5c722979b2657d238a3be2800d4a064882b60a990e9';

    SELECT count(*) INTO recipe_count
    FROM carlina.derivative_recipes
    WHERE policy_id = 'ca710103-0000-4000-8000-000000000001'::uuid;

    SELECT count(*) INTO format_count
    FROM carlina.derivative_formats
    WHERE policy_id = 'ca710103-0000-4000-8000-000000000001'::uuid;

    SELECT count(*) INTO variant_count
    FROM carlina.derivative_variants
    WHERE policy_id = 'ca710103-0000-4000-8000-000000000001'::uuid;

    IF policy_count <> 1 OR recipe_count <> 7 OR format_count <> 3 OR variant_count <> 21 THEN
        RAISE EXCEPTION 'migration 18 found an unexpected maximum-quality policy shape'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER derivative_policies_immutable ON carlina.derivative_policies;

DO $$
DECLARE
    updated_rows bigint;
BEGIN
    UPDATE carlina.derivative_policies
    SET definition_digest =
        'b088f6b7a318957bec373eadd5f67d31709c4c250bd3ee72f892b28a0b6270ea'
    WHERE policy_id = 'ca710103-0000-4000-8000-000000000001'::uuid
      AND policy_key = 'maximum_quality'
      AND version = 1
      AND name = 'Maximum quality'
      AND definition_digest =
          '3805b062da4f1f7e0d06f5c722979b2657d238a3be2800d4a064882b60a990e9';

    GET DIAGNOSTICS updated_rows = ROW_COUNT;
    IF updated_rows <> 1 THEN
        RAISE EXCEPTION 'migration 18 did not repair exactly one policy root'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

CREATE TRIGGER derivative_policies_immutable
    BEFORE UPDATE OR DELETE ON carlina.derivative_policies
    FOR EACH ROW EXECUTE FUNCTION carlina.reject_derivative_definition_mutation();
