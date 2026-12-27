-- What an administrator edits in the web interface: one record per topic, in
-- effect as soon as it is saved.
CREATE TABLE carlina.settings (
    topic text PRIMARY KEY CHECK (topic ~ '^[a-z][a-z_]{0,31}$'),
    value jsonb NOT NULL CHECK (jsonb_typeof(value) = 'object'),
    updated_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    updated_by uuid REFERENCES carlina.users (user_id) ON DELETE SET NULL
);

-- The map is one of these records. It needed five tables before.
DROP TRIGGER map_runtime_audit_append_guard ON carlina.audit_events;
DROP TABLE carlina.map_runtime_head, carlina.map_runtime_activations, carlina.map_runtime_commands,
    carlina.map_runtime_validations, carlina.map_runtime_documents;
DROP FUNCTION carlina.reject_map_runtime_mutation(), carlina.reject_map_runtime_truncate(),
    carlina.guard_map_runtime_audit_append(), carlina.guard_map_runtime_head(),
    carlina.validate_map_runtime_document(), carlina.validate_map_runtime_validation(),
    carlina.validate_map_runtime_command(), carlina.validate_map_runtime_activation(),
    carlina.require_map_runtime_admin_audit(bigint, uuid, uuid, text, uuid),
    carlina.map_runtime_validation_digest_v1(character, text, character, text),
    carlina.map_runtime_document_digest_v1, carlina.map_runtime_https_attribution_url_v1(text);
