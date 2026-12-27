-- An AI provider is one saved record, in effect at once. Before, it took a
-- revision, a validation and an activation, and its key was in a slot of its own.

ALTER TABLE carlina.settings
    ADD COLUMN version bigint NOT NULL DEFAULT 1 CHECK (version > 0);
COMMENT ON COLUMN carlina.settings.version IS
    'Grows with every save, so that a process can tell whether what it has read is still current';

CREATE TABLE carlina.ai_provider_credentials (
    provider_key text PRIMARY KEY CHECK (provider_key ~ '^[a-z][a-z0-9._-]{0,99}$'),
    nonce bytea,
    ciphertext bytea,
    CONSTRAINT ai_provider_credentials_envelope_shape CHECK ((nonce IS NULL) = (ciphertext IS NULL))
);
COMMENT ON TABLE carlina.ai_provider_credentials IS
    'The encrypted key of each AI provider that needs one; empty when the encryption key was lost and the key has to be entered again';

ALTER TABLE carlina.installation
    DROP COLUMN embedding_manifest_generation,
    DROP COLUMN embedding_manifest_digest,
    DROP COLUMN runtime_configuration_revision_id,
    DROP COLUMN runtime_configuration_activation_generation,
    DROP COLUMN runtime_configuration_digest,
    DROP COLUMN runtime_configuration_definition_set_digest;

DROP TABLE carlina.runtime_configuration_activations, carlina.runtime_configuration_validations,
    carlina.runtime_configuration_revisions, carlina.runtime_revision_secret_materials,
    carlina.runtime_secret_slots, carlina.runtime_secret_materials;
DROP FUNCTION carlina.enforce_runtime_revision_secret_material_set_digest(),
    carlina.enforce_runtime_secret_material_immutability(),
    carlina.enforce_runtime_secret_slot_mutation(),
    carlina.reject_runtime_configuration_activation_mutation(),
    carlina.reject_runtime_configuration_revision_mutation(),
    carlina.reject_runtime_configuration_validation_mutation(),
    carlina.reject_runtime_revision_secret_material_mutation();

-- A provider has to be connected again. Its vectors stay and count again then.
UPDATE carlina.embedding_spaces SET state = 'retired';
UPDATE carlina.embedding_provider_profiles SET state = 'disabled';
