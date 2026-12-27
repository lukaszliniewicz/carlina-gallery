package search

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// A root producer performs no inference. It uses the durable validated runtime
// head, captured under the same installation lock as activation/definition sync.
const sharedFactRuntimeSQL = `(installation.runtime_configuration_activation_generation=0 OR (
 installation.embedding_manifest_generation=installation.runtime_configuration_activation_generation
 AND installation.embedding_manifest_digest=installation.runtime_configuration_definition_set_digest
 AND EXISTS(SELECT 1 FROM carlina.runtime_configuration_activations activation
 JOIN carlina.runtime_configuration_validations validation ON validation.validation_id=activation.validation_id
 AND validation.revision_id=activation.revision_id AND validation.revision_digest=activation.revision_digest
 AND validation.secret_material_set_digest=activation.secret_material_set_digest
 AND validation.definition_set_digest=activation.definition_set_digest
 WHERE activation.activation_generation=installation.runtime_configuration_activation_generation
 AND activation.revision_id=installation.runtime_configuration_revision_id
 AND activation.revision_digest=installation.runtime_configuration_digest
 AND activation.definition_set_digest=installation.runtime_configuration_definition_set_digest
 AND activation.validation_status='ok' AND validation.status='ok'
 AND validation.adapter_build IS NOT NULL AND length(btrim(validation.adapter_build))>0)))`

type sharedFactRuntime struct {
	Generation   int64
	ConfigDigest string
	Usable       bool
}

func lockSharedFactLibraryTx(ctx context.Context, tx pgx.Tx, runID string) error {
	var libraryID string
	if err := tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.embedding_runs WHERE run_id=$1::uuid`, runID).Scan(&libraryID); errors.Is(err, pgx.ErrNoRows) {
		return ErrRunFenced
	} else if err != nil {
		return err
	}
	return lockCPUMaintenanceLibraryTx(ctx, tx, libraryID)
}

func lockSharedFactRuntimeTx(ctx context.Context, tx pgx.Tx, runID string) (sharedFactRuntime, error) {
	var runtime sharedFactRuntime
	err := tx.QueryRow(ctx, `SELECT installation.runtime_configuration_activation_generation,provider.config_digest,
 provider.state='active' AND space.state='active' AND `+sharedFactRuntimeSQL+`
 FROM carlina.embedding_runs run JOIN carlina.embedding_spaces space ON space.space_id=run.space_id
 JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 CROSS JOIN carlina.installation installation WHERE run.run_id=$1::uuid AND installation.singleton
 FOR SHARE OF provider,space`, runID).Scan(&runtime.Generation, &runtime.ConfigDigest, &runtime.Usable)
	if errors.Is(err, pgx.ErrNoRows) {
		return runtime, ErrRunFenced
	}
	return runtime, err
}

func requireBuildLeaseTx(ctx context.Context, tx pgx.Tx, lease jobs.Lease, payload RunPayload) error {
	var live bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.jobs WHERE job_id=$1::uuid
 AND queue='embedding' AND kind='embedding.run_build' AND state='running' AND lease_owner=$2
 AND lease_token=$3::uuid AND lease_expires_at>clock_timestamp() AND cancel_requested_at IS NULL
 AND payload->>'run_id'=$4 AND payload->>'generation_token'=$5)`, lease.JobID, lease.WorkerID, lease.Token, payload.RunID, payload.GenerationToken).Scan(&live)
	if err != nil {
		return err
	}
	if !live {
		return jobs.ErrLeaseLost
	}
	return nil
}

type expansionFact struct {
	AssetID, RevisionID       string
	Eligible, SourceBound     bool
	FactID, DonorRunID, SHA   string
	ByteLength, FocalRevision int64
}

