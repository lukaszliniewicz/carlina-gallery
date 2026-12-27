package search

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

type expansionAsset struct {
	AssetID    string
	RevisionID string
}

// embeddingRunTargetsSQL selects the photos that belong into run $1 of library
// $2. The check for photos that no run has seen uses the same words, because a
// photo that only the check counted would start runs for ever.
const embeddingRunTargetsSQL = `FROM carlina.assets AS asset
JOIN carlina.asset_revisions AS revision
  ON revision.revision_id = asset.current_revision_id
 AND revision.asset_id = asset.asset_id
 AND revision.library_id = asset.library_id
JOIN carlina.blobs AS current_revision_blob
  ON current_revision_blob.blob_id = revision.blob_id
 AND current_revision_blob.library_id = revision.library_id
LEFT JOIN carlina.source_assets attached ON attached.asset_id=asset.asset_id AND attached.library_id=asset.library_id
WHERE asset.library_id = $2::uuid AND asset.state = 'active'
  AND ((attached.source_binding_id IS NOT NULL AND EXISTS(SELECT 1 FROM carlina.embedding_run_source_scopes scope WHERE scope.run_id=$1::uuid AND scope.source_binding_id=attached.source_binding_id AND scope.library_id=asset.library_id))
   OR (attached.source_binding_id IS NULL AND asset.source_attachment_generation=0 AND EXISTS(SELECT 1 FROM carlina.embedding_runs approved WHERE approved.run_id=$1::uuid AND approved.allow_managed)))
  AND revision.state = 'ready'
  AND ` + access.CurrentAssetSourceVisibilitySQL

func (repository *Repository) ExpandRun(ctx context.Context, lease jobs.Lease, payload RunPayload,
	limit int,
) (ExpansionResult, error) {
	if err := validateRunPayload(payload); err != nil {
		return ExpansionResult{}, err
	}
	if limit == 0 {
		limit = DefaultExpansionLimit
	}
	if limit < 1 || limit > 1000 {
		return ExpansionResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return ExpansionResult{}, fmt.Errorf("begin embedding run expansion: %w", err)
	}
	defer rollback(transaction)
	if err := lockSharedFactLibraryTx(ctx, transaction, payload.RunID); err != nil {
		return ExpansionResult{}, err
	}
	scoped, err := prelockEmbeddingWorkScopeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return ExpansionResult{}, embeddingWorkFence(err)
	}
	runtime, err := lockSharedFactRuntimeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return ExpansionResult{}, err
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return ExpansionResult{}, err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return ExpansionResult{}, ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run); err != nil {
		return ExpansionResult{}, err
	}
	if !scoped {
		if err := embeddingScopeCancellation(ctx, transaction, repository, run); err != nil && !errors.Is(err, jobs.ErrCancellationRequested) {
			return ExpansionResult{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return ExpansionResult{}, fmt.Errorf("commit schema54 embedding run fence: %w", err)
		}
		return ExpansionResult{}, jobs.ErrCancellationRequested
	}
	if err := requireBuildLeaseTx(ctx, transaction, lease, payload); err != nil {
		return ExpansionResult{}, err
	}
	var inputRecipeKey, inputFormatKey string
	if err := transaction.QueryRow(ctx, `
		SELECT input_recipe_key, input_format_key
		FROM carlina.embedding_spaces
		WHERE space_id = $1::uuid
		FOR SHARE
	`, run.SpaceID).Scan(&inputRecipeKey, &inputFormatKey); errors.Is(err, pgx.ErrNoRows) {
		return ExpansionResult{}, ErrRunFenced
	} else if err != nil {
		return ExpansionResult{}, fmt.Errorf("load embedding input definition: %w", err)
	}
	var snapshotAt sql.NullTime
	var enumerationComplete bool
	if err := transaction.QueryRow(ctx, `
		SELECT targets_snapshotted_at, enumeration_complete
		FROM carlina.embedding_runs WHERE run_id = $1::uuid
	`, run.ID).Scan(&snapshotAt, &enumerationComplete); err != nil {
		return ExpansionResult{}, fmt.Errorf("read embedding target snapshot state: %w", err)
	}
	if enumerationComplete {
		completion, _ := json.Marshal(ExpansionResult{RunID: run.ID, EnumerationComplete: true})
		if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: completion}); err != nil {
			return ExpansionResult{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return ExpansionResult{}, fmt.Errorf("commit completed embedding enumeration replay: %w", err)
		}
		return ExpansionResult{RunID: run.ID, EnumerationComplete: true}, nil
	}
	if !snapshotAt.Valid {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.embedding_run_items (
				run_id, library_id, space_id, generation_token,
				asset_id, revision_id, state, source_attachment_generation, processing_source_binding_id
			)
			SELECT $1::uuid, $2::uuid, $3::uuid, $4::uuid,
				asset.asset_id, revision.revision_id, 'pending', asset.source_attachment_generation, attached.source_binding_id
			`+embeddingRunTargetsSQL+`
			ON CONFLICT (run_id, asset_id) DO NOTHING
		`, run.ID, run.LibraryID, run.SpaceID, run.GenerationToken); err != nil {
			return ExpansionResult{}, fmt.Errorf("snapshot embedding run targets: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_runs
			SET targets_snapshotted_at = clock_timestamp(),
				total_items = (
					SELECT count(*) FROM carlina.embedding_run_items WHERE run_id = $1::uuid
				),
				updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND generation_token = $2::uuid AND state = 'building'
		`, run.ID, run.GenerationToken); err != nil {
			return ExpansionResult{}, fmt.Errorf("record embedding target snapshot: %w", err)
		}
	}
	rows, err := transaction.Query(ctx, `
		SELECT asset_id::text, revision_id::text
		FROM carlina.embedding_run_items
		WHERE run_id = $1::uuid AND generation_token = $2::uuid AND state = 'pending'
		ORDER BY asset_id
		LIMIT $3
	`, run.ID, run.GenerationToken, limit+1)
	if err != nil {
		return ExpansionResult{}, fmt.Errorf("page current embedding targets: %w", err)
	}
	targets := make([]expansionAsset, 0, limit+1)
	for rows.Next() {
		var target expansionAsset
		if err := rows.Scan(&target.AssetID, &target.RevisionID); err != nil {
			rows.Close()
			return ExpansionResult{}, fmt.Errorf("scan embedding target: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return ExpansionResult{}, fmt.Errorf("iterate embedding targets: %w", err)
	}
	rows.Close()
	hasMore := len(targets) > limit
	if hasMore {
		targets = targets[:limit]
	}
	candidates, err := loadExpansionFactsTx(ctx, transaction, run, targets, inputRecipeKey, inputFormatKey)
	if err != nil {
		return ExpansionResult{}, err
	}
	shared := make([]expansionFact, 0, len(targets))
	createdItems := 0
	for _, target := range targets {
		candidate, found := candidates[target.AssetID]
		eligible := found && candidate.Eligible
		if eligible && candidate.SourceBound {
			eligible, err = processingItemEligibleTx(ctx, transaction, run.ID, target.AssetID, run.LibraryID, target.RevisionID, false)
			if err != nil {
				return ExpansionResult{}, err
			}
		}
		if !eligible {
			if err := repository.skipPendingAssetForSourceAuthorityTx(ctx, transaction, run, target); err != nil {
				return ExpansionResult{}, err
			}
			continue
		}
		if runtime.Usable && candidate.FactID != "" && digestPattern.MatchString(candidate.SHA) && candidate.ByteLength > 0 {
			shared = append(shared, candidate)
			continue
		}
		if _, err := transaction.Exec(ctx, `UPDATE carlina.embedding_run_items SET processing_eligible=true WHERE run_id=$1::uuid AND asset_id=$2::uuid AND state='pending'`, run.ID, target.AssetID); err != nil {
			return ExpansionResult{}, err
		}
		if _, err := catalog.EnsureDerivativeDependencyTx(ctx, transaction, repository.jobs,
			catalog.DerivativeDependencyRequest{
				RevisionID: target.RevisionID, AssetID: target.AssetID, LibraryID: run.LibraryID,
				PolicyID: run.DerivativePolicyID, PolicyBindingID: run.PolicyBindingID,
				PolicyBindingGeneration: run.PolicyBindingGeneration,
				PolicyDefinitionDigest:  run.PolicyDefinitionDigest, RecipeKey: inputRecipeKey,
				FormatKey: inputFormatKey,
			}); err != nil {
			if errors.Is(err, catalog.ErrSourceAuthorityLost) {
				if err := repository.skipPendingAssetForSourceAuthorityTx(ctx, transaction, run, target); err != nil {
					return ExpansionResult{}, err
				}
				continue
			}
			if errors.Is(err, catalog.ErrDerivativeTargetStale) {
				if fenceErr := embeddingScopeCancellation(ctx, transaction, repository, run); fenceErr != nil && !errors.Is(fenceErr, jobs.ErrCancellationRequested) {
					return ExpansionResult{}, fenceErr
				}
				if commitErr := transaction.Commit(ctx); commitErr != nil {
					return ExpansionResult{}, fmt.Errorf("commit stale embedding run fence: %w", commitErr)
				}
				return ExpansionResult{}, jobs.ErrCancellationRequested
			}
			return ExpansionResult{}, fmt.Errorf("ensure embedding input derivative: %w", err)
		}
		assetPayload, _ := json.Marshal(AssetPayload{
			RunID: run.ID, GenerationToken: run.GenerationToken,
			AssetID: target.AssetID, RevisionID: target.RevisionID,
		})
		enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: Queue, Kind: JobKindEmbedAsset, Payload: assetPayload, Priority: 0,
			IdempotencyKey: "embedding.asset:" + run.ID + ":" + run.GenerationToken + ":" + target.RevisionID,
			MaxAttempts:    100,
		})
		if err != nil {
			return ExpansionResult{}, fmt.Errorf("enqueue embedding asset: %w", err)
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_run_items
			SET state = 'queued', job_id = $5::uuid, updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND generation_token = $2::uuid
			  AND asset_id = $3::uuid AND revision_id = $4::uuid AND state = 'pending'
		`, run.ID, run.GenerationToken, target.AssetID, target.RevisionID, enqueued.Job.ID)
		if err != nil {
			return ExpansionResult{}, fmt.Errorf("schedule embedding run item: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ExpansionResult{}, ErrRunFenced
		}
		createdItems++
	}
	reusedItems, err := publishExpansionFactsTx(ctx, transaction, run, lease, runtime, shared)
	if err != nil {
		return ExpansionResult{}, err
	}
	complete := !hasMore
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET enumeration_complete = $2,
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND generation_token = $3::uuid AND state = 'building'
	`, run.ID, complete, run.GenerationToken); err != nil {
		return ExpansionResult{}, fmt.Errorf("advance embedding run enumeration: %w", err)
	}
	result := ExpansionResult{
		RunID: run.ID, CreatedItems: createdItems, ReusedItems: reusedItems, EnumerationComplete: complete,
	}
	if hasMore {
		continuationPayload, _ := json.Marshal(payload)
		enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: Queue, Kind: JobKindBuildRun, Payload: continuationPayload, Priority: 10,
			IdempotencyKey: "embedding.run_build:" + run.ID + ":" + run.GenerationToken + ":after:" + targets[len(targets)-1].AssetID,
			MaxAttempts:    5,
		})
		if err != nil {
			return ExpansionResult{}, fmt.Errorf("enqueue embedding run continuation: %w", err)
		}
		result.ContinuationJobID = enqueued.Job.ID
	}
	if complete {
		if err := repository.maybeFinalizeRunTx(ctx, transaction, run.ID); err != nil {
			return ExpansionResult{}, err
		}
	}
	completion, _ := json.Marshal(result)
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: completion}); err != nil {
		return ExpansionResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return ExpansionResult{}, fmt.Errorf("commit embedding run expansion: %w", err)
	}
	return result, nil
}

