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
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// PictureFailedCode marks a photo whose preview could not be made. It counts as
// changed once it has a preview after all.
const PictureFailedCode = "embedding.input_failed"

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
	run, err := repository.lockWorkTx(ctx, transaction, payload, true)
	if err != nil {
		return ExpansionResult{}, err
	}
	if err := requireBuildLeaseTx(ctx, transaction, lease, payload); err != nil {
		return ExpansionResult{}, err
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
		SELECT asset_id::text
		FROM carlina.embedding_run_items
		WHERE run_id = $1::uuid AND generation_token = $2::uuid AND state = 'pending'
		ORDER BY asset_id
		LIMIT $3
	`, run.ID, run.GenerationToken, limit+1)
	if err != nil {
		return ExpansionResult{}, fmt.Errorf("page current embedding targets: %w", err)
	}
	assetIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return ExpansionResult{}, fmt.Errorf("page current embedding targets: %w", err)
	}
	hasMore := len(assetIDs) > limit
	if hasMore {
		assetIDs = assetIDs[:limit]
	}
	targets, err := loadExpansionTargetsTx(ctx, transaction, run.managedRun, assetIDs)
	if err != nil {
		return ExpansionResult{}, err
	}
	shared := make([]expansionTarget, 0, len(assetIDs))
	createdItems := 0
	for _, assetID := range assetIDs {
		target := targets[assetID]
		eligible := target.Eligible
		if eligible && target.SourceBound {
			eligible, err = processingItemEligibleTx(ctx, transaction, run.ID, assetID, run.LibraryID, target.RevisionID, false)
			if err != nil {
				return ExpansionResult{}, err
			}
		}
		if !eligible {
			if err := skipPendingAssetTx(ctx, transaction, run.managedRun, assetID); err != nil {
				return ExpansionResult{}, err
			}
			continue
		}
		if run.usable() && target.FactID != "" {
			shared = append(shared, target)
			continue
		}
		assetPayload, _ := json.Marshal(AssetPayload{
			RunID: run.ID, GenerationToken: run.GenerationToken,
			AssetID: assetID, RevisionID: target.RevisionID,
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
			SET state = 'queued', job_id = $4::uuid, processing_eligible = true, updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND generation_token = $2::uuid AND asset_id = $3::uuid AND state = 'pending'
		`, run.ID, run.GenerationToken, assetID, enqueued.Job.ID)
		if err != nil {
			return ExpansionResult{}, fmt.Errorf("schedule embedding run item: %w", err)
		}
		if command.RowsAffected() != 1 {
			return ExpansionResult{}, ErrRunFenced
		}
		createdItems++
	}
	if err := shareVectorsTx(ctx, transaction, run.managedRun, lease, shared); err != nil {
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
		RunID: run.ID, CreatedItems: createdItems, ReusedItems: len(shared), EnumerationComplete: complete,
	}
	if hasMore {
		continuationPayload, _ := json.Marshal(payload)
		enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: Queue, Kind: JobKindBuildRun, Payload: continuationPayload, Priority: 10,
			IdempotencyKey: "embedding.run_build:" + run.ID + ":" + run.GenerationToken + ":after:" + assetIDs[len(assetIDs)-1],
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

// skipPendingAssetTx leaves a photo out that may not be read any more. It has no
// job yet, so the numbers of the run are kept right here.
func skipPendingAssetTx(ctx context.Context, transaction pgx.Tx, run managedRun, assetID string) error {
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'skipped', finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND generation_token = $3::uuid AND state = 'pending'
	`, run.ID, assetID, run.GenerationToken)
	if err != nil {
		return fmt.Errorf("skip pending embedding item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrRunFenced
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET skipped_items = skipped_items + 1, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND generation_token = $2::uuid AND state = 'building'
	`, run.ID, run.GenerationToken); err != nil {
		return fmt.Errorf("increment embedding skip count: %w", err)
	}
	return nil
}

// currentAssetSourceAuthorityTx is the worker-time source authority predicate.
// Keep the source graph in access.CurrentAssetSourceVisibilitySQL so reads,
// previews, and provider egress cannot diverge over time.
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

