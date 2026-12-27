package catalog

import "github.com/lukaszliniewicz/carlina-gallery/internal/access"

// The caller supplies a bounded inventory of blob IDs. Correlated witnesses
// stop at existence; no per-blob history aggregate or global exact count runs.
const derivativeReclaimCandidatesSQL = `
SELECT jsonb_build_object(
 'BlobID',blob.blob_id,'StoreID',blob.store_id,'Key',blob.object_key,
 'SHA256',blob.sha256,'Bytes',blob.byte_length,'MediaType',blob.media_type,
 'FormatKey',format.format_key,'Extension',format.file_extension,
 'AssetID',asset.asset_id,'DerivativeID',derivative.derivative_id,
 'SourceBindingID',COALESCE(attached.source_binding_id::text,''),
 'SourceAttachmentGeneration',asset.source_attachment_generation,
 'CurrentRevisionID',asset.current_revision_id,'CurrentFocalRevision',asset.focal_revision,
 'CurrentBindingID',binding.binding_id,'CurrentBindingGeneration',binding.generation,
 'Source',to_jsonb(derivative),'Replacement',replacement.derivative_snapshot,
 'ReplacementDerivativeID',replacement.derivative_id,'ReplacementBlobID',replacement.blob_id,
 'ReplacementKey',replacement.object_key,'ReplacementSHA256',replacement.sha256,
 'ReplacementBytes',replacement.byte_length,'ReplacementMediaType',replacement.media_type,
 'ReplacementFormatKey',replacement.format_key,'ReplacementExtension',replacement.file_extension
)
FROM carlina.blobs blob
JOIN carlina.stores store ON store.store_id=blob.store_id AND store.state='active' AND store.backend_key=$2
JOIN carlina.libraries library ON library.library_id=blob.library_id AND library.derivative_store_id=store.store_id
JOIN carlina.derivatives derivative ON derivative.blob_id=blob.blob_id AND derivative.library_id=blob.library_id AND derivative.completed_at IS NOT NULL
JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id
JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
JOIN carlina.derivative_formats format ON format.format_id=variant.format_id AND format.policy_id=variant.policy_id AND format.media_type=blob.media_type
JOIN carlina.assets asset ON asset.asset_id=derivative.asset_id AND asset.library_id=derivative.library_id AND asset.state='active'
JOIN carlina.asset_revisions current_revision ON current_revision.revision_id=asset.current_revision_id AND current_revision.asset_id=asset.asset_id AND current_revision.library_id=asset.library_id AND current_revision.state='ready'
JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=current_revision.blob_id AND current_revision_blob.library_id=asset.library_id AND current_revision_blob.state='available'
JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=asset.library_id
LEFT JOIN carlina.source_assets attached ON attached.asset_id=asset.asset_id AND attached.library_id=asset.library_id
JOIN LATERAL (
 SELECT output.derivative_id, output_blob.blob_id,output_blob.object_key,output_blob.sha256,
  output_blob.byte_length,output_blob.media_type,output_format.format_key,output_format.file_extension,to_jsonb(output) derivative_snapshot
 FROM carlina.derivatives output
 JOIN carlina.derivative_variants output_variant ON output_variant.variant_id=output.variant_id AND output_variant.policy_id=binding.policy_id
 JOIN carlina.derivative_recipes output_recipe ON output_recipe.recipe_id=output_variant.recipe_id AND output_recipe.policy_id=output_variant.policy_id AND output_recipe.recipe_key=recipe.recipe_key
 JOIN carlina.derivative_formats output_format ON output_format.format_id=output_variant.format_id AND output_format.policy_id=output_variant.policy_id AND output_format.format_key=format.format_key
 JOIN carlina.blobs output_blob ON output_blob.blob_id=output.blob_id AND output_blob.library_id=output.library_id
  AND output_blob.store_id=store.store_id AND output_blob.state='available' AND output_blob.purpose='derivative'
  AND output_blob.byte_length BETWEEN 1 AND 67108864 AND output_blob.media_type=blob.media_type AND output_blob.media_type=output_format.media_type
 WHERE output.asset_id=asset.asset_id AND output.library_id=asset.library_id AND output.revision_id=asset.current_revision_id
  AND output.source_focal_revision=asset.focal_revision AND output.completed_at IS NOT NULL
  AND output.derivative_policy_binding_id=binding.binding_id AND output.derivative_policy_binding_generation=binding.generation
  AND output_variant.generator_contract=variant.generator_contract AND output_blob.blob_id<>blob.blob_id
 ORDER BY output.generation DESC,output.completed_at DESC,output.derivative_id LIMIT 1
) replacement ON TRUE
WHERE blob.library_id=$1::uuid AND blob.blob_id=ANY($3::uuid[]) AND blob.state=$4
 AND blob.purpose='derivative' AND blob.byte_length BETWEEN 1 AND 67108864
 AND derivative.derivative_policy_binding_id IS NOT NULL AND derivative.derivative_policy_binding_generation IS NOT NULL
 AND (derivative.revision_id<>asset.current_revision_id OR derivative.source_focal_revision<>asset.focal_revision
  OR derivative.derivative_policy_binding_id<>binding.binding_id OR derivative.derivative_policy_binding_generation<>binding.generation)
 AND NOT EXISTS(SELECT 1 FROM carlina.derivatives other WHERE other.blob_id=blob.blob_id AND other.derivative_id<>derivative.derivative_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.blobs alias WHERE alias.object_key=blob.object_key AND alias.store_id<>blob.store_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.asset_revisions revision_reference WHERE revision_reference.blob_id=blob.blob_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.source_materializations materialization_reference WHERE materialization_reference.cache_blob_id=blob.blob_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.deep_zoom_tiles tile_reference WHERE tile_reference.blob_id=blob.blob_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.derivative_operations operation_reference WHERE operation_reference.source_blob_id=blob.blob_id)
 AND NOT EXISTS(SELECT 1 FROM carlina.analysis_run_items input JOIN carlina.jobs job ON job.job_id=input.job_id
  WHERE input.derivative_id=derivative.derivative_id AND job.state IN ('queued','waiting','running'))
 AND NOT EXISTS(SELECT 1 FROM carlina.review_pregeneration_claims claim
  WHERE claim.derivative_id=derivative.derivative_id AND claim.expires_at>clock_timestamp())
 AND NOT EXISTS(
  SELECT 1 FROM carlina.embedding_run_items input JOIN carlina.embedding_runs run ON run.run_id=input.run_id
  JOIN carlina.embedding_spaces space ON space.space_id=run.space_id
  WHERE input.library_id=blob.library_id AND input.asset_id=asset.asset_id AND input.revision_id=derivative.revision_id
   AND input.state IN ('pending','queued','waiting','running') AND run.state IN ('building','cancel_requested')
   AND ((input.input_sha256=blob.sha256 AND input.input_byte_length=blob.byte_length)
    OR (input.input_sha256 IS NULL AND run.derivative_policy_binding_id=derivative.derivative_policy_binding_id
     AND run.derivative_policy_binding_generation=derivative.derivative_policy_binding_generation
     AND space.input_recipe_key=recipe.recipe_key AND space.input_format_key=format.format_key))
 )
 AND NOT EXISTS(
  SELECT 1 FROM carlina.library_derivative_preparation_work_items work
  JOIN carlina.library_derivative_preparation_runs run ON run.run_id=work.run_id
  WHERE work.library_id=blob.library_id AND work.asset_id=asset.asset_id AND work.revision_id=derivative.revision_id
   AND work.focal_revision=derivative.source_focal_revision
   AND run.derivative_policy_binding_id=derivative.derivative_policy_binding_id
   AND run.derivative_policy_binding_generation=derivative.derivative_policy_binding_generation
   AND (run.state IN ('queued','freezing','scheduling','cancel_requested','dead') OR EXISTS(
    SELECT 1 FROM carlina.library_derivative_preparation_refinement_plans plan WHERE plan.run_id=run.run_id AND plan.phase IN ('capturing','preparing','dead')))
   AND (EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_work_item_variants target WHERE target.run_id=work.run_id AND target.work_ordinal=work.ordinal AND target.variant_id=derivative.variant_id)
    OR EXISTS(SELECT 1 FROM carlina.library_derivative_preparation_refinement_variants target WHERE target.run_id=work.run_id AND target.work_ordinal=work.ordinal AND target.variant_id=derivative.variant_id))
 )
 AND ` + access.CurrentAssetSourceVisibilitySQL + `
ORDER BY blob.created_at,blob.blob_id`

const derivativeReclaimBusySQL = `SELECT EXISTS(
 SELECT 1 FROM carlina.derivatives derivative JOIN carlina.jobs job ON job.job_id=derivative.job_id
 WHERE derivative.library_id=$1::uuid AND job.state IN ('queued','waiting','running')
 UNION ALL
 SELECT 1 FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id
 WHERE operation.library_id=$1::uuid AND job.state IN ('queued','waiting','running')
)`