// skipPendingAssetForSourceAuthorityTx closes the narrow expansion-to-
// dependency race. The target was live when the snapshot query ran, but the
// dependency helper observed that its source authority disappeared before it
// could schedule media work. There is no durable asset job yet, so complete
// the item directly and retain the normal run counter/finalization invariant.
func (repository *Repository) skipPendingAssetForSourceAuthorityTx(ctx context.Context,
	transaction pgx.Tx, run managedRun, target expansionAsset,
) error {
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'skipped', finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND state = 'pending'
	`, run.ID, target.AssetID, target.RevisionID, run.GenerationToken)
	if err != nil {
		return fmt.Errorf("skip source-revoked pending embedding item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrRunFenced
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET skipped_items = skipped_items + 1, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND generation_token = $2::uuid AND state = 'building'
	`, run.ID, run.GenerationToken); err != nil {
		return fmt.Errorf("increment source-revoked embedding skip count: %w", err)
	}
	return nil
}

// currentAssetSourceAuthorityTx is the worker-time source authority predicate.
// Keep the source graph in access.CurrentAssetSourceVisibilitySQL so reads,
// derivative scheduling, and provider egress cannot diverge over time.
// Persisted source, general/purpose and attachment generations make revoke/restore
// terminal for this item. In-flight external requests cannot be recalled.
func (repository *Repository) currentAssetSourceAuthorityTx(ctx context.Context, transaction pgx.Tx,
	runID, assetID, libraryID, revisionID string,
) (bool, error) {
	var authorized bool
	err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id
			 AND revision.asset_id = asset.asset_id
			 AND revision.library_id = asset.library_id
			JOIN carlina.blobs AS current_revision_blob
			  ON current_revision_blob.blob_id = revision.blob_id
			 AND current_revision_blob.library_id = revision.library_id
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.current_revision_id = $3::uuid AND asset.state = 'active'
			  AND revision.state = 'ready'
			  AND `+access.CurrentAssetSourceVisibilitySQL+`
		)
	`, assetID, libraryID, revisionID).Scan(&authorized)
	if err != nil {
		return false, fmt.Errorf("check current embedding source authority: %w", err)
	}
	if !authorized {
		return false, nil
	}
	return processingItemEligibleTx(ctx, transaction, runID, assetID, libraryID, revisionID, true)
}

func (repository *Repository) BeginAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload,
) (EmbeddingInput, error) {
	if err := validateAssetPayload(payload); err != nil {
		return EmbeddingInput{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("begin embedding asset work: %w", err)
	}
	defer rollback(transaction)
	scoped, err := prelockEmbeddingWorkScopeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return EmbeddingInput{}, err
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return EmbeddingInput{}, err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return EmbeddingInput{}, ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run); err != nil {
		return EmbeddingInput{}, err
	}
	if !scoped {
		if fenceErr := embeddingScopeCancellation(ctx, transaction, repository, run); fenceErr != nil && !errors.Is(fenceErr, jobs.ErrCancellationRequested) {
			return EmbeddingInput{}, fenceErr
		}
		if commitErr := transaction.Commit(ctx); commitErr != nil {
			return EmbeddingInput{}, fmt.Errorf("commit schema54 embedding asset fence: %w", commitErr)
		}
		return EmbeddingInput{}, jobs.ErrCancellationRequested
	}
	var leaseLive bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.jobs
			WHERE job_id = $1::uuid AND queue = 'embedding' AND kind = 'embedding.asset'
			  AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid
			  AND lease_expires_at > clock_timestamp()
		)
	`, lease.JobID, lease.WorkerID, lease.Token).Scan(&leaseLive); err != nil {
		return EmbeddingInput{}, fmt.Errorf("verify embedding job lease: %w", err)
	}
	if !leaseLive {
		return EmbeddingInput{}, jobs.ErrLeaseLost
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'running', updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND job_id = $5::uuid
		  AND state IN ('queued', 'running')
	`, payload.RunID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID)
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("start embedding run item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return EmbeddingInput{}, ErrRunFenced
	}
	var current bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id
			 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.current_revision_id = $3::uuid
			  AND asset.state = 'active' AND revision.state = 'ready'
		)
	`, payload.AssetID, run.LibraryID, payload.RevisionID).Scan(&current); err != nil {
		return EmbeddingInput{}, fmt.Errorf("verify current embedding target: %w", err)
	}
	if !current {
		return EmbeddingInput{}, ErrEmbeddingTargetOld
	}
	authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction,
		run.ID, payload.AssetID, run.LibraryID, payload.RevisionID)
	if err != nil {
		return EmbeddingInput{}, err
	}
	if !authorized {
		return EmbeddingInput{}, ErrSourceAuthorityLost
	}
	input := EmbeddingInput{
		RunID: payload.RunID, GenerationToken: payload.GenerationToken,
		AssetID: payload.AssetID, RevisionID: payload.RevisionID, LibraryID: run.LibraryID,
	}
	var providerState, spaceState string
	if err := transaction.QueryRow(ctx, `
		SELECT provider.state, space.state
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE space.space_id = $1::uuid
		FOR SHARE OF provider, space
	`, run.SpaceID).Scan(&providerState, &spaceState); errors.Is(err, pgx.ErrNoRows) {
		return EmbeddingInput{}, ErrRunFenced
	} else if err != nil {
		return EmbeddingInput{}, fmt.Errorf("check embedding work space health: %w", err)
	}
	if providerState == "disabled" || spaceState == "retired" {
		return EmbeddingInput{}, ErrEmbeddingRetired
	}
	if providerState != "active" || spaceState != "active" {
		return EmbeddingInput{}, ErrEmbeddingUnavailable
	}
	spaceRows, err := transaction.Query(ctx, `
		SELECT space.space_id::text, provider.provider_id::text, provider.provider_key,
			provider.kind, provider.config_digest, space.space_key, space.version, space.display_name,
			space.model_id, space.model_revision, space.dimension, space.native_dimension,
			space.normalization, space.distance, space.adapter_contract,
			space.preprocessing_digest, space.input_recipe_key, space.input_format_key,
			space.query_instruction, space.document_instruction, space.definition_digest,
			space.state, space.created_at
		FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE space.space_id = $1::uuid
	`, run.SpaceID)
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("query embedding work space: %w", err)
	}
	if !spaceRows.Next() {
		spaceRows.Close()
		return EmbeddingInput{}, ErrInputUnavailable
	}
	input.Space, err = scanSpace(spaceRows)
	spaceRows.Close()
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("scan embedding work space: %w", err)
	}
	err = transaction.QueryRow(ctx, `
		SELECT store.backend_key, blob.object_key, blob.byte_length, blob.media_type, blob.sha256, asset.focal_revision
		FROM carlina.derivatives AS derivative
		JOIN carlina.assets AS asset
		  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
		 AND asset.current_revision_id = derivative.revision_id
		 AND asset.focal_revision = derivative.source_focal_revision
		JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
		 AND blob.purpose = 'derivative' AND blob.state = 'available'
		JOIN carlina.stores AS store ON store.store_id = blob.store_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		JOIN carlina.library_derivative_policy_executable_current AS binding
		  ON binding.library_id = derivative.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		 AND binding.binding_id = $7::uuid AND binding.generation = $8
		 AND binding.policy_id = variant.policy_id AND binding.policy_definition_digest = $9::character(64)
		WHERE derivative.revision_id = $1::uuid AND derivative.asset_id = $2::uuid
		  AND derivative.library_id = $3::uuid AND derivative.blob_id IS NOT NULL
		  AND variant.policy_id = $4::uuid
		  AND recipe.recipe_key = $5 AND format.format_key = $6
		  AND store.state IN ('active', 'read_only')
		ORDER BY derivative.generation DESC, derivative.completed_at DESC
		LIMIT 1
	`, payload.RevisionID, payload.AssetID, run.LibraryID, run.DerivativePolicyID,
		input.Space.InputRecipeKey, input.Space.InputFormatKey, run.PolicyBindingID,
		run.PolicyBindingGeneration, run.PolicyDefinitionDigest).Scan(
		&input.BackendKey, &input.ObjectKey, &input.ByteLength, &input.MediaType, &input.SHA256, &input.FocalRevision,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return EmbeddingInput{}, ErrInputUnavailable
	}
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("select embedding input derivative: %w", err)
	}
	command, err = transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items AS item
		SET input_sha256 = $6::character(64), input_byte_length = $7,
			input_focal_revision = $8, updated_at = clock_timestamp()
		WHERE item.run_id = $1::uuid AND item.asset_id = $2::uuid AND item.revision_id = $3::uuid
		  AND item.generation_token = $4::uuid AND item.job_id = $5::uuid AND item.state = 'running'
		  AND EXISTS (SELECT 1 FROM carlina.jobs AS job WHERE job.job_id = item.job_id
		    AND job.queue = 'embedding' AND job.kind = 'embedding.asset' AND job.state = 'running'
		    AND job.lease_owner = $9 AND job.lease_token = $10::uuid
		    AND job.lease_expires_at > clock_timestamp())
	`, run.ID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID,
		input.SHA256, input.ByteLength, input.FocalRevision, lease.WorkerID, lease.Token)
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("capture embedding input witness: %w", err)
	}
	if command.RowsAffected() != 1 {
		return EmbeddingInput{}, jobs.ErrLeaseLost
	}
	if err := transaction.Commit(ctx); err != nil {
		return EmbeddingInput{}, fmt.Errorf("commit embedding asset start: %w", err)
	}
	return input, nil
}

// AuthorizeAssetEgress is the final provider-neutral check after the worker
// has verified exact derivative bytes and immediately before it submits them
// to any embedding provider. It intentionally does not retain a transaction
// through network I/O: that would neither revoke an in-flight request nor make
// external egress transactional.
func (repository *Repository) AuthorizeAssetEgress(ctx context.Context, lease jobs.Lease,
	payload AssetPayload,
) error {
	if err := validateAssetPayload(payload); err != nil {
		return err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding provider egress authorization: %w", err)
	}
	defer rollback(transaction)
	scoped, err := prelockEmbeddingWorkScopeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return err
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run); err != nil {
		return err
	}
	if !scoped {
		if fenceErr := embeddingScopeCancellation(ctx, transaction, repository, run); fenceErr != nil && !errors.Is(fenceErr, jobs.ErrCancellationRequested) {
			return fenceErr
		}
		if commitErr := transaction.Commit(ctx); commitErr != nil {
			return fmt.Errorf("commit schema54 embedding egress fence: %w", commitErr)
		}
		return jobs.ErrCancellationRequested
	}
	var leaseLive bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.jobs
			WHERE job_id = $1::uuid AND queue = 'embedding' AND kind = 'embedding.asset'
			  AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid
			  AND lease_expires_at > clock_timestamp()
		)
	`, lease.JobID, lease.WorkerID, lease.Token).Scan(&leaseLive); err != nil {
		return fmt.Errorf("verify embedding provider egress lease: %w", err)
	}
	if !leaseLive {
		return jobs.ErrLeaseLost
	}
	var itemLive bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.embedding_run_items AS item
			WHERE item.run_id = $1::uuid AND item.asset_id = $2::uuid
			  AND item.revision_id = $3::uuid AND item.generation_token = $4::uuid
			  AND item.job_id = $5::uuid AND item.state = 'running'
		)
	`, payload.RunID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID).Scan(&itemLive); err != nil {
		return fmt.Errorf("verify embedding provider egress item: %w", err)
	}
	if !itemLive {
		return ErrRunFenced
	}
	var current bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id
			 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.current_revision_id = $3::uuid
			  AND asset.state = 'active' AND revision.state = 'ready'
		)
	`, payload.AssetID, run.LibraryID, payload.RevisionID).Scan(&current); err != nil {
		return fmt.Errorf("verify current embedding provider egress target: %w", err)
	}
	if !current {
		return ErrEmbeddingTargetOld
	}
	authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction,
		run.ID, payload.AssetID, run.LibraryID, payload.RevisionID)
	if err != nil {
		return err
	}
	if !authorized {
		return ErrSourceAuthorityLost
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding provider egress authorization: %w", err)
	}
	return nil
}

