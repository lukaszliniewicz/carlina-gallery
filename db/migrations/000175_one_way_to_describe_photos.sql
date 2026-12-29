-- The queue describes photos. The way before it had runs, keys and results of its
-- own, which nothing uses any more. Nobody loses what they see today: what models
-- have seen is in photo_descriptions since migration 153, and what people have
-- corrected in photo_corrections.
DROP TABLE carlina.analysis_access_grants, carlina.analysis_access_revocations, carlina.analysis_asset_component_heads,
    carlina.analysis_batch_items, carlina.analysis_batches, carlina.analysis_component_results, carlina.analysis_direct_bindings,
    carlina.analysis_direct_observations, carlina.analysis_run_items, carlina.analysis_run_states, carlina.analysis_runs,
    carlina.analysis_submissions;

DROP FUNCTION carlina.analysis_current_asset_visible(uuid, uuid), carlina.analysis_grant_sources_current(uuid),
    carlina.guard_analysis_access(), carlina.guard_analysis_component_head(), carlina.guard_analysis_head(), carlina.guard_analysis_item_job(),
    carlina.guard_analysis_publication(), carlina.guard_analysis_revocation(), carlina.guard_analysis_snapshot_member(),
    carlina.guard_direct_binding_creation(), carlina.guard_direct_observation_receipt(), carlina.publish_analysis_component_head(),
    carlina.reject_analysis_history_rewrite(), carlina.validate_analysis_access_snapshot(), carlina.validate_analysis_head_publication(),
    carlina.validate_analysis_item_retry_budget(), carlina.validate_analysis_snapshot();

-- Nobody would ever take the jobs that are left.
DELETE FROM carlina.jobs WHERE kind = 'analysis-asset-v1';
