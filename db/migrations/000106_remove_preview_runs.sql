-- Previews of a whole library were prepared by runs with their own plan, items
-- and progress. Nothing starts such a run any more, so everything that recorded
-- one goes. Its triggers sat on seventeen other tables and advanced a counter per
-- library at every change of a photo, a folder or a permission.

DROP TRIGGER revisions_derivative_preparation_execution_visibility_epoch ON carlina.asset_revisions;
DROP TRIGGER assets_derivative_preparation_execution_visibility_epoch ON carlina.assets;
DROP TRIGGER blobs_derivative_preparation_execution_visibility_epoch ON carlina.blobs;
DROP TRIGGER blobs_dprep_exec_purpose ON carlina.blobs;
DROP TRIGGER connector_accounts_derivative_preparation_execution_visibility_ ON carlina.connector_accounts;
DROP TRIGGER connector_credentials_derivative_preparation_execution_visibili ON carlina.connector_credentials;
DROP TRIGGER connector_credentials_dprep_exec_id ON carlina.connector_credentials;
DROP TRIGGER derivative_preparation_operation_immutable_guard ON carlina.derivative_operations;
DROP TRIGGER library_derivative_preparation_execution_member_refresh ON carlina.derivatives;
DROP TRIGGER linked_derivative_preparation_operation_member_guard ON carlina.derivatives;
DROP TRIGGER derivative_preparation_refinement_job_identity_guard ON carlina.jobs;
DROP TRIGGER library_derivative_preparation_execution_job_refresh ON carlina.jobs;
DROP TRIGGER linked_derivative_preparation_job_identity_guard ON carlina.jobs;
DROP TRIGGER linked_derivative_preparation_operation_job_identity_guard ON carlina.jobs;
DROP TRIGGER library_derivative_policy_states_derivative_preparation_executi ON carlina.library_derivative_policy_states;
DROP TRIGGER library_memberships_derivative_preparation_execution_visibility ON carlina.library_memberships;
DROP TRIGGER library_memberships_dprep_exec_id ON carlina.library_memberships;
DROP TRIGGER source_assets_derivative_preparation_execution_visibility_epoch ON carlina.source_assets;
DROP TRIGGER source_bindings_derivative_preparation_execution_visibility_epo ON carlina.source_bindings;
DROP TRIGGER source_grants_derivative_preparation_execution_visibility_epoch ON carlina.source_grants;
DROP TRIGGER source_grants_dprep_exec_id ON carlina.source_grants;
DROP TRIGGER source_materializations_derivative_preparation_execution_visibi ON carlina.source_materializations;
DROP TRIGGER source_materializations_dprep_exec_id ON carlina.source_materializations;
DROP TRIGGER source_objects_derivative_preparation_execution_delete ON carlina.source_objects;
DROP TRIGGER source_objects_derivative_preparation_execution_insert ON carlina.source_objects;
DROP TRIGGER source_objects_derivative_preparation_execution_update ON carlina.source_objects;
DROP TRIGGER source_selection_decisions_derivative_preparation_execution_vis ON carlina.source_selection_decisions;
DROP TRIGGER users_derivative_preparation_execution_visibility_epoch ON carlina.users;

DROP TABLE carlina.library_derivative_preparation_commands,
    carlina.library_derivative_preparation_execution_items,
    carlina.library_derivative_preparation_execution_shards,
    carlina.library_derivative_preparation_execution_states,
    carlina.library_derivative_preparation_execution_visibility_epochs,
    carlina.library_derivative_preparation_jobs,
    carlina.library_derivative_preparation_refinement_items,
    carlina.library_derivative_preparation_refinement_plans,
    carlina.library_derivative_preparation_refinement_shards,
    carlina.library_derivative_preparation_refinement_variants,
    carlina.library_derivative_preparation_runs, carlina.library_derivative_preparation_states,
    carlina.library_derivative_preparation_work_item_variants,
    carlina.library_derivative_preparation_work_items;
