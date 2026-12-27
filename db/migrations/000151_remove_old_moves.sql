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