// WaitAsset atomically parks an embedding job whose configured derivative is
// not ready. It rechecks readiness under the same advisory lock used by media
// publication, so a derivative cannot become ready in the gap between the
// check and the waiting transition. The boolean is false when the caller
// should retry BeginAsset immediately with its still-live lease.
func (repository *Repository) WaitAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload,
) (jobs.Job, bool, error) {
	if err := validateAssetPayload(payload); err != nil {
		return jobs.Job{}, false, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("begin embedding input wait: %w", err)
	}
	defer rollback(transaction)
	scoped, err := prelockEmbeddingWorkScopeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return jobs.Job{}, false, err
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return jobs.Job{}, false, err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return jobs.Job{}, false, ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run); err != nil {
		return jobs.Job{}, false, err
	}
	if !scoped {
		if fenceErr := embeddingScopeCancellation(ctx, transaction, repository, run); fenceErr != nil && !errors.Is(fenceErr, jobs.ErrCancellationRequested) {
			return jobs.Job{}, false, fenceErr
		}
		if commitErr := transaction.Commit(ctx); commitErr != nil {
			return jobs.Job{}, false, fmt.Errorf("commit schema54 embedding wait fence: %w", commitErr)
		}
		return jobs.Job{}, false, jobs.ErrCancellationRequested
	}
	var targetCurrent bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id
			 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
			WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid
			  AND asset.current_revision_id = $3::uuid
			  AND asset.state = 'active' AND revision.state = 'ready'
		)
	`, payload.AssetID, run.LibraryID, payload.RevisionID).Scan(&targetCurrent); err != nil {
		return jobs.Job{}, false, fmt.Errorf("verify current embedding wait target: %w", err)
	}
	if !targetCurrent {
		return jobs.Job{}, false, ErrEmbeddingTargetOld
	}
	authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction,
		run.ID, payload.AssetID, run.LibraryID, payload.RevisionID)
	if err != nil {
		return jobs.Job{}, false, err
	}
	if !authorized {
		return jobs.Job{}, false, ErrSourceAuthorityLost
	}
	var inputRecipeKey, inputFormatKey string
	if err := transaction.QueryRow(ctx, `
		SELECT input_recipe_key, input_format_key
		FROM carlina.embedding_spaces WHERE space_id = $1::uuid
	`, run.SpaceID).Scan(&inputRecipeKey, &inputFormatKey); errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, false, ErrRunFenced
	} else if err != nil {
		return jobs.Job{}, false, fmt.Errorf("load embedding wait input definition: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('carlina.embedding-input:' || $1, 0))
	`, payload.RevisionID); err != nil {
		return jobs.Job{}, false, fmt.Errorf("lock embedding input readiness: %w", err)
	}
	var ready bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.derivatives AS derivative
			JOIN carlina.assets AS asset
			  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
			 AND asset.current_revision_id = derivative.revision_id
			 AND asset.focal_revision = derivative.source_focal_revision
			JOIN carlina.blobs AS blob
			  ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
			 AND blob.purpose = 'derivative' AND blob.state = 'available'
			JOIN carlina.stores AS store ON store.store_id = blob.store_id
			JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
			JOIN carlina.derivative_recipes AS recipe
			  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
			JOIN carlina.derivative_formats AS format
			  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
			JOIN carlina.library_derivative_policy_executable_current AS binding
			  ON binding.library_id = derivative.library_id
		 AND binding.binding_id = derivative.derivative_policy_binding_id
		 AND binding.generation = derivative.derivative_policy_binding_generation
		 AND binding.binding_id = $6::uuid AND binding.generation = $7
		 AND binding.policy_id = variant.policy_id AND binding.policy_definition_digest = $8::character(64)
			JOIN carlina.embedding_spaces AS space ON space.space_id = $5::uuid
			WHERE derivative.revision_id = $1::uuid AND derivative.asset_id = $2::uuid
			  AND derivative.library_id = $3::uuid AND derivative.blob_id IS NOT NULL
			  AND variant.policy_id = $4::uuid
			  AND recipe.recipe_key = space.input_recipe_key
			  AND format.format_key = space.input_format_key
			  AND store.state IN ('active', 'read_only')
		)
	`, payload.RevisionID, payload.AssetID, run.LibraryID, run.DerivativePolicyID,
		run.SpaceID, run.PolicyBindingID, run.PolicyBindingGeneration,
		run.PolicyDefinitionDigest).Scan(&ready); err != nil {
		return jobs.Job{}, false, fmt.Errorf("recheck embedding input readiness: %w", err)
	}
	if ready {
		if err := transaction.Commit(ctx); err != nil {
			return jobs.Job{}, false, fmt.Errorf("commit embedding input recheck: %w", err)
		}
		return jobs.Job{}, false, nil
	}
	current, ensureErr := catalog.EnsureDerivativeDependencyTx(ctx, transaction, repository.jobs,
		catalog.DerivativeDependencyRequest{
			RevisionID: payload.RevisionID, AssetID: payload.AssetID, LibraryID: run.LibraryID,
			PolicyID: run.DerivativePolicyID, PolicyBindingID: run.PolicyBindingID,
			PolicyBindingGeneration: run.PolicyBindingGeneration,
			PolicyDefinitionDigest:  run.PolicyDefinitionDigest, RecipeKey: inputRecipeKey,
			FormatKey: inputFormatKey,
		})
	if ensureErr != nil {
		if errors.Is(ensureErr, catalog.ErrSourceAuthorityLost) {
			return jobs.Job{}, false, ErrSourceAuthorityLost
		}
		return jobs.Job{}, false, fmt.Errorf("%w: %v", ErrInputConfiguration, ensureErr)
	}
	if !current {
		return jobs.Job{}, false, ErrEmbeddingTargetOld
	}
	job, err := repository.jobs.WaitTx(ctx, transaction, lease, jobs.Failure{
		Code: "embedding.input_pending", Message: "embedding input derivative is not available yet",
	})
	if err != nil {
		return jobs.Job{}, false, err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'waiting', updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND job_id = $5::uuid
		  AND state IN ('queued', 'running')
	`, payload.RunID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID)
	if err != nil {
		return jobs.Job{}, false, fmt.Errorf("park embedding run item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return jobs.Job{}, false, ErrRunFenced
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, false, fmt.Errorf("commit embedding input wait: %w", err)
	}
	return job, true, nil
}