// Lock assets in deterministic order and evaluate managed eligibility/visibility
// set-wise. Source folder/purpose rules still use the existing Go matcher.
func loadExpansionFactsTx(ctx context.Context, tx pgx.Tx, run managedRun, targets []expansionAsset, recipe, format string) (map[string]expansionFact, error) {
	ids := make([]string, 0, len(targets))
	for _, t := range targets {
		ids = append(ids, t.AssetID)
	}
	rows, err := tx.Query(ctx, `SELECT asset_id FROM carlina.assets WHERE library_id=$1::uuid AND asset_id=ANY($2::uuid[]) ORDER BY asset_id FOR SHARE`, run.LibraryID, ids)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, `SELECT item.asset_id::text,item.revision_id::text,item.processing_source_binding_id IS NOT NULL,
 (asset.current_revision_id=item.revision_id AND asset.state='active' AND revision.state='ready'
 AND asset.source_attachment_generation=item.source_attachment_generation
 AND `+access.CurrentAssetSourceVisibilitySQL+`
 AND (item.processing_source_binding_id IS NOT NULL OR (run.allow_managed AND item.source_attachment_generation=0
 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets attached WHERE attached.asset_id=item.asset_id AND attached.library_id=item.library_id)))
 AND (NOT (run.disclosure_approved OR provider.requires_disclosure) OR EXISTS(SELECT 1 FROM carlina.users actor
 JOIN carlina.library_memberships manager ON manager.user_id=actor.user_id AND manager.library_id=run.library_id
 WHERE actor.user_id=run.created_by AND actor.state='active' AND manager.state='active' AND manager.role IN('owner','manager')))),
 COALESCE(donor.fact_id::text,''),COALESCE(donor.run_id::text,''),COALESCE(input.sha256,''),COALESCE(input.byte_length,0),asset.focal_revision
 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id
 JOIN carlina.embedding_spaces space ON space.space_id=run.space_id
 JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 JOIN carlina.assets asset ON asset.asset_id=item.asset_id AND asset.library_id=item.library_id
 JOIN carlina.asset_revisions revision ON revision.revision_id=item.revision_id AND revision.asset_id=item.asset_id AND revision.library_id=item.library_id
 JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
 LEFT JOIN LATERAL (
 SELECT blob.sha256,blob.byte_length FROM carlina.derivatives derivative
 JOIN carlina.blobs blob ON blob.blob_id=derivative.blob_id AND blob.library_id=derivative.library_id AND blob.purpose='derivative' AND blob.state='available'
 JOIN carlina.stores store ON store.store_id=blob.store_id AND store.state IN('active','read_only')
 JOIN carlina.derivative_variants variant ON variant.variant_id=derivative.variant_id
 JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
 JOIN carlina.derivative_formats format ON format.format_id=variant.format_id AND format.policy_id=variant.policy_id
 WHERE derivative.asset_id=item.asset_id AND derivative.revision_id=item.revision_id AND derivative.library_id=item.library_id
 AND derivative.source_focal_revision=asset.focal_revision AND variant.policy_id=run.derivative_policy_id
 AND derivative.derivative_policy_binding_id=run.derivative_policy_binding_id
 AND derivative.derivative_policy_binding_generation=run.derivative_policy_binding_generation
 AND recipe.recipe_key=$3 AND format.format_key=$4 AND blob.media_type='image/jpeg'
 ORDER BY derivative.generation DESC,derivative.completed_at DESC LIMIT 1) input ON true
 LEFT JOIN LATERAL (
 SELECT member.fact_id,member.run_id FROM carlina.asset_embeddings member
 JOIN carlina.embedding_runs ready ON ready.run_id=member.run_id AND ready.state IN('ready','ready_partial')
 WHERE member.library_id=item.library_id AND member.space_id=item.space_id AND member.asset_id=item.asset_id
 AND member.revision_id=item.revision_id AND member.input_sha256=input.sha256 AND member.input_byte_length=input.byte_length
 AND member.run_id<>item.run_id ORDER BY ready.generation DESC,member.run_id DESC LIMIT 1) donor ON true
 WHERE item.run_id=$1::uuid AND item.asset_id=ANY($2::uuid[]) AND item.state='pending' ORDER BY item.asset_id`, run.ID, ids, recipe, format)
	if err != nil {
		return nil, fmt.Errorf("load shared embedding candidates: %w", err)
	}
	facts := make(map[string]expansionFact, len(targets))
	for rows.Next() {
		var f expansionFact
		if err := rows.Scan(&f.AssetID, &f.RevisionID, &f.SourceBound, &f.Eligible, &f.FactID, &f.DonorRunID, &f.SHA, &f.ByteLength, &f.FocalRevision); err != nil {
			rows.Close()
			return nil, err
		}
		facts[f.AssetID] = f
	}
	err = rows.Err()
	rows.Close()
	return facts, err
}