// requireAssetWorkTx makes sure that a job still belongs to the worker, and that
// its photo has the same revision, is not in the trash and may still be read.
func (repository *Repository) requireAssetWorkTx(ctx context.Context, transaction pgx.Tx,
	lease jobs.Lease, payload AssetPayload, libraryID string,
) error {
	var leaseLive, itemRunning, current bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM carlina.jobs
			WHERE job_id = $1::uuid AND queue = 'embedding' AND kind = 'embedding.asset'
			  AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid
			  AND lease_expires_at > clock_timestamp()
		), EXISTS (
			SELECT FROM carlina.embedding_run_items
			WHERE run_id = $4::uuid AND asset_id = $5::uuid AND revision_id = $6::uuid
			  AND generation_token = $7::uuid AND job_id = $1::uuid AND state = 'running'
		), EXISTS (
			SELECT FROM carlina.assets AS asset
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = asset.current_revision_id AND revision.asset_id = asset.asset_id
			WHERE asset.asset_id = $5::uuid AND asset.library_id = $8::uuid
			  AND asset.current_revision_id = $6::uuid
			  AND asset.state = 'active' AND revision.state = 'ready'
		)
	`, lease.JobID, lease.WorkerID, lease.Token, payload.RunID, payload.AssetID, payload.RevisionID,
		payload.GenerationToken, libraryID).Scan(&leaseLive, &itemRunning, &current); err != nil {
		return fmt.Errorf("check embedding work: %w", err)
	}
	switch {
	case !leaseLive:
		return jobs.ErrLeaseLost
	case !itemRunning:
		return ErrRunFenced
	case !current:
		return ErrEmbeddingTargetOld
	}
	authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction,
		payload.RunID, payload.AssetID, libraryID, payload.RevisionID)
	if err != nil {
		return err
	}
	if !authorized {
		return ErrSourceAuthorityLost
	}
	return nil
}

func startItemTx(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, payload AssetPayload) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'running', updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND revision_id = $3::uuid
		  AND generation_token = $4::uuid AND job_id = $5::uuid AND state = 'queued'
	`, payload.RunID, payload.AssetID, payload.RevisionID, payload.GenerationToken, lease.JobID); err != nil {
		return fmt.Errorf("start embedding run item: %w", err)
	}
	return nil
}

// BeginAsset returns the picture and the model for a photo. If the photo has no
// medium preview yet, it asks for one, lets the job wait and returns
// ErrPictureMissing. The worker then has nothing more to do with this job.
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
	run, err := repository.lockWorkTx(ctx, transaction, payload.run(), false)
	if err != nil {
		return EmbeddingInput{}, err
	}
	if err := startItemTx(ctx, transaction, lease, payload); err != nil {
		return EmbeddingInput{}, err
	}
	if err := repository.requireAssetWorkTx(ctx, transaction, lease, payload, run.LibraryID); err != nil {
		return EmbeddingInput{}, err
	}
	if run.retired() {
		return EmbeddingInput{}, ErrEmbeddingRetired
	}
	if !run.usable() {
		return EmbeddingInput{}, ErrEmbeddingUnavailable
	}
	var input EmbeddingInput
	input.Space, err = scanSpace(transaction.QueryRow(ctx, `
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
	`, run.SpaceID))
	if err != nil {
		return EmbeddingInput{}, fmt.Errorf("read embedding work space: %w", err)
	}
	input.Picture, err = previews.Find(ctx, transaction, payload.RevisionID, media.PreviewMedium)
	if errors.Is(err, previews.ErrNotFound) {
		return EmbeddingInput{}, repository.waitForPicture(ctx, transaction, lease, payload)
	}
	if err != nil {
		return EmbeddingInput{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return EmbeddingInput{}, fmt.Errorf("commit embedding asset start: %w", err)
	}
	return input, nil
}