// reconcileTerminalEmbeddingWorkTx repairs domain state after generic queue
// recovery or a terminal derivative dependency. The queue deliberately knows
// nothing about embedding runs, so this reconciliation is the domain-side half
// of lease-expiry recovery. Runs are locked first, followed by jobs and items,
// matching cancellation and normal worker completion.
func (repository *Repository) reconcileTerminalEmbeddingWorkTx(ctx context.Context,
	transaction pgx.Tx, limit int,
) (int64, error) {
	rows, err := transaction.Query(ctx, `
		SELECT run.run_id::text
		FROM carlina.embedding_runs AS run
		WHERE run.state IN ('building', 'purging')
		  AND (
			EXISTS (
				SELECT 1 FROM carlina.jobs AS job
				WHERE job.queue = 'embedding'
				  AND job.kind IN ('embedding.run_build', 'embedding.purge')
				  AND job.payload->>'run_id' = run.run_id::text
				  AND job.payload->>'generation_token' = run.generation_token::text
				  AND job.state IN ('dead', 'cancelled')
			)
			OR EXISTS (
				SELECT 1
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id
				WHERE item.run_id = run.run_id
				  AND item.state IN ('queued', 'waiting', 'running')
				  AND job.state IN ('dead', 'cancelled')
			)
			OR EXISTS (
				SELECT 1
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id
				WHERE item.run_id = run.run_id AND item.state = 'waiting'
				  AND job.state = 'waiting'
				  AND (
					NOT EXISTS (
						SELECT 1 FROM carlina.assets AS asset
						WHERE asset.asset_id = item.asset_id AND asset.library_id = item.library_id
						  AND asset.current_revision_id = item.revision_id AND asset.state = 'active'
					)
					OR EXISTS (
						SELECT 1
						FROM carlina.derivatives AS derivative
						JOIN carlina.assets AS asset
						  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
						 AND asset.current_revision_id = derivative.revision_id
						JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
						JOIN carlina.derivative_recipes AS recipe
						  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
						JOIN carlina.derivative_formats AS format
						  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
						JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
						WHERE derivative.revision_id = item.revision_id AND derivative.asset_id = item.asset_id
						  AND derivative.library_id = item.library_id
						  AND variant.policy_id = run.derivative_policy_id
						  AND recipe.recipe_key = space.input_recipe_key AND format.format_key = space.input_format_key
						  AND asset.focal_revision <> derivative.source_focal_revision
						)
					  )
				)
			OR EXISTS (
				SELECT 1
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id
				WHERE item.run_id = run.run_id AND item.state = 'waiting'
				  AND job.state = 'waiting'
				  AND EXISTS (
					SELECT 1
					FROM carlina.assets AS asset
					JOIN carlina.asset_revisions AS revision
					  ON revision.revision_id = asset.current_revision_id
					 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
					JOIN carlina.blobs AS current_revision_blob
					  ON current_revision_blob.blob_id = revision.blob_id
					 AND current_revision_blob.library_id = revision.library_id
					WHERE asset.asset_id = item.asset_id AND asset.library_id = item.library_id
					  AND asset.current_revision_id = item.revision_id
					  AND asset.state = 'active' AND revision.state = 'ready'
					  AND NOT `+access.CurrentAssetSourceVisibilitySQL+`
				  )
			)
				OR EXISTS (
				SELECT 1
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS waiting ON waiting.job_id = item.job_id
				JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
				WHERE item.run_id = run.run_id AND item.state = 'waiting'
				  AND waiting.state = 'waiting'
				  AND EXISTS (
					SELECT 1 FROM carlina.derivatives AS derivative
					JOIN carlina.assets AS asset
					  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
					 AND asset.current_revision_id = derivative.revision_id
					JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
					JOIN carlina.derivative_recipes AS recipe
					  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
					JOIN carlina.derivative_formats AS format
					  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
					LEFT JOIN carlina.jobs AS legacy_media_job ON legacy_media_job.job_id = derivative.job_id
					LEFT JOIN carlina.derivative_operations AS derivative_operation
					  ON derivative_operation.operation_id = derivative.operation_id
					LEFT JOIN carlina.jobs AS operation_media_job
					  ON operation_media_job.job_id = derivative_operation.job_id
					WHERE derivative.revision_id = item.revision_id AND derivative.asset_id = item.asset_id
					  AND derivative.library_id = item.library_id AND variant.policy_id = run.derivative_policy_id
					  AND recipe.recipe_key = space.input_recipe_key AND format.format_key = space.input_format_key
					  AND COALESCE(legacy_media_job.state, operation_media_job.state) IN ('dead', 'cancelled')
				  )
			)
		  )
		ORDER BY run.updated_at, run.run_id
		FOR UPDATE OF run SKIP LOCKED
		LIMIT $1
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("lock embedding reconciliation runs: %w", err)
	}
	runIDs := make([]string, 0, limit)
	for rows.Next() {
		var runID string
		if err := rows.Scan(&runID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan embedding reconciliation run: %w", err)
		}
		runIDs = append(runIDs, runID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate embedding reconciliation runs: %w", err)
	}
	rows.Close()

	var reconciled int64
	for _, runID := range runIDs {
		run, err := lockManagedRun(ctx, transaction, runID)
		if errors.Is(err, ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		var terminalRunJobKind string
		err = transaction.QueryRow(ctx, `
			SELECT kind
			FROM carlina.jobs
			WHERE queue = 'embedding'
			  AND kind IN ('embedding.run_build', 'embedding.purge')
			  AND payload->>'run_id' = $1
			  AND payload->>'generation_token' = $2
			  AND state IN ('dead', 'cancelled')
			ORDER BY created_at, job_id
			LIMIT 1
		`, run.ID, run.GenerationToken).Scan(&terminalRunJobKind)
		if err == nil {
			expected := RunBuilding
			if terminalRunJobKind == JobKindPurgeRun {
				expected = RunPurging
			}
			if run.State == expected {
				cancelledItems, cancelErr := cancelRunWork(ctx, transaction, run.ID)
				if cancelErr != nil {
					return 0, cancelErr
				}
				if _, err := transaction.Exec(ctx, `
					UPDATE carlina.embedding_runs
					SET state = 'failed', generation_token = gen_random_uuid(),
						skipped_items = skipped_items + $2,
						enumeration_complete = CASE WHEN $3 = 'building' THEN true ELSE enumeration_complete END,
						finished_at = clock_timestamp(), updated_at = clock_timestamp()
					WHERE run_id = $1::uuid AND state = $3
				`, run.ID, cancelledItems, expected); err != nil {
					return 0, fmt.Errorf("reconcile terminal embedding run job: %w", err)
				}
				reconciled++
				continue
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("read terminal embedding run job: %w", err)
		}

		command, err := transaction.Exec(ctx, `
			WITH terminal AS (
				SELECT item.job_id, job.state, job.last_error_code, job.last_error_message
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id
				WHERE item.run_id = $1::uuid
				  AND item.state IN ('queued', 'waiting', 'running')
				  AND job.state IN ('dead', 'cancelled')
				FOR UPDATE OF job
			)
			UPDATE carlina.embedding_run_items AS item
			SET state = CASE WHEN terminal.state = 'dead' THEN 'failed' ELSE 'skipped' END,
				error_code = CASE WHEN terminal.state = 'dead'
					THEN COALESCE(terminal.last_error_code, 'embedding.job_exhausted') ELSE NULL END,
				error_message = CASE WHEN terminal.state = 'dead'
					THEN COALESCE(terminal.last_error_message, 'embedding job exhausted its retry budget') ELSE NULL END,
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			FROM terminal
			WHERE item.job_id = terminal.job_id
			  AND item.state IN ('queued', 'waiting', 'running')
		`, run.ID)
		if err != nil {
			return 0, fmt.Errorf("reconcile terminal embedding asset jobs: %w", err)
		}
		changed := command.RowsAffected()

		command, err = transaction.Exec(ctx, `
			WITH unauthorized AS (
				SELECT job.job_id
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id
				WHERE item.run_id = $1::uuid AND item.state = 'waiting'
				  AND job.state = 'waiting'
				  AND EXISTS (
					SELECT 1
					FROM carlina.assets AS asset
					JOIN carlina.asset_revisions AS revision
					  ON revision.revision_id = asset.current_revision_id
					 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
					JOIN carlina.blobs AS current_revision_blob
					  ON current_revision_blob.blob_id = revision.blob_id
					 AND current_revision_blob.library_id = revision.library_id
					WHERE asset.asset_id = item.asset_id AND asset.library_id = item.library_id
					  AND asset.current_revision_id = item.revision_id
					  AND asset.state = 'active' AND revision.state = 'ready'
					  AND NOT `+access.CurrentAssetSourceVisibilitySQL+`
				  )
				FOR UPDATE OF job
			), completed AS (
				UPDATE carlina.jobs AS job
				SET state = 'succeeded', result = '{"embedded":false,"skipped":true,"reason":"source_authority_lost"}'::jsonb,
					last_error_code = NULL, last_error_message = NULL,
					finished_at = clock_timestamp(), updated_at = clock_timestamp()
				FROM unauthorized
				WHERE job.job_id = unauthorized.job_id AND job.state = 'waiting'
				RETURNING job.job_id
			)
			UPDATE carlina.embedding_run_items AS item
			SET state = 'skipped', finished_at = clock_timestamp(), updated_at = clock_timestamp()
			FROM completed
			WHERE item.job_id = completed.job_id AND item.state = 'waiting'
		`, run.ID)
		if err != nil {
			return 0, fmt.Errorf("reconcile source-revoked waiting embedding targets: %w", err)
		}
		changed += command.RowsAffected()

		command, err = transaction.Exec(ctx, `
			WITH stale AS (
				SELECT job.job_id
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id
				WHERE item.run_id = $1::uuid AND item.state = 'waiting'
				  AND job.state = 'waiting'
				  AND (
					NOT EXISTS (
						SELECT 1 FROM carlina.assets AS asset
						WHERE asset.asset_id = item.asset_id AND asset.library_id = item.library_id
						  AND asset.current_revision_id = item.revision_id AND asset.state = 'active'
					)
					OR EXISTS (
						SELECT 1 FROM carlina.derivatives AS derivative
						JOIN carlina.assets AS asset
						  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
						 AND asset.current_revision_id = derivative.revision_id
						JOIN carlina.embedding_runs AS run ON run.run_id = item.run_id
						JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
						JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
						JOIN carlina.derivative_recipes AS recipe
						  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
						JOIN carlina.derivative_formats AS format
						  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
						WHERE derivative.revision_id = item.revision_id AND derivative.asset_id = item.asset_id
						  AND derivative.library_id = item.library_id AND variant.policy_id = run.derivative_policy_id
						  AND recipe.recipe_key = space.input_recipe_key AND format.format_key = space.input_format_key
						  AND asset.focal_revision <> derivative.source_focal_revision
					)
				  )
				FOR UPDATE OF job
			), completed AS (
				UPDATE carlina.jobs AS job
				SET state = 'succeeded', result = '{"embedded":false,"skipped":true,"reason":"revision_changed"}'::jsonb,
					last_error_code = NULL, last_error_message = NULL,
					finished_at = clock_timestamp(), updated_at = clock_timestamp()
				FROM stale
				WHERE job.job_id = stale.job_id AND job.state = 'waiting'
				RETURNING job.job_id
			)
			UPDATE carlina.embedding_run_items AS item
			SET state = 'skipped', finished_at = clock_timestamp(), updated_at = clock_timestamp()
			FROM completed
			WHERE item.job_id = completed.job_id AND item.state = 'waiting'
		`, run.ID)
		if err != nil {
			return 0, fmt.Errorf("reconcile stale waiting embedding targets: %w", err)
		}
		changed += command.RowsAffected()

		command, err = transaction.Exec(ctx, `
			WITH failed_dependency AS (
				SELECT waiting.job_id
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS waiting ON waiting.job_id = item.job_id
				JOIN carlina.embedding_runs AS run ON run.run_id = item.run_id
				JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
				WHERE item.run_id = $1::uuid AND item.state = 'waiting'
				  AND waiting.state = 'waiting'
				  AND EXISTS (
					SELECT 1
					FROM carlina.derivatives AS derivative
					JOIN carlina.assets AS asset
					  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
					 AND asset.current_revision_id = derivative.revision_id
					 AND asset.focal_revision = derivative.source_focal_revision
					JOIN carlina.derivative_variants AS variant
					  ON variant.variant_id = derivative.variant_id
					 AND variant.policy_id = run.derivative_policy_id
					JOIN carlina.derivative_recipes AS recipe
					  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
					JOIN carlina.derivative_formats AS format
					  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
					LEFT JOIN carlina.jobs AS legacy_media_job ON legacy_media_job.job_id = derivative.job_id
					LEFT JOIN carlina.derivative_operations AS derivative_operation
					  ON derivative_operation.operation_id = derivative.operation_id
					LEFT JOIN carlina.jobs AS operation_media_job
					  ON operation_media_job.job_id = derivative_operation.job_id
					WHERE derivative.revision_id = item.revision_id
					  AND derivative.asset_id = item.asset_id
					  AND derivative.library_id = item.library_id
					  AND recipe.recipe_key = space.input_recipe_key
					  AND format.format_key = space.input_format_key
					  AND COALESCE(legacy_media_job.state, operation_media_job.state) IN ('dead', 'cancelled')
				  )
				FOR UPDATE OF waiting
			), failed AS (
				UPDATE carlina.jobs AS waiting
				SET state = 'dead', failure_count = LEAST(failure_count + 1, max_attempts),
					last_error_code = 'embedding.input_failed',
					last_error_message = 'embedding input derivative failed permanently',
					finished_at = clock_timestamp(), updated_at = clock_timestamp()
				FROM failed_dependency
				WHERE waiting.job_id = failed_dependency.job_id AND waiting.state = 'waiting'
				RETURNING waiting.job_id
			)
			UPDATE carlina.embedding_run_items AS item
			SET state = 'failed', error_code = 'embedding.input_failed',
				error_message = 'embedding input derivative failed permanently',
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			FROM failed
			WHERE item.job_id = failed.job_id AND item.state = 'waiting'
		`, run.ID)
		if err != nil {
			return 0, fmt.Errorf("reconcile failed embedding input derivatives: %w", err)
		}
		changed += command.RowsAffected()
		if changed == 0 || run.State != RunBuilding {
			reconciled += changed
			continue
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_runs AS run
			SET succeeded_items = counts.succeeded,
				failed_items = counts.failed,
				skipped_items = counts.skipped,
				updated_at = clock_timestamp()
			FROM (
				SELECT count(*) FILTER (WHERE state = 'succeeded')::integer AS succeeded,
					count(*) FILTER (WHERE state = 'failed')::integer AS failed,
					count(*) FILTER (WHERE state IN ('skipped', 'cancelled'))::integer AS skipped
				FROM carlina.embedding_run_items WHERE run_id = $1::uuid
			) AS counts
			WHERE run.run_id = $1::uuid
		`, run.ID); err != nil {
			return 0, fmt.Errorf("recount reconciled embedding run: %w", err)
		}
		if err := repository.maybeFinalizeRunTx(ctx, transaction, run.ID); err != nil {
			return 0, err
		}
		reconciled += changed
	}
	return reconciled, nil
}