DROP FUNCTION carlina.bump_library_derivative_preparation_execution_connector_epoch(),
    carlina.bump_library_derivative_preparation_execution_selection_epoch(),
    carlina.bump_library_derivative_preparation_execution_user_epoch(),
    carlina.bump_library_derivative_preparation_execution_visibility_epoch(),
    carlina.guard_derivative_preparation_operation_immutable(),
    carlina.guard_derivative_preparation_refinement_capture(),
    carlina.guard_derivative_preparation_refinement_item(),
    carlina.guard_derivative_preparation_refinement_job_identity(),
    carlina.guard_derivative_preparation_refinement_plan(),
    carlina.guard_derivative_preparation_refinement_shard(),
    carlina.guard_library_derivative_preparation_classification(),
    carlina.guard_library_derivative_preparation_execution_item_mutation(),
    carlina.guard_library_derivative_preparation_execution_mutation(),
    carlina.guard_library_derivative_preparation_history(),
    carlina.guard_library_derivative_preparation_job(),
    carlina.guard_library_derivative_preparation_run(),
    carlina.guard_library_derivative_preparation_truncate(),
    carlina.guard_library_derivative_preparation_variant(),
    carlina.guard_library_derivative_preparation_work(),
    carlina.guard_library_derivative_preparation_work_update(),
    carlina.guard_linked_derivative_preparation_job_identity(),
    carlina.guard_linked_derivative_preparation_operation_job_identity(),
    carlina.guard_linked_derivative_preparation_operation_member(),
    carlina.guard_single_preview_final_admission(),
    carlina.guard_single_preview_preparation_insert(),
    carlina.has_derivative_preparation_refinement_base_proof(uuid),
    carlina.has_derivative_preparation_refinement_worker_proof(uuid),
    carlina.has_library_derivative_preparation_command_action(uuid, uuid, text),
    carlina.has_library_derivative_preparation_command_proof(uuid, uuid, bigint, bigint),
    carlina.has_library_derivative_preparation_execution_claim_proof(uuid, uuid),
    carlina.has_library_derivative_preparation_execution_new_job_proof(uuid, uuid, uuid),
    carlina.has_library_derivative_preparation_execution_projection_proof(uuid),
    carlina.has_library_derivative_preparation_reconciliation_proof(uuid, uuid, text),
    carlina.has_library_derivative_preparation_worker_proof(uuid, uuid, uuid),
    carlina.publish_library_derivative_preparation_execution_item(),
    carlina.queue_library_derivative_preparation_execution_projection(uuid),
    carlina.refresh_library_derivative_preparation_execution_job(),
    carlina.refresh_library_derivative_preparation_execution_member(),
    carlina.refresh_library_derivative_preparation_execution_operation(uuid),
    carlina.require_library_derivative_preparation_live_actor(uuid, uuid, uuid, character),
    carlina.source_objects_derivative_preparation_execution_dirty(),
    carlina.validate_derivative_preparation_refinement_operation(),
    carlina.validate_derivative_preparation_refinement_plan(),
    carlina.validate_library_derivative_preparation_command(),
    carlina.validate_library_derivative_preparation_run(),
    carlina.validate_library_derivative_preparation_state(),
    carlina.validate_library_derivative_preparation_terminal(),
    carlina.validate_library_derivative_preparation_work_operation();

-- Both were made for the runs; other indexes begin with the same columns.
DROP INDEX carlina.asset_revisions_derivative_preparation_frontier, carlina.derivatives_operation_execution_activity;

-- Automatic search indexing watched that counter. It now asks which photos
-- changed since its last run.
ALTER TABLE carlina.embedding_cpu_maintenance
    DROP COLUMN observed_epoch,
    DROP COLUMN consumed_epoch,
    ADD COLUMN changed_photos bigint NOT NULL DEFAULT 0 CHECK (changed_photos >= 0);

-- No worker knows these jobs any more.
UPDATE carlina.job_attempts AS attempt
SET status = 'cancelled', finished_at = clock_timestamp()
FROM carlina.jobs AS job
WHERE attempt.job_id = job.job_id AND attempt.status = 'running' AND job.queue = 'media'
  AND job.kind IN ('media.derivative_preparation', 'media.derivative_preparation_execution_projection',
    'media.derivative_preparation_refinement', 'media.derivative_backfill');
UPDATE carlina.jobs
SET state = 'cancelled', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
    finished_at = clock_timestamp(), updated_at = clock_timestamp()
WHERE queue = 'media' AND state IN ('queued', 'waiting', 'running')
  AND kind IN ('media.derivative_preparation', 'media.derivative_preparation_execution_projection',
    'media.derivative_preparation_refinement', 'media.derivative_backfill');