// waitForPicture asks for the previews of a photo, lets its job wait and commits.
// It always returns an error: ErrPictureMissing when all of that worked.
// WakeReadyInputs finds the job again.
func (repository *Repository) waitForPicture(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, payload AssetPayload) error {
	states, err := previews.Request(ctx, transaction, []string{payload.AssetID}, false, previews.PriorityAI)
	if err != nil {
		return err
	}
	state, possible := states[payload.AssetID]
	if !possible {
		return ErrSourceAuthorityLost
	}
	if state == previews.Failed {
		return ErrPictureFailed
	}
	if _, err := repository.jobs.WaitTx(ctx, transaction, lease, jobs.Failure{
		Code: "embedding.input_pending", Message: "the preview of the photo is not ready yet",
	}); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items SET state = 'waiting', updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'running'`, lease.JobID); err != nil {
		return fmt.Errorf("let an embedding run item wait: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding asset wait: %w", err)
	}
	return ErrPictureMissing
}

// PictureLost replaces a preview whose file is not in its store. BeginAsset then
// lets the photo wait for the new one.
func (repository *Repository) PictureLost(ctx context.Context, previewID string) error {
	return previews.New(repository.pool, repository.jobs).MissingFile(ctx, previewID)
}

// AuthorizeAssetEgress is the last check before the picture leaves for a
// provider. It does not keep a transaction open while the picture is on its way:
// that would neither stop a request that has been sent nor make it part of the
// transaction. The digest names the destination and the key that the worker is
// about to use.
func (repository *Repository) AuthorizeAssetEgress(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, providerConfigDigest string,
) error {
	if err := validateAssetPayload(payload); err != nil {
		return err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding provider egress authorization: %w", err)
	}
	defer rollback(transaction)
	run, err := repository.lockWorkTx(ctx, transaction, payload.run(), false)
	if err != nil {
		return err
	}
	if run.ProviderConfigDigest != providerConfigDigest || run.retired() {
		return ErrProviderConfigChanged
	}
	if err := repository.requireAssetWorkTx(ctx, transaction, lease, payload, run.LibraryID); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding provider egress authorization: %w", err)
	}
	return nil
}

// reconcileTerminalEmbeddingWorkTx brings runs into line with jobs that the queue
// has given up or cancelled on its own, for example after a worker died. The
// queue knows nothing about runs. Runs are locked first, then jobs and items, as
// everywhere else.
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

// WakeReadyInputs ends runs that nobody else would end, and puts the photos back
// into the queue that waited for a preview. The worker calls it before it looks
// for work.
//
// A photo wakes up when its preview is there, and also when nobody makes one any
// more: BeginAsset then finds out whether the preview failed, the photo is gone
// or its source was withdrawn.
func (repository *Repository) WakeReadyInputs(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 10_000 {
		return 0, ErrInvalidInput
	}
	ended, err := repository.endOutdatedRuns(ctx, limit)
	if err != nil {
		return 0, err
	}
	var changed int64
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if changed, err = repository.reconcileTerminalEmbeddingWorkTx(ctx, transaction, limit); err != nil {
			return err
		}
		command, err := transaction.Exec(ctx, `
			WITH ready AS (
				SELECT job.job_id
				FROM carlina.embedding_run_items AS item
				JOIN carlina.jobs AS job ON job.job_id = item.job_id AND job.state = 'waiting'
				WHERE item.state = 'waiting' AND (
					EXISTS (
						SELECT FROM carlina.previews AS picture
						WHERE picture.revision_id = item.revision_id AND picture.size = 'medium'
					) OR NOT EXISTS (
						SELECT FROM carlina.jobs AS making
						WHERE making.idempotency_key = 'preview:' || item.asset_id AND making.finished_at IS NULL
					)
				)
				LIMIT $1
				FOR UPDATE OF job SKIP LOCKED
			), woken AS (
				UPDATE carlina.jobs AS job
				SET state = 'queued', available_at = clock_timestamp(),
					last_error_code = NULL, last_error_message = NULL, updated_at = clock_timestamp()
				FROM ready WHERE job.job_id = ready.job_id
				RETURNING job.job_id
			)
			UPDATE carlina.embedding_run_items AS item
			SET state = 'queued', updated_at = clock_timestamp()
			FROM woken WHERE item.job_id = woken.job_id
		`, limit)
		if err != nil {
			return fmt.Errorf("wake photos that have a preview: %w", err)
		}
		changed += command.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return ended + changed, nil
}

// TryReuseAsset takes over the vector that the revision already has in this
// space. It reports false, and changes nothing, when there is none.
func (repository *Repository) TryReuseAsset(ctx context.Context, lease jobs.Lease, payload AssetPayload) (bool, error) {
	if err := validateAssetPayload(payload); err != nil {
		return false, err
	}
	var known bool
	if err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM carlina.embedding_runs AS run
			JOIN carlina.embedding_facts AS fact ON fact.space_id = run.space_id
			WHERE run.run_id = $1::uuid AND fact.revision_id = $2::uuid
		)`, payload.RunID, payload.RevisionID).Scan(&known); err != nil {
		return false, fmt.Errorf("look for an existing embedding vector: %w", err)
	}
	if !known {
		return false, nil
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin embedding vector reuse: %w", err)
	}
	defer rollback(transaction)
	run, err := repository.lockWorkTx(ctx, transaction, payload.run(), true)
	if err != nil {
		return false, err
	}
	if !run.usable() {
		return false, nil // BeginAsset tells the worker what happens to the job.
	}
	if err := startItemTx(ctx, transaction, lease, payload); err != nil {
		return false, err
	}
	if err := repository.requireAssetWorkTx(ctx, transaction, lease, payload, run.LibraryID); err != nil {
		return false, err
	}
	published, err := publishVectorTx(ctx, transaction, run.managedRun, lease, payload)
	if err != nil || !published {
		return false, err
	}
	return true, repository.finishAssetTx(ctx, transaction, lease, payload, true)
}