// WakeReadyInputs reconciles terminal queue/domain mismatches and is the
// safety net for event-driven derivative wakeups. It recovers after crashes or
// manual database repair without turning dependency waits into polling retries.
func (repository *Repository) WakeReadyInputs(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 10_000 {
		return 0, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin embedding input reconciliation: %w", err)
	}
	defer rollback(transaction)
	var fencedUnscoped int64
	if installed, err := schema54ActivationInstalled(ctx, transaction); err != nil {
		return 0, err
	} else if installed {
		fenced, fenceErr := repository.fenceUnscopedRunsTx(ctx, transaction, limit)
		if fenceErr != nil {
			return 0, fenceErr
		}
		fencedUnscoped = fenced
		scopedInstalled, scopeErr := schema55EmbeddingScopeInstalled(ctx, transaction)
		if scopeErr != nil {
			return 0, scopeErr
		}
		if !scopedInstalled {
			if err := transaction.Commit(ctx); err != nil {
				return 0, fmt.Errorf("commit schema54 embedding work fence: %w", err)
			}
			return fenced, nil
		}
		// Continue only for schema55-scoped runs. Unscoped historical rows have
		// just been terminalized; exact current scope is rechecked below before
		// a waiting job can be woken.
	}
	reconciled, err := repository.reconcileTerminalEmbeddingWorkTx(ctx, transaction, limit)
	if err != nil {
		return 0, err
	}
	command, err := transaction.Exec(ctx, `
		WITH ready AS (
			SELECT job.job_id
			FROM carlina.jobs AS job
			JOIN carlina.embedding_run_items AS item ON item.job_id = job.job_id
			JOIN carlina.embedding_runs AS run
			  ON run.run_id = item.run_id AND run.library_id = item.library_id
			 AND run.space_id = item.space_id
			JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
			JOIN carlina.library_derivative_policy_executable_current AS binding
			  ON binding.library_id=run.library_id
			 AND binding.binding_id=run.derivative_policy_binding_id
			 AND binding.generation=run.derivative_policy_binding_generation
			 AND binding.policy_id=run.derivative_policy_id
			 AND binding.policy_definition_digest=run.derivative_policy_definition_digest
			WHERE job.queue = 'embedding' AND job.kind = 'embedding.asset'
			  AND job.state = 'waiting' AND job.last_error_code = 'embedding.input_pending'
			  AND item.state = 'waiting' AND run.state = 'building'
			  AND item.generation_token = run.generation_token
			  AND EXISTS (
				SELECT 1
				FROM carlina.assets AS asset
				JOIN carlina.asset_revisions AS revision
				  ON revision.revision_id = asset.current_revision_id
				 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
				JOIN carlina.blobs AS current_revision_blob
				  ON current_revision_blob.blob_id = revision.blob_id
				 AND current_revision_blob.library_id = revision.library_id
				WHERE asset.asset_id = item.asset_id AND asset.library_id = item.library_id
				  AND asset.current_revision_id = item.revision_id
				  AND asset.state = 'active' AND revision.state = 'ready'
				  AND `+access.CurrentAssetSourceVisibilitySQL+`
			  )
			  AND EXISTS (
				SELECT 1
				FROM carlina.derivatives AS derivative
				JOIN carlina.assets AS asset
				  ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
				 AND asset.current_revision_id = derivative.revision_id
				 AND asset.focal_revision = derivative.source_focal_revision
				JOIN carlina.blobs AS blob
				  ON blob.blob_id = derivative.blob_id AND blob.library_id = derivative.library_id
				 AND blob.purpose = 'derivative' AND blob.state = 'available'
				JOIN carlina.stores AS store ON store.store_id = blob.store_id
				JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
				JOIN carlina.derivative_recipes AS recipe
				  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
				JOIN carlina.derivative_formats AS format
				  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
				WHERE derivative.revision_id = item.revision_id
				  AND derivative.asset_id = item.asset_id
				  AND derivative.library_id = item.library_id
				  AND derivative.blob_id IS NOT NULL
				  AND derivative.derivative_policy_binding_id=run.derivative_policy_binding_id
				  AND derivative.derivative_policy_binding_generation=run.derivative_policy_binding_generation
				  AND variant.policy_id = run.derivative_policy_id
				  AND recipe.recipe_key = space.input_recipe_key
				  AND format.format_key = space.input_format_key
				  AND store.state IN ('active', 'read_only')
			  )
			ORDER BY job.created_at, job.job_id
			FOR UPDATE OF job SKIP LOCKED
			LIMIT $1
		), woken AS (
			UPDATE carlina.jobs AS job
			SET state = 'queued', available_at = clock_timestamp(),
				last_error_code = NULL, last_error_message = NULL,
				updated_at = clock_timestamp()
			FROM ready
			WHERE job.job_id = ready.job_id AND job.state = 'waiting'
			RETURNING job.job_id
		)
		UPDATE carlina.embedding_run_items AS item
		SET state = 'queued', updated_at = clock_timestamp()
		FROM woken
		WHERE item.job_id = woken.job_id AND item.state = 'waiting'
	`, limit)
	if err != nil {
		return 0, fmt.Errorf("wake ready embedding inputs: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit embedding input reconciliation: %w", err)
	}
	return fencedUnscoped + reconciled + command.RowsAffected(), nil
}

