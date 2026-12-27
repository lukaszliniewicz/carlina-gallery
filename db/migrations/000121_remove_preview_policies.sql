-- A library chose the sizes, formats and quality of its pictures with a policy.
-- Now every photo gets the same three previews.

DROP VIEW carlina.library_derivative_policy_executable_current, carlina.library_derivative_policy_current;
DROP TRIGGER libraries_derivative_policy_mirror_valid ON carlina.libraries;
ALTER TABLE carlina.libraries DROP COLUMN derivative_policy_id;
DROP TABLE carlina.library_derivative_policy_states, carlina.library_derivative_policy_bindings,
    carlina.derivative_variants, carlina.derivative_recipes, carlina.derivative_formats,
    carlina.derivative_policy_v2_definitions, carlina.derivative_policy_v3_definitions, carlina.derivative_policies;
DROP FUNCTION carlina.guard_library_derivative_policy_state_rewrite(),
    carlina.reject_derivative_definition_mutation(),
    carlina.reject_library_derivative_policy_binding_rewrite(),
    carlina.reject_library_derivative_policy_binding_truncate(),
    carlina.require_executable_derivative_policy_binding(uuid, uuid, bigint, uuid, character),
    carlina.validate_library_derivative_policy_activation_binding(),
    carlina.validate_library_derivative_policy_head(),
    carlina.validate_library_derivative_policy_initial_binding();