// CompleteAsset publishes the vector that the provider made from the picture.
// From then on it belongs to the revision and the model, whatever happens to the
// picture.
func (repository *Repository) CompleteAsset(ctx context.Context, lease jobs.Lease,
	payload AssetPayload, input EmbeddingInput, vector []float32,
) error {
	if err := validateAssetPayload(payload); err != nil {
		return err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin embedding asset completion: %w", err)
	}
	defer rollback(transaction)
	run, err := repository.lockWorkTx(ctx, transaction, payload.run(), true)
	if err != nil {
		return err
	}
	if run.ProviderConfigDigest != input.Space.ProviderConfigDigest {
		return ErrProviderConfigChanged
	}
	if err := repository.requireAssetWorkTx(ctx, transaction, lease, payload, run.LibraryID); err != nil {
		return err
	}
	dimension, err := runDimension(ctx, transaction, run.ID)
	if err != nil {
		return err
	}
	normalized, err := normalizeVector(vector, dimension)
	if err != nil {
		return err
	}
	// Another run may have published a vector of this revision in the meantime.
	// The first one stays.
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.embedding_facts (
			library_id, space_id, asset_id, revision_id, dimension, embedding, input_sha256,
			origin_run_id, origin_job_id, origin_lease_token, provider_config_digest,
			origin_actor_id, origin_processing_scope
		)
		SELECT library_id, space_id, $2::uuid, $3::uuid, dimension, $4::vector, $5::character(64),
			run_id, $6::uuid, $7::uuid, $8::character(64),
			created_by, carlina.embedding_fact_processing_origin(run_id, $2::uuid)
		FROM carlina.embedding_runs WHERE run_id = $1::uuid
		ON CONFLICT (space_id, revision_id) DO NOTHING
	`, run.ID, payload.AssetID, payload.RevisionID, vectorLiteral(normalized), input.Picture.SHA256,
		lease.JobID, lease.Token, run.ProviderConfigDigest); err != nil {
		return fmt.Errorf("store embedding vector: %w", err)
	}
	published, err := publishVectorTx(ctx, transaction, run.managedRun, lease, payload)
	if err != nil {
		return err
	}
	if !published {
		return ErrRunFenced
	}
	return repository.finishAssetTx(ctx, transaction, lease, payload, false)
}

// finishAssetTx ends the work for a photo whose vector has just been published,
// and commits. The job comes last: the database lets it succeed only with a
// published vector.
func (repository *Repository) finishAssetTx(ctx context.Context, transaction pgx.Tx,
	lease jobs.Lease, payload AssetPayload, reused bool,
) error {
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_run_items
		SET state = 'succeeded', finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid AND asset_id = $2::uuid AND job_id = $3::uuid AND state = 'running'
	`, payload.RunID, payload.AssetID, lease.JobID)
	if err != nil {
		return fmt.Errorf("complete embedding run item: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrRunFenced
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{
		Result: json.RawMessage(`{"embedded":true}`),
	}); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_runs
		SET succeeded_items = succeeded_items + 1, reused_items = reused_items + $2::boolean::integer,
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid
	`, payload.RunID, reused); err != nil {
		return fmt.Errorf("increment embedding success count: %w", err)
	}
	if err := repository.maybeFinalizeRunTx(ctx, transaction, payload.RunID); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit embedding asset completion: %w", err)
	}
	return nil
}

// DeferAsset puts an item back into the queue after its provider was changed. It keeps the domain item and durable job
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
	run, err := repository.lockWorkTx(ctx, transaction, payload.run(), false)
	if err != nil {
		return jobs.Job{}, err
	}
	authorized, err := repository.currentAssetSourceAuthorityTx(ctx, transaction, run.ID, payload.AssetID, run.LibraryID, payload.RevisionID)
	if err != nil {
		return jobs.Job{}, err
	}
	if !authorized {
		return jobs.Job{}, ErrSourceAuthorityLost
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
	var libraryID string
	if err := transaction.QueryRow(ctx, `
		SELECT library_id::text FROM carlina.embedding_runs WHERE run_id = $1::uuid`, payload.RunID).Scan(&libraryID); err != nil {
		return false, 0, embeddingWorkFence(err)
	}
	if err := lockSearchLibraryTx(ctx, transaction, libraryID); err != nil {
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
	if err := validateRunPayload(payload.run()); err != nil {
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