func (repository *Repository) CompleteAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, runtimeActivationGeneration int64, providerConfigDigest string, vector []float32,
) error {
	_, err := repository.completeAsset(ctx, lease, payload, runtimeActivationGeneration, providerConfigDigest, vector, false)
	return err
}

// TryReuseAsset publishes only an exact proven input match under all current
// completion fences. A miss leaves the item and its live job unchanged.
func (repository *Repository) TryReuseAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, runtimeActivationGeneration int64, providerConfigDigest string,
) (bool, error) {
	return repository.completeAsset(ctx, lease, payload, runtimeActivationGeneration, providerConfigDigest, nil, true)
}

func (repository *Repository) completeAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, runtimeActivationGeneration int64, providerConfigDigest string, vector []float32, reuse bool,
) (bool, error) {
	if err := validateAssetPayload(payload); err != nil {
		return false, err
	}
	if runtimeActivationGeneration < 0 || !digestPattern.MatchString(providerConfigDigest) {
		return false, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin embedding asset completion: %w", err)
	}
	defer rollback(transaction)
	// The runtime activation lock precedes provider and run locks. It shares the
	// installation row used by activation's FOR UPDATE fence, so an old worker
	// cannot publish after a same-digest reactivation either.
	if err := lockRuntimeActivationGenerationTx(ctx, transaction, runtimeActivationGeneration); err != nil {
		return false, err
	}
	if err := lockSharedFactLibraryTx(ctx, transaction, payload.RunID); err != nil {
		return false, err
	}
	scoped, err := prelockEmbeddingWorkScopeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return false, err
	}
	// The provider lock remains before the run lock and is held through vector
	// commit, preserving the existing narrower provider-config publication
	// fence.
	var currentProviderConfigDigest string
	err = transaction.QueryRow(ctx, `
		SELECT provider.config_digest
		FROM carlina.embedding_runs AS run
		JOIN carlina.embedding_spaces AS space ON space.space_id = run.space_id
		JOIN carlina.embedding_provider_profiles AS provider
		  ON provider.provider_id = space.provider_id
		WHERE run.run_id = $1::uuid
		FOR SHARE OF provider
	`, payload.RunID).Scan(&currentProviderConfigDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrRunFenced
	}
	if err != nil {
		return false, fmt.Errorf("lock embedding completion provider configuration: %w", err)
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return false, err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return false, ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run); err != nil {
		return false, err
	}
	if !scoped {
		if fenceErr := embeddingScopeCancellation(ctx, transaction, repository, run); fenceErr != nil && !errors.Is(fenceErr, jobs.ErrCancellationRequested) {
			return false, fenceErr
		}
		if commitErr := transaction.Commit(ctx); commitErr != nil {
			return false, fmt.Errorf("commit schema54 embedding completion fence: %w", commitErr)
		}
		return false, jobs.ErrCancellationRequested
	}
	if currentProviderConfigDigest != providerConfigDigest {
		return false, ErrProviderConfigChanged
	}
	var current bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.assets
			WHERE asset_id = $1::uuid AND library_id = $2::uuid
			  AND current_revision_id = $3::uuid AND state = 'active'
		)
	`, payload.AssetID, run.LibraryID, payload.RevisionID).Scan(&current); err != nil {
		return false, fmt.Errorf("recheck embedding target revision: %w", err)
	}
	if !current {
		return false, ErrEmbeddingTargetOld
	}
	authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction,
		run.ID, payload.AssetID, run.LibraryID, payload.RevisionID)
	if err != nil {
		return false, err
	}
	if !authorized {
		return false, ErrSourceAuthorityLost
	}
	// Source eligibility holds the current asset's share lock through commit.
	// Re-read its focal value with the exact execution witness after that lock.
	var sha *string
	var byteLength, focalRevision *int64
	var currentFocalRevision int64
	var leaseLive bool
	err = transaction.QueryRow(ctx, `
		SELECT item.input_sha256, item.input_byte_length, item.input_focal_revision,
			asset.focal_revision, EXISTS (SELECT 1 FROM carlina.jobs AS job
			  WHERE job.job_id = item.job_id AND job.queue = 'embedding' AND job.kind = 'embedding.asset'
			    AND job.state = 'running' AND job.lease_owner = $6 AND job.lease_token = $7::uuid
			    AND job.lease_expires_at > clock_timestamp())
		FROM carlina.embedding_run_items AS item
		JOIN carlina.assets AS asset ON asset.asset_id = item.asset_id AND asset.library_id = item.library_id
		WHERE item.run_id = $1::uuid AND item.asset_id = $2::uuid AND item.revision_id = $3::uuid
		  AND item.generation_token = $4::uuid AND item.job_id = $5::uuid AND item.state = 'running'
	`, run.ID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID,
		lease.WorkerID, lease.Token).Scan(&sha, &byteLength, &focalRevision, &currentFocalRevision, &leaseLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrRunFenced
	}
	if err != nil {
		return false, fmt.Errorf("read embedding input witness: %w", err)
	}
	if !leaseLive {
		return false, jobs.ErrLeaseLost
	}
	if sha == nil || byteLength == nil || focalRevision == nil || !digestPattern.MatchString(*sha) || *byteLength <= 0 || *focalRevision < 0 {
		return false, ErrInputUnavailable
	}
	if currentFocalRevision != *focalRevision {
		return false, ErrEmbeddingTargetOld
	}
	if reuse {
		command, err := transaction.Exec(ctx, `
 INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,
 publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision,reused_from_run_id)
 SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,donor.dimension,donor.fact_id,
 $6::uuid,$7::uuid,$11,$8::character(64),$9,$10,donor.run_id
 FROM carlina.asset_embeddings donor JOIN carlina.embedding_runs ready ON ready.run_id=donor.run_id
 WHERE donor.library_id=$2::uuid AND donor.space_id=$3::uuid AND donor.asset_id=$4::uuid AND donor.revision_id=$5::uuid
 AND donor.input_sha256=$8::character(64) AND donor.input_byte_length=$9 AND donor.run_id<>$1::uuid
 AND ready.state IN('ready','ready_partial') ORDER BY ready.generation DESC,donor.run_id DESC LIMIT 1`,
			run.ID, run.LibraryID, run.SpaceID, payload.AssetID, payload.RevisionID, lease.JobID, lease.Token, *sha, *byteLength, *focalRevision, runtimeActivationGeneration)
		if err != nil {
			return false, fmt.Errorf("reuse asset embedding fact: %w", err)
		}
		if command.RowsAffected() == 0 {
			return false, nil
		}
	} else {
		dimension, err := runDimension(ctx, transaction, run.ID)
		if err != nil {
			return false, err
		}
		normalized, err := normalizeVector(vector, dimension)
		if err != nil {
			return false, err
		}
		_, err = transaction.Exec(ctx, `WITH fact AS (
 INSERT INTO carlina.embedding_facts(library_id,space_id,asset_id,revision_id,dimension,embedding,input_sha256,input_byte_length,
 origin_focal_revision,origin_run_id,origin_job_id,origin_lease_token,origin_runtime_generation,provider_config_digest,
 derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,
 origin_actor_id,origin_processing_scope)
 SELECT library_id,space_id,$2::uuid,$3::uuid,dimension,$4::vector,$5::character(64),$6,$7,run_id,$8::uuid,$9::uuid,$10,$11::character(64),
 derivative_policy_id,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,
 created_by,carlina.embedding_fact_processing_origin(run_id,$2::uuid)
 FROM carlina.embedding_runs WHERE run_id=$1::uuid RETURNING *)
 INSERT INTO carlina.asset_embeddings(run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,
 publication_job_id,publication_lease_token,publication_runtime_generation,input_sha256,input_byte_length,input_focal_revision)
 SELECT origin_run_id,library_id,space_id,asset_id,revision_id,dimension,fact_id,origin_job_id,origin_lease_token,
 origin_runtime_generation,input_sha256,input_byte_length,origin_focal_revision FROM fact`,
			run.ID, payload.AssetID, payload.RevisionID, vectorLiteral(normalized), *sha, *byteLength, *focalRevision, lease.JobID, lease.Token, runtimeActivationGeneration, providerConfigDigest)
		if err != nil {
			return false, fmt.Errorf("store immutable embedding fact and membership: %w", err)
		}
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'succeeded', finished_at = clock_timestamp(),
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND job_id = $5::uuid
		  AND state = 'running'
	`, run.ID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID)
	if err != nil {
		return false, fmt.Errorf("complete embedding run item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return false, ErrRunFenced
	}
	// The vector and item success are published under the still-running exact
	// lease. Queue success is deliberately the final acknowledgement; schema55
	// also enforces this ordering for direct SQL.
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{
		Result: json.RawMessage(`{"embedded":true}`),
	}); err != nil {
		return false, err
	}
	reusedCount := 0
	if reuse {
		reusedCount = 1
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET succeeded_items = succeeded_items + 1, reused_items = reused_items + $2, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, run.ID, reusedCount); err != nil {
		return false, fmt.Errorf("increment embedding success count: %w", err)
	}
	if err := repository.maybeFinalizeRunTx(ctx, transaction, run.ID); err != nil {
		return false, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit embedding asset completion: %w", err)
	}
	return true, nil
}