func publishExpansionFactsTx(ctx context.Context, tx pgx.Tx, run managedRun, lease jobs.Lease, runtime sharedFactRuntime, facts []expansionFact) (int, error) {
	if len(facts) == 0 {
		return 0, nil
	}
	ids := make([]string, 0, len(facts))
	factIDs := make([]string, 0, len(facts))
	donors := make([]string, 0, len(facts))
	shas := make([]string, 0, len(facts))
	lengths := make([]int64, 0, len(facts))
	focals := make([]int64, 0, len(facts))
	for _, f := range facts {
		ids = append(ids, f.AssetID)
		factIDs = append(factIDs, f.FactID)
		donors = append(donors, f.DonorRunID)
		shas = append(shas, f.SHA)
		lengths = append(lengths, f.ByteLength)
		focals = append(focals, f.FocalRevision)
	}
	// Re-read current visibility/derivative metadata immediately before the batch.
	// Source-purpose heads and assets remain locked through publication.
	var recipe, format string
	if err := tx.QueryRow(ctx, `SELECT input_recipe_key,input_format_key FROM carlina.embedding_spaces WHERE space_id=$1::uuid`, run.SpaceID).Scan(&recipe, &format); err != nil {
		return 0, err
	}
	targets := make([]expansionAsset, 0, len(facts))
	for _, f := range facts {
		targets = append(targets, expansionAsset{AssetID: f.AssetID, RevisionID: f.RevisionID})
	}
	current, err := loadExpansionFactsTx(ctx, tx, run, targets, recipe, format)
	if err != nil {
		return 0, err
	}
	for _, f := range facts {
		if now, ok := current[f.AssetID]; !ok || !now.Eligible || now.FactID != f.FactID || now.DonorRunID != f.DonorRunID || now.SHA != f.SHA || now.ByteLength != f.ByteLength || now.FocalRevision != f.FocalRevision {
			return 0, ErrEmbeddingTargetOld
		}
	}
	command, err := tx.Exec(ctx, `UPDATE carlina.embedding_run_items SET processing_eligible=true WHERE run_id=$1::uuid AND asset_id=ANY($2::uuid[]) AND state='pending' AND job_id IS NULL`, run.ID, ids)
	if err != nil {
		return 0, err
	}
	if command.RowsAffected() != int64(len(facts)) {
		return 0, ErrRunFenced
	}
	command, err = tx.Exec(ctx, `INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,
 publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision,reused_from_run_id)
 SELECT item.run_id,item.library_id,item.space_id,item.asset_id,item.revision_id,(SELECT dimension FROM carlina.embedding_runs WHERE run_id=$1::uuid),input.fact_id,$3::uuid,$4::uuid,$5,input.sha,input.length,input.focal,input.donor
 FROM unnest($6::uuid[],$7::uuid[],$8::uuid[],$9::character(64)[],$10::bigint[],$11::bigint[]) input(asset_id,fact_id,donor,sha,length,focal)
 JOIN carlina.embedding_run_items item ON item.run_id=$1::uuid AND item.asset_id=input.asset_id
 WHERE item.generation_token=$2::uuid AND item.state='pending' AND item.job_id IS NULL`, run.ID, run.GenerationToken, lease.JobID, lease.Token, runtime.Generation, ids, factIDs, donors, shas, lengths, focals)
	// Dimension comes from the immutable run; avoid any vector read or copy.
	if err != nil {
		return 0, fmt.Errorf("publish shared embedding batch: %w", err)
	}
	if command.RowsAffected() != int64(len(facts)) {
		return 0, ErrRunFenced
	}
	command, err = tx.Exec(ctx, `UPDATE carlina.embedding_run_items item SET state='succeeded',input_sha256=member.input_sha256,
 input_byte_length=member.input_byte_length,input_focal_revision=member.input_focal_revision,finished_at=clock_timestamp(),updated_at=clock_timestamp()
 FROM carlina.asset_embeddings member WHERE item.run_id=$1::uuid AND item.asset_id=ANY($2::uuid[]) AND item.state='pending'
 AND member.run_id=item.run_id AND member.asset_id=item.asset_id AND member.publication_job_id=$3::uuid`, run.ID, ids, lease.JobID)
	if err != nil {
		return 0, err
	}
	count := int(command.RowsAffected())
	if count != len(facts) {
		return 0, ErrRunFenced
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.embedding_runs SET succeeded_items=succeeded_items+$2,reused_items=reused_items+$2,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.ID, count)
	return count, err
}

func embeddingWorkFence(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return ErrRunFenced
	}
	return err
}
func prelockEmbeddingWorkScopeTx(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	scoped, err := prelockEmbeddingRunScopeTx(ctx, tx, runID)
	return scoped, embeddingWorkFence(err)
}
func lockEmbeddingWorkRunTx(ctx context.Context, tx pgx.Tx, runID string) (managedRun, error) {
	run, err := lockManagedRun(ctx, tx, runID)
	return run, embeddingWorkFence(err)
}