// DeferAsset neutrally hands an item back to a later worker generation after
// a provider configuration cutover. It keeps the domain item and durable job
// queued in one transaction without consuming the job's failure budget.
func (repository *Repository) DeferAsset(ctx context.Context, lease jobs.Lease, payload AssetPayload) (jobs.Job, error) {
	return repository.deferAsset(ctx, lease, payload, false)
}

// DeferUnavailableAsset preserves the failure budget for known provider health.
func (repository *Repository) DeferUnavailableAsset(ctx context.Context, lease jobs.Lease, payload AssetPayload) (jobs.Job, error) {
	return repository.deferAsset(ctx, lease, payload, true)
}

func (repository *Repository) deferAsset(ctx context.Context, lease jobs.Lease, payload AssetPayload, unavailable bool) (jobs.Job, error) {
	if err := validateAssetPayload(payload); err != nil {
		return jobs.Job{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin embedding provider handoff: %w", err)
	}
	defer rollback(transaction)
	scoped, err := prelockEmbeddingWorkScopeTx(ctx, transaction, payload.RunID)
	if err != nil {
		return jobs.Job{}, err
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return jobs.Job{}, err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return jobs.Job{}, ErrRunFenced
	}
	if err := enforceRunCreatorAuthorizationTx(ctx, transaction, run); err != nil {
		return jobs.Job{}, err
	}
	if !scoped {
		if fenceErr := embeddingScopeCancellation(ctx, transaction, repository, run); fenceErr != nil && !errors.Is(fenceErr, jobs.ErrCancellationRequested) {
			return jobs.Job{}, fenceErr
		}
		if commitErr := transaction.Commit(ctx); commitErr != nil {
			return jobs.Job{}, fmt.Errorf("commit schema54 embedding handoff fence: %w", commitErr)
		}
		return jobs.Job{}, jobs.ErrCancellationRequested
	}
	{
		authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction, run.ID, payload.AssetID, run.LibraryID, payload.RevisionID)
		if err != nil {
			return jobs.Job{}, err
		}
		if !authorized {
			return jobs.Job{}, ErrSourceAuthorityLost
		}
	}
	failure := jobs.Failure{Code: "embedding.provider_config_changed", Message: "embedding provider configuration changed during work", Retryable: true}
	if unavailable {
		failure.Code = "embedding.provider_unavailable"
		failure.Message = "embedding provider health is unavailable"
	}
	job, err := repository.jobs.DeferTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'queued', error_code = NULL, error_message = NULL,
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND job_id = $5::uuid
		  AND state IN ('queued', 'running')
	`, run.ID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("defer embedding run item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return jobs.Job{}, ErrRunFenced
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit embedding provider handoff: %w", err)
	}
	return job, nil
}

func (repository *Repository) SkipAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, reason string,
) error {
	if err := validateAssetPayload(payload); err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > 200 {
		reason = reason[:200]
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding item skip: %w", err)
	}
	defer rollback(transaction)
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return err
	}
	if run.State != RunBuilding || run.GenerationToken != payload.GenerationToken {
		return ErrRunFenced
	}
	result, _ := json.Marshal(map[string]any{"embedded": false, "skipped": true, "reason": reason})
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: result}); err != nil {
		return err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'skipped', finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND job_id = $5::uuid
		  AND state IN ('queued', 'running')
	`, run.ID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID)
	if err != nil {
		return fmt.Errorf("skip embedding run item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrRunFenced
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET skipped_items = skipped_items + 1, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, run.ID); err != nil {
		return fmt.Errorf("increment embedding skip count: %w", err)
	}
	if err := repository.maybeFinalizeRunTx(ctx, transaction, run.ID); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding item skip: %w", err)
	}
	return nil
}

func (repository *Repository) FailAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, failure jobs.Failure,
) (jobs.Job, error) {
	if err := validateAssetPayload(payload); err != nil {
		return jobs.Job{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin embedding item failure: %w", err)
	}
	defer rollback(transaction)
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return jobs.Job{}, err
	}
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	switch job.State {
	case jobs.StateQueued:
		_, err = transaction.Exec(ctx, `
			UPDATE carlina.embedding_run_items
			SET state = 'queued', updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND asset_id = $2::uuid AND job_id = $3::uuid
			  AND state IN ('queued', 'running')
		`, run.ID, payload.AssetID, lease.JobID)
	case jobs.StateDead:
		command, updateErr := transaction.Exec(ctx, `
			UPDATE carlina.embedding_run_items
			SET state = 'failed', error_code = $4, error_message = $5,
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND asset_id = $2::uuid AND job_id = $3::uuid
			  AND state IN ('queued', 'running')
		`, run.ID, payload.AssetID, lease.JobID, job.LastErrorCode, job.LastErrorMessage)
		err = updateErr
		if err == nil && command.RowsAffected() == 1 {
			_, err = transaction.Exec(ctx, `
				UPDATE carlina.embedding_runs
				SET failed_items = failed_items + 1, updated_at = clock_timestamp()
				WHERE run_id = $1::uuid
			`, run.ID)
		}
	case jobs.StateCancelled:
		command, updateErr := transaction.Exec(ctx, `
			UPDATE carlina.embedding_run_items
			SET state = 'cancelled', finished_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND asset_id = $2::uuid AND job_id = $3::uuid
			  AND state IN ('queued', 'running')
		`, run.ID, payload.AssetID, lease.JobID)
		err = updateErr
		if err == nil && command.RowsAffected() == 1 && run.State == RunBuilding {
			_, err = transaction.Exec(ctx, `
				UPDATE carlina.embedding_runs
				SET skipped_items = skipped_items + 1, updated_at = clock_timestamp()
				WHERE run_id = $1::uuid
			`, run.ID)
		}
	default:
		return jobs.Job{}, fmt.Errorf("unexpected embedding failure job state %q", job.State)
	}
	if err != nil {
		return jobs.Job{}, fmt.Errorf("record embedding item failure state: %w", err)
	}
	if run.State == RunBuilding {
		if err := repository.maybeFinalizeRunTx(ctx, transaction, run.ID); err != nil {
			return jobs.Job{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit embedding item failure: %w", err)
	}
	return job, nil
}

// FailRun records a build or purge attempt failure together with its run
// lifecycle transition. A terminal durable-job failure must never leave a run
// indefinitely claiming to be building or purging.
func (repository *Repository) FailRun(ctx context.Context, lease jobs.Lease,
	payload RunPayload, failure jobs.Failure,
) (jobs.Job, error) {
	if err := validateRunPayload(payload); err != nil {
		return jobs.Job{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin embedding run failure: %w", err)
	}
	defer rollback(transaction)
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return jobs.Job{}, err
	}
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateDead && run.GenerationToken == payload.GenerationToken {
		expectedState := RunBuilding
		if job.Kind == JobKindPurgeRun {
			expectedState = RunPurging
		} else if job.Kind != JobKindBuildRun {
			return jobs.Job{}, fmt.Errorf("unexpected embedding run job kind %q", job.Kind)
		}
		if run.State == expectedState {
			cancelledItems, cancelErr := cancelRunWork(ctx, transaction, run.ID)
			if cancelErr != nil {
				return jobs.Job{}, cancelErr
			}
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.embedding_runs
				SET state = 'failed', generation_token = gen_random_uuid(),
					skipped_items = skipped_items + $2,
					enumeration_complete = CASE WHEN $3 = 'building' THEN true ELSE enumeration_complete END,
					finished_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE run_id = $1::uuid AND state = $3
			`, run.ID, cancelledItems, expectedState); err != nil {
				return jobs.Job{}, fmt.Errorf("fail terminal embedding run: %w", err)
			}
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit embedding run failure: %w", err)
	}
	return job, nil
}

func (repository *Repository) PurgeChunk(ctx context.Context, lease jobs.Lease,
	payload RunPayload, limit int,
) (bool, int64, error) {
	if err := validateRunPayload(payload); err != nil {
		return false, 0, err
	}
	if limit == 0 {
		limit = 1000
	}
	if limit < 1 || limit > 10_000 {
		return false, 0, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return false, 0, fmt.Errorf("begin embedding purge chunk: %w", err)
	}
	defer rollback(transaction)
	if err := lockSharedFactLibraryTx(ctx, transaction, payload.RunID); err != nil {
		return false, 0, err
	}
	run, err := lockEmbeddingWorkRunTx(ctx, transaction, payload.RunID)
	if err != nil {
		return false, 0, err
	}
	if run.State != RunPurging || run.GenerationToken != payload.GenerationToken {
		return false, 0, ErrRunFenced
	}
	command, err := transaction.Exec(ctx, `
		DELETE FROM carlina.asset_embeddings
		WHERE ctid IN (
			SELECT ctid FROM carlina.asset_embeddings
			WHERE run_id = $1::uuid LIMIT $2
		)
	`, run.ID, limit)
	if err != nil {
		return false, 0, fmt.Errorf("delete embedding vector chunk: %w", err)
	}
	if err := deleteUnreferencedFactsTx(ctx, transaction, run.LibraryID, limit); err != nil {
		return false, 0, err
	}
	deleted := command.RowsAffected()
	complete := deleted < int64(limit)
	if complete {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_runs
			SET state = 'purged', purged_at = clock_timestamp(),
				finished_at = COALESCE(finished_at, clock_timestamp()),
				updated_at = clock_timestamp()
			WHERE run_id = $1::uuid
		`, run.ID); err != nil {
			return false, 0, fmt.Errorf("finish embedding run purge: %w", err)
		}
	} else {
		continuation, _ := json.Marshal(payload)
		if _, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: Queue, Kind: JobKindPurgeRun, Payload: continuation, Priority: 20,
			IdempotencyKey: "embedding.purge:" + run.ID + ":" + payload.GenerationToken + ":after:" + lease.JobID,
			MaxAttempts:    20,
		}); err != nil {
			return false, 0, fmt.Errorf("enqueue embedding purge continuation: %w", err)
		}
	}
	result, _ := json.Marshal(map[string]any{"deleted": deleted, "complete": complete})
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: result}); err != nil {
		return false, 0, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return false, 0, fmt.Errorf("commit embedding purge chunk: %w", err)
	}
	return complete, deleted, nil
}

func (repository *Repository) maybeFinalizeRunTx(ctx context.Context, transaction pgx.Tx, runID string) error {
	var run managedRun
	var enumerationComplete, activateWhenReady bool
	var createdBy string
	if err := transaction.QueryRow(ctx, `
		SELECT run_id::text, library_id::text, space_id::text, generation_token::text, generation,
			state, total_items, succeeded_items, failed_items, skipped_items,
			enumeration_complete, activate_when_ready, created_by::text
		FROM carlina.embedding_runs WHERE run_id = $1::uuid FOR UPDATE
	`, runID).Scan(&run.ID, &run.LibraryID, &run.SpaceID, &run.GenerationToken, &run.Generation,
		&run.State, &run.TotalItems, &run.SucceededItems, &run.FailedItems,
		&run.SkippedItems, &enumerationComplete, &activateWhenReady, &createdBy); err != nil {
		return fmt.Errorf("lock embedding run finalization: %w", err)
	}
	if run.State != RunBuilding || !enumerationComplete ||
		run.SucceededItems+run.FailedItems+run.SkippedItems != run.TotalItems {
		return nil
	}
	state := RunReady
	if run.FailedItems+run.SkippedItems > 0 {
		state = RunReadyPartial
	}
	if run.TotalItems > 0 && run.SucceededItems == 0 {
		state = RunFailed
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET state = $2, finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, run.ID, state); err != nil {
		return fmt.Errorf("finalize embedding run: %w", err)
	}
	if !activateWhenReady || (state != RunReady && state != RunReadyPartial) {
		return nil
	}
	var authorized, providerActive bool
	if err := transaction.QueryRow(ctx, `
		SELECT
			EXISTS (
				SELECT 1 FROM carlina.users AS actor
				LEFT JOIN carlina.library_memberships AS membership
				  ON membership.library_id = $2::uuid
				 AND membership.user_id = actor.user_id AND membership.state = 'active'
				WHERE actor.user_id = $1::uuid AND actor.state = 'active'
				  AND (actor.system_role = 'admin' OR membership.role IN ('owner', 'manager'))
			),
			EXISTS (
				SELECT 1 FROM carlina.embedding_spaces AS space
				JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
				WHERE space.space_id = $3::uuid AND provider.state = 'active' AND space.state = 'active'
			)
	`, createdBy, run.LibraryID, run.SpaceID).Scan(&authorized, &providerActive); err != nil {
		return fmt.Errorf("reauthorize automatic embedding activation: %w", err)
	}
	if !authorized || !providerActive {
		return nil
	}
	command, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_embedding_bindings (
			library_id, run_id, space_id, activated_by, activation_source
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'automatic')
		ON CONFLICT (library_id) DO UPDATE
		SET run_id = EXCLUDED.run_id, space_id = EXCLUDED.space_id,
			activated_by = EXCLUDED.activated_by, activation_source = 'automatic', activated_at = clock_timestamp()
		WHERE EXISTS (
			SELECT 1 FROM carlina.embedding_runs AS active_run
			WHERE active_run.run_id = carlina.library_embedding_bindings.run_id
			  AND active_run.generation < $5
		)
		AND (
			carlina.library_embedding_bindings.activation_source = 'automatic'
			OR carlina.library_embedding_bindings.activated_at < (
				SELECT created_at FROM carlina.embedding_runs WHERE run_id = $2::uuid
			)
		)
	`, run.LibraryID, run.ID, run.SpaceID, createdBy, run.Generation)
	if err != nil {
		return fmt.Errorf("automatically activate embedding run: %w", err)
	}
	if command.RowsAffected() == 0 {
		// A newer (or later manually selected) binding won. Consume this run's
		// one-shot autoactivation intent now; otherwise purging that winner could
		// let this already-superseded historical run resurrect on a later probe.
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.embedding_runs
			SET activate_when_ready = false, updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND activate_when_ready
		`, run.ID); err != nil {
			return fmt.Errorf("consume superseded automatic embedding activation: %w", err)
		}
		return nil
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET activated_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, run.ID); err != nil {
		return fmt.Errorf("record automatic embedding activation: %w", err)
	}
	return nil
}

func runDimension(ctx context.Context, transaction pgx.Tx, runID string) (int, error) {
	var dimension int
	if err := transaction.QueryRow(ctx, `
		SELECT dimension FROM carlina.embedding_runs WHERE run_id = $1::uuid
	`, runID).Scan(&dimension); err != nil {
		return 0, fmt.Errorf("read embedding run dimension: %w", err)
	}
	return dimension, nil
}

func validateRunPayload(payload RunPayload) error {
	if !uuidPattern.MatchString(payload.RunID) || !uuidPattern.MatchString(payload.GenerationToken) {
		return ErrInvalidInput
	}
	return nil
}

func validateAssetPayload(payload AssetPayload) error {
	if err := validateRunPayload(RunPayload{RunID: payload.RunID, GenerationToken: payload.GenerationToken}); err != nil {
		return err
	}
	if !uuidPattern.MatchString(payload.AssetID) || !uuidPattern.MatchString(payload.RevisionID) {
		return ErrInvalidInput
	}
	return nil
}

func vectorLiteral(vector []float32) string {
	buffer := make([]byte, 0, len(vector)*12)
	buffer = append(buffer, '[')
	for index, value := range vector {
		if index > 0 {
			buffer = append(buffer, ',')
		}
		buffer = strconv.AppendFloat(buffer, float64(value), 'g', -1, 32)
	}
	buffer = append(buffer, ']')
	return string(buffer)
}
