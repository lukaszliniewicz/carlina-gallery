package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// SourceInputRequest is the worker-revalidated snapshot used to publish a
// reacquired physical input for an immutable source revision. The selection
// fields describe the current policy observed by this source-owned open; they
// are not copied from an older materialization snapshot.
type SourceInputRequest struct {
	SourceCacheRequest
	RevisionID          string
	SHA256              string
	SelectionPolicyID   string
	SelectionGeneration int64
	SelectionDigest     string
}

// RevisionSourceInput returns a safe physical input for one owned media job.
// A non-nil DeferredJob means this transaction already neutral-deferred the
// consumer, so its worker must record that state and must not fail the job.
type RevisionSourceInput struct {
	BackendKey  string
	ObjectKey   string
	Hold        *SourceInputHold
	DeferredJob *jobs.Job
}

const (
	sourceInputPendingCode        = "media.input_pending"
	sourceInputPendingMessage     = "temporary source input is pending"
	revisionSourceInputRetryDelay = 2 * time.Second
	// Preview jobs are woken when their original arrives, so hundreds of them
	// can wait without asking every other second.
	previewSourceInputRetryDelay = time.Minute
	revisionSourceInputPriority  = int16(70)
)

type revisionSourceTarget struct {
	RevisionID       string
	AssetID          string
	LibraryID        string
	BlobID           string
	BackendKey       string
	ObjectKey        string
	Purpose          string
	SHA256           string
	Bytes            int64
	MediaType        string
	SourceFilename   string
	State            string
	SourceModifiedAt sql.NullTime
}

type revisionSourceInputHead struct {
	MaterializationID    string
	AcquisitionJobID     string
	AcquisitionGen       int64
	InputID              sql.NullString
	SourceObjectID       string
	SourceBindingID      string
	BindingKind          string
	SourceETag           string
	SourceBytes          int64
	SourceMediaType      string
	SourceName           string
	SourceModifiedAt     sql.NullTime
	ObjectETag           string
	ObjectBytes          int64
	ObjectMediaType      string
	ObjectName           string
	ObjectModifiedAt     sql.NullTime
	SelectionPolicyID    string
	SelectionGeneration  int64
	SelectionDigest      string
	MaterializationState string
}

func (repository *Repository) AcquireRevisionSourceInput(
	ctx context.Context,
	consumer jobs.Lease,
	revisionID string,
) (RevisionSourceInput, error) {
	if repository == nil || repository.pool == nil || repository.jobs == nil ||
		!uuidPattern.MatchString(revisionID) || !uuidPattern.MatchString(consumer.JobID) ||
		!uuidPattern.MatchString(consumer.Token) || strings.TrimSpace(consumer.WorkerID) == "" {
		return RevisionSourceInput{}, ErrInvalidSourceInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("begin revision source input acquisition: %w", err)
	}
	defer rollback(transaction)
	assetID, libraryID, err := discoverRevisionSourceIdentity(ctx, transaction, revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionSourceInput{}, ErrNotFound
	}
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("identify revision source input target: %w", err)
	}
	bindingKind, err := access.LockInspectionSourceBinding(ctx, transaction, assetID, libraryID)
	if err != nil {
		return RevisionSourceInput{}, err
	}
	if err := lockRevisionSourceLibrary(ctx, transaction, libraryID); err != nil {
		return RevisionSourceInput{}, err
	}
	target, err := lockCurrentRevisionSourceTarget(ctx, transaction, revisionID, assetID, libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionSourceInput{}, ErrNotFound
	}
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("lock current revision source input target: %w", err)
	}
	if err := lockAndRequireRevisionSourceAuthority(ctx, transaction, target, bindingKind); err != nil {
		return RevisionSourceInput{}, err
	}
	consumerJob, err := repository.lockSourceInputLeaseTx(ctx, transaction, consumer, false)
	if err != nil {
		return RevisionSourceInput{}, err
	}
	if consumerJob.Queue != "media" {
		return RevisionSourceInput{}, ErrNotFound
	}
	retryDelay := revisionSourceInputRetryDelay
	if consumerJob.Kind == "media.preview" {
		retryDelay = previewSourceInputRetryDelay
	}
	owned, err := currentMediaJobOwnsRevisionTx(ctx, transaction, consumerJob, target)
	if err != nil {
		return RevisionSourceInput{}, err
	}
	if !owned {
		return RevisionSourceInput{}, ErrNotFound
	}
	if target.Purpose == "original" || target.Purpose == "cache" {
		if err := transaction.Commit(ctx); err != nil {
			return RevisionSourceInput{}, fmt.Errorf("commit managed revision input acquisition: %w", err)
		}
		return RevisionSourceInput{BackendKey: target.BackendKey, ObjectKey: target.ObjectKey}, nil
	}
	if target.Purpose != "source" || !sourceWitnessKeyMatches(target) {
		return RevisionSourceInput{}, ErrSourceInputUnavailable
	}
	budget, err := lockSourceInputBudgetTx(ctx, transaction, target.BackendKey, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionSourceInput{}, ErrSourceInputUnavailable
	}
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("lock revision source input budget: %w", err)
	}
	head, err := lockRevisionSourceInputHead(ctx, transaction, target)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionSourceInput{}, ErrSourceAuthorityLost
	}
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("lock revision source input head: %w", err)
	}
	if !revisionSourceHeadMatchesTarget(head, target) {
		return RevisionSourceInput{}, ErrSourceAuthorityLost
	}
	if head.InputID.Valid {
		reservation, readErr := sourceInputByIDTx(ctx, transaction, head.InputID.String, false)
		if readErr == nil && reservation.State == SourceInputReady &&
			reservation.StoreID == budget.StoreID && reservation.BackendKey == target.BackendKey &&
			reservation.ProducerJobID == head.AcquisitionJobID &&
			reservation.ReservedBytes == target.Bytes && reservation.SHA256 == target.SHA256 {
			hold, holdErr := repository.HoldSourceInputTx(ctx, transaction, consumer, reservation.InputID)
			if errors.Is(holdErr, ErrSourceInputCapacity) {
				return deferRevisionSourceConsumer(ctx, transaction, repository.jobs, consumer, retryDelay)
			}
			if holdErr != nil {
				return RevisionSourceInput{}, holdErr
			}
			if err := transaction.Commit(ctx); err != nil {
				return RevisionSourceInput{}, fmt.Errorf("commit revision source input hold: %w", err)
			}
			return RevisionSourceInput{BackendKey: hold.Reservation.BackendKey,
				ObjectKey: hold.Reservation.ObjectKey, Hold: &hold}, nil
		}
		if readErr != nil && !errors.Is(readErr, pgx.ErrNoRows) {
			return RevisionSourceInput{}, fmt.Errorf("read current revision source input: %w", readErr)
		}
		if readErr == nil && reservation.State != SourceInputReclaiming {
			if reservation.State != SourceInputStaging {
				return RevisionSourceInput{}, ErrSourceInputUnavailable
			}
		}
	}
	acquisitionState, longOver, err := revisionSourceAcquisitionJobState(ctx, transaction, head.AcquisitionJobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionSourceInput{}, ErrSourceInputUnavailable
	}
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("read source input acquisition state: %w", err)
	}
	inheritedPriority := max(revisionSourceInputPriority, consumerJob.Priority)
	switch acquisitionState {
	case "queued":
		// The current authorized consumer lends its priority only to this
		// queued head. Skip locked work rather than waiting for a producer job
		// behind the budget/head locks; a concurrent claim remains untouched.
		if _, err := transaction.Exec(ctx, `
			WITH candidate AS (
				SELECT acquisition.job_id
				FROM carlina.jobs AS acquisition
				JOIN carlina.source_revision_inputs AS head
				  ON head.acquisition_job_id = acquisition.job_id
				WHERE head.revision_id = $2::uuid AND head.library_id = $3::uuid
				  AND head.materialization_id = $4::uuid
				  AND head.acquisition_generation = $5
				  AND head.acquisition_job_id = $6::uuid
				  AND acquisition.payload ->> 'revision_id' = head.revision_id::text
				  AND acquisition.queue = 'source' AND acquisition.kind = 'source.input'
				  AND acquisition.state = 'queued' AND acquisition.priority < $1::smallint
				FOR UPDATE OF acquisition SKIP LOCKED
			)
			UPDATE carlina.jobs AS acquisition
			SET priority = GREATEST(acquisition.priority, $1::smallint)
			FROM candidate
			WHERE acquisition.job_id = candidate.job_id
			  AND acquisition.state = 'queued' AND acquisition.priority < $1::smallint
		`, inheritedPriority, target.RevisionID, target.LibraryID,
			head.MaterializationID, head.AcquisitionGen, head.AcquisitionJobID); err != nil {
			return RevisionSourceInput{}, fmt.Errorf("promote pending source input priority: %w", err)
		}
		return deferRevisionSourceConsumer(ctx, transaction, repository.jobs, consumer, retryDelay)
	case "running", "waiting":
		return deferRevisionSourceConsumer(ctx, transaction, repository.jobs, consumer, retryDelay)
	case "succeeded":
		if head.InputID.Valid {
			reservation, readErr := sourceInputByIDTx(ctx, transaction, head.InputID.String, false)
			if readErr == nil && reservation.State != SourceInputReclaiming {
				return RevisionSourceInput{}, ErrSourceInputUnavailable
			}
			if readErr != nil && !errors.Is(readErr, pgx.ErrNoRows) {
				return RevisionSourceInput{}, fmt.Errorf("recheck reclaimed revision input: %w", readErr)
			}
		}
		return enqueueRevisionSourceInput(ctx, transaction, repository.jobs, consumer, target, head, inheritedPriority, retryDelay)
	case "dead", "cancelled":
		// The source did not answer. Without a new job every consumer would
		// wait for ever, even when the source is back.
		if !longOver {
			return RevisionSourceInput{}, ErrSourceInputUnavailable
		}
		return enqueueRevisionSourceInput(ctx, transaction, repository.jobs, consumer, target, head, inheritedPriority, retryDelay)
	default:
		return RevisionSourceInput{}, ErrSourceInputUnavailable
	}
}

func (repository *Repository) PublishReacquiredSourceInput(
	ctx context.Context,
	producer jobs.Lease,
	request SourceInputRequest,
	reservation SourceInputReservation,
) error {
	if repository == nil || repository.pool == nil || repository.jobs == nil ||
		!validRevisionSourceInputRequest(request) || !validSourceInputReservationWitness(reservation) ||
		reservation.InputID == "" || reservation.BackendKey != request.BackendKey || reservation.ReservedBytes != request.Bytes {
		return ErrInvalidSourceInput
	}
	if !uuidPattern.MatchString(producer.JobID) || !uuidPattern.MatchString(producer.Token) ||
		strings.TrimSpace(producer.WorkerID) == "" {
		return ErrInvalidSourceInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin revision source input publication: %w", err)
	}
	defer rollback(transaction)
	if request.Publication != nil {
		if err := request.Publication.Publish(ctx, transaction); err != nil {
			return fmt.Errorf("%w: %w", ErrSourceAuthorityLost, err)
		}
	}
	assetID, libraryID, err := discoverRevisionSourceIdentity(ctx, transaction, request.RevisionID)
	if err != nil || assetID != request.AssetID || libraryID != request.LibraryID {
		return ErrSourceAuthorityLost
	}
	bindingKind, err := access.LockInspectionSourceBinding(ctx, transaction, assetID, libraryID)
	if err != nil {
		return err
	}
	if err := lockRevisionSourceLibrary(ctx, transaction, libraryID); err != nil {
		return err
	}
	target, err := lockCurrentRevisionSourceTarget(ctx, transaction, request.RevisionID, assetID, libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("lock current source revision for input publication: %w", err)
	}
	if target.Purpose != "source" || !sourceWitnessKeyMatches(target) ||
		(target.State != "pending_metadata" && target.State != "ready") {
		return ErrSourceAuthorityLost
	}
	if err := lockAndRequireRevisionSourceAuthority(ctx, transaction, target, bindingKind); err != nil {
		if errors.Is(err, ErrSourceAuthorityLost) {
			return ErrSourceAuthorityLost
		}
		return err
	}
	producerJob, err := repository.lockSourceInputLeaseTx(ctx, transaction, producer, true)
	if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrCancellationRequested) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return err
	}
	if producerJob.Queue != "source" || producerJob.Kind != "source.input" {
		return ErrSourceAuthorityLost
	}
	if (bindingKind == "nextcloud_dav" && request.Publication == nil) ||
		(bindingKind == "local_readonly" && request.Publication != nil) ||
		(bindingKind != "nextcloud_dav" && bindingKind != "local_readonly") {
		return ErrSourceAuthorityLost
	}
	budget, err := lockSourceInputBudgetTx(ctx, transaction, request.BackendKey, true)
	if err != nil || budget.BackendKey != target.BackendKey {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrSourceAuthorityLost
		}
		if err != nil {
			return fmt.Errorf("lock reacquired source input budget: %w", err)
		}
		return ErrSourceAuthorityLost
	}
	head, err := lockRevisionSourceInputHead(ctx, transaction, target)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSourceAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("lock current source input head for publication: %w", err)
	}
	if !revisionSourceHeadMatchesTarget(head, target) || head.AcquisitionJobID != producerJob.ID || head.InputID.Valid {
		return ErrSourceAuthorityLost
	}
	if !revisionSourceInputRequestMatches(request, target, head) ||
		reservation.BackendKey != target.BackendKey || reservation.ReservedBytes != target.Bytes ||
		reservation.ProducerJobID != producerJob.ID || reservation.ProducerLeaseToken != producerJob.LeaseToken ||
		reservation.ProducerLeaseOwner != producerJob.LeaseOwner {
		return ErrSourceAuthorityLost
	}
	if err := repository.PublishSourceInputTx(ctx, transaction, producer, reservation, request.SHA256, request.Bytes); err != nil {
		if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrCancellationRequested) {
			return ErrSourceAuthorityLost
		}
		return err
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_revision_inputs
		SET input_id = $2::uuid
		WHERE revision_id = $1::uuid AND library_id = $3::uuid
		  AND materialization_id = $4::uuid AND acquisition_job_id = $5::uuid
		  AND acquisition_generation = $6 AND input_id IS NULL
	`, target.RevisionID, reservation.InputID, target.LibraryID,
		head.MaterializationID, producerJob.ID, head.AcquisitionGen)
	if err != nil {
		return fmt.Errorf("attach reacquired physical input to source revision: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrSourceAuthorityLost
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, producer, jobs.Completion{}); err != nil {
		if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrCancellationRequested) {
			return ErrSourceAuthorityLost
		}
		return err
	}
	if err := wakeRevisionSourceInputConsumersTx(ctx, transaction, target.LibraryID, target.RevisionID); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit reacquired source input publication: %w", err)
	}
	return nil
}

const revisionSourceInputWakeOperationLimit = 64

func wakeRevisionSourceInputConsumersTx(ctx context.Context, transaction pgx.Tx, libraryID, revisionID string) error {
	_, err := transaction.Exec(ctx, `
		WITH recent_operations AS MATERIALIZED (
			SELECT operation.job_id
			FROM carlina.derivative_operations AS operation
			WHERE operation.revision_id = $1::uuid AND operation.library_id = $2::uuid
			ORDER BY operation.created_at DESC, operation.operation_id
			LIMIT $3
		), candidates AS (
			SELECT revision.inspection_job_id AS job_id, 'media.inspect'::text AS kind
			FROM carlina.asset_revisions AS revision
			WHERE revision.revision_id = $1::uuid AND revision.library_id = $2::uuid
			UNION
			SELECT operation.job_id, 'media.derivative_operation'::text
			FROM recent_operations AS operation
			UNION
			SELECT preview.job_id, 'media.preview'::text
			FROM carlina.asset_revisions AS revision
			JOIN carlina.jobs AS preview ON preview.idempotency_key = 'preview:' || revision.asset_id
			WHERE revision.revision_id = $1::uuid AND revision.library_id = $2::uuid
		), locked_jobs AS MATERIALIZED (
			SELECT job.job_id
			FROM candidates
			JOIN carlina.jobs AS job ON job.job_id = candidates.job_id AND job.kind = candidates.kind
			WHERE job.queue = 'media' AND job.state = 'queued'
			  AND job.cancel_requested_at IS NULL
			  AND job.available_at > clock_timestamp()
			  AND job.last_error_code IN ('media.input_pending', 'media.source_input_unavailable', 'media.source_input_capacity')
			ORDER BY job.job_id
			FOR UPDATE OF job SKIP LOCKED
		)
		UPDATE carlina.jobs AS job
		SET available_at = clock_timestamp(), updated_at = clock_timestamp()
		FROM locked_jobs
		WHERE job.job_id = locked_jobs.job_id
	`, revisionID, libraryID, revisionSourceInputWakeOperationLimit)
	if err != nil {
		return fmt.Errorf("wake revision source input consumers: %w", err)
	}
	return nil
}

func validRevisionSourceInputRequest(request SourceInputRequest) bool {
	return uuidPattern.MatchString(request.RevisionID) &&
		uuidPattern.MatchString(request.MaterializationID) &&
		uuidPattern.MatchString(request.SourceObjectID) &&
		uuidPattern.MatchString(request.AssetID) &&
		uuidPattern.MatchString(request.LibraryID) &&
		validSourceInputBackendKey(request.BackendKey) && request.Bytes > 0 &&
		strings.TrimSpace(request.ETag) != "" && strings.TrimSpace(request.Filename) != "" &&
		strings.TrimSpace(request.MediaType) != "" && digestPattern.MatchString(request.SHA256) &&
		uuidPattern.MatchString(request.SelectionPolicyID) && request.SelectionGeneration > 0 &&
		digestPattern.MatchString(request.SelectionDigest)
}

func discoverRevisionSourceIdentity(ctx context.Context, transaction pgx.Tx, revisionID string) (string, string, error) {
	var assetID, libraryID string
	err := transaction.QueryRow(ctx, `
		SELECT asset_id::text, library_id::text
		FROM carlina.asset_revisions
		WHERE revision_id = $1::uuid
	`, revisionID).Scan(&assetID, &libraryID)
	return assetID, libraryID, err
}

func lockRevisionSourceLibrary(ctx context.Context, transaction pgx.Tx, libraryID string) error {
	var lockedID string
	err := transaction.QueryRow(ctx, `
		SELECT library_id::text
		FROM carlina.libraries
		WHERE library_id = $1::uuid
		FOR SHARE
	`, libraryID).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock source input library: %w", err)
	}
	return nil
}

func lockCurrentRevisionSourceTarget(
	ctx context.Context,
	transaction pgx.Tx,
	revisionID, assetID, libraryID string,
) (revisionSourceTarget, error) {
	var target revisionSourceTarget
	err := transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.asset_id::text, revision.library_id::text,
			revision.blob_id::text, store.backend_key, blob.object_key, blob.purpose,
			revision.sha256, revision.byte_length, revision.media_type,
			revision.source_filename, revision.state, revision.source_modified_at
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
		JOIN carlina.blobs AS blob
		  ON blob.blob_id = revision.blob_id AND blob.library_id = revision.library_id
		JOIN carlina.stores AS store ON store.store_id = blob.store_id
		WHERE revision.revision_id = $1::uuid AND revision.asset_id = $2::uuid
		  AND revision.library_id = $3::uuid
		  AND asset.current_revision_id = revision.revision_id AND asset.state = 'active'
		  AND revision.state IN ('pending_metadata', 'ready')
		  AND blob.state = 'available' AND store.state IN ('active', 'read_only')
		FOR SHARE OF asset, revision, blob, store
	`, revisionID, assetID, libraryID).Scan(
		&target.RevisionID, &target.AssetID, &target.LibraryID, &target.BlobID,
		&target.BackendKey, &target.ObjectKey, &target.Purpose, &target.SHA256,
		&target.Bytes, &target.MediaType, &target.SourceFilename, &target.State,
		&target.SourceModifiedAt,
	)
	return target, err
}

func currentMediaJobOwnsRevisionTx(
	ctx context.Context,
	transaction pgx.Tx,
	job jobs.Job,
	target revisionSourceTarget,
) (bool, error) {
	var owns bool
	var query string
	switch job.Kind {
	case "media.preview":
		// A photo has one such job, and target is its current revision.
		return target.State == "ready" && job.IdempotencyKey == "preview:"+target.AssetID, nil
	case "media.inspect":
		query = `SELECT EXISTS (
			SELECT 1 FROM carlina.asset_revisions AS revision
			WHERE revision.revision_id = $1::uuid AND revision.asset_id = $2::uuid
			  AND revision.library_id = $3::uuid AND revision.state = 'pending_metadata'
			  AND revision.inspection_job_id = $4::uuid
		)`
	case "media.derivative":
		query = `SELECT EXISTS (
			SELECT 1
			FROM carlina.derivatives AS derivative
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = derivative.revision_id AND revision.asset_id = derivative.asset_id
			 AND revision.library_id = derivative.library_id
			JOIN carlina.assets AS asset ON asset.asset_id = derivative.asset_id AND asset.library_id = derivative.library_id
			JOIN carlina.blobs AS source_blob ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
			JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
			JOIN carlina.libraries AS library ON library.library_id = revision.library_id
			JOIN carlina.library_derivative_policy_executable_current AS binding
			  ON binding.library_id = library.library_id
			 AND binding.binding_id = derivative.derivative_policy_binding_id
			 AND binding.generation = derivative.derivative_policy_binding_generation
			JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
			JOIN carlina.derivative_variants AS variant
			  ON variant.variant_id = derivative.variant_id AND variant.policy_id = binding.policy_id
			JOIN carlina.derivative_recipes AS recipe
			  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
			JOIN carlina.derivative_formats AS format
			  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
			WHERE derivative.job_id = $4::uuid AND derivative.revision_id = $1::uuid
			  AND derivative.asset_id = $2::uuid AND derivative.library_id = $3::uuid
			  AND derivative.blob_id IS NULL AND derivative.generation > 0
			  AND revision.state = 'ready' AND asset.state = 'active'
			  AND asset.current_revision_id = revision.revision_id
			  AND asset.focal_revision = derivative.source_focal_revision
			  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
			  AND destination_store.state = 'active'
			  AND variant.generator_contract = $5
		)`
	case "media.derivative_operation":
		query = `SELECT EXISTS (
			SELECT 1
			FROM carlina.derivative_operations AS operation
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = operation.revision_id AND revision.asset_id = operation.asset_id
			 AND revision.library_id = operation.library_id
			JOIN carlina.assets AS asset ON asset.asset_id = operation.asset_id AND asset.library_id = operation.library_id
			JOIN carlina.blobs AS source_blob ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
			JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
			JOIN carlina.libraries AS library ON library.library_id = operation.library_id
			JOIN carlina.library_derivative_policy_executable_current AS binding
			  ON binding.library_id = library.library_id
			 AND binding.binding_id = operation.derivative_policy_binding_id
			 AND binding.generation = operation.derivative_policy_binding_generation
			JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
			JOIN carlina.derivative_policies AS policy
			  ON policy.policy_id = binding.policy_id AND policy.definition_digest = binding.policy_definition_digest
			WHERE operation.job_id = $4::uuid AND operation.revision_id = $1::uuid
			  AND operation.asset_id = $2::uuid AND operation.library_id = $3::uuid
			  AND revision.blob_id = operation.source_blob_id AND revision.sha256 = operation.source_sha256
			  AND revision.state = 'ready' AND asset.state = 'active'
			  AND asset.current_revision_id = revision.revision_id
			  AND asset.focal_revision = operation.source_focal_revision
			  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
			  AND destination_store.state = 'active'
			  AND operation.render_contract = $5
			  AND policy.policy_id = operation.policy_id AND policy.version = operation.policy_version
			  AND ((policy.version = 2 AND EXISTS (
				SELECT 1 FROM carlina.derivative_policy_v2_definitions definition
				WHERE definition.policy_id = policy.policy_id
				  AND definition.definition_digest = operation.policy_definition_digest
				  AND definition.definition ->> 'render_contract' = operation.render_contract
			  )) OR (policy.version = 3 AND EXISTS (
				SELECT 1 FROM carlina.derivative_policy_v3_definitions definition
				WHERE definition.policy_id = policy.policy_id
				  AND definition.definition_digest = operation.policy_definition_digest
				  AND definition.definition ->> 'render_contract' = operation.render_contract
			  )))
		)`
	case "media.deep_zoom_pyramid":
		query = `SELECT EXISTS (
			SELECT 1
			FROM carlina.deep_zoom_pyramids AS pyramid
			JOIN carlina.asset_revisions AS revision
			  ON revision.revision_id = pyramid.revision_id AND revision.asset_id = pyramid.asset_id
			 AND revision.library_id = pyramid.library_id
			JOIN carlina.assets AS asset ON asset.asset_id = pyramid.asset_id AND asset.library_id = pyramid.library_id
			JOIN carlina.blobs AS source_blob ON source_blob.blob_id = revision.blob_id AND source_blob.library_id = revision.library_id
			JOIN carlina.stores AS source_store ON source_store.store_id = source_blob.store_id
			JOIN carlina.libraries AS library ON library.library_id = pyramid.library_id
			JOIN carlina.stores AS destination_store ON destination_store.store_id = library.derivative_store_id
			WHERE pyramid.job_id = $4::uuid AND pyramid.revision_id = $1::uuid
			  AND pyramid.asset_id = $2::uuid AND pyramid.library_id = $3::uuid
			  AND pyramid.representation_contract = 'iiif3-jpeg-v1'
			  AND pyramid.render_contract = 'libvips-v1'
			  AND pyramid.tile_size = 512 AND pyramid.tile_overlap = 0
			  AND revision.blob_id = pyramid.source_blob_id AND revision.sha256 = pyramid.source_sha256
			  AND revision.width = pyramid.width AND revision.height = pyramid.height
			  AND revision.state = 'ready' AND asset.state = 'active'
			  AND asset.current_revision_id = revision.revision_id
			  AND source_blob.state = 'available' AND source_store.state IN ('active', 'read_only')
			  AND destination_store.state = 'active'
			  AND NOT EXISTS (
				SELECT 1 FROM carlina.deep_zoom_evictions AS eviction
				WHERE eviction.pyramid_id = pyramid.pyramid_id AND eviction.state <> 'completed'
			  )
		)`
	default:
		return false, ErrNotFound
	}
	if job.Kind == "media.derivative" || job.Kind == "media.derivative_operation" {
		err := transaction.QueryRow(ctx, query, target.RevisionID, target.AssetID,
			target.LibraryID, job.ID, media.DerivativeGeneratorContract).Scan(&owns)
		return owns, err
	}
	err := transaction.QueryRow(ctx, query, target.RevisionID, target.AssetID, target.LibraryID, job.ID).Scan(&owns)
	return owns, err
}

func lockAndRequireRevisionSourceAuthority(
	ctx context.Context,
	transaction pgx.Tx,
	target revisionSourceTarget,
	bindingKind string,
) error {
	var err error
	if target.State == "pending_metadata" {
		err = access.LockCurrentInspectionSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID, bindingKind)
		if err == nil {
			err = access.RequireCurrentInspectionSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID)
		}
	} else {
		err = access.LockCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID, bindingKind)
		if err == nil {
			err = access.RequireCurrentAssetSourceAuthority(ctx, transaction, target.AssetID, target.LibraryID)
		}
	}
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return ErrSourceAuthorityLost
	}
	return err
}

func sourceWitnessKeyMatches(target revisionSourceTarget) bool {
	expected, err := storage.SourceWitnessKey(target.LibraryID, target.SHA256)
	return err == nil && target.Purpose == "source" && target.ObjectKey == expected
}

func lockRevisionSourceInputHead(
	ctx context.Context,
	transaction pgx.Tx,
	target revisionSourceTarget,
) (revisionSourceInputHead, error) {
	var head revisionSourceInputHead
	err := transaction.QueryRow(ctx, `
		SELECT head.materialization_id::text, head.acquisition_job_id::text,
			head.acquisition_generation, head.input_id::text,
			materialization.source_object_id::text, materialization.source_binding_id::text,
			binding.kind, materialization.source_etag, materialization.source_byte_length,
			materialization.source_media_type, materialization.source_name,
			materialization.source_modified_at, source_object.etag, source_object.content_length,
			source_object.media_type, source_object.name, source_object.modified_at,
			binding.active_policy_id::text, binding.selection_generation,
			selection_policy.definition_digest, materialization.state
		FROM carlina.source_revision_inputs AS head
		JOIN carlina.source_materializations AS materialization
		  ON materialization.materialization_id = head.materialization_id
		 AND materialization.revision_id = head.revision_id
		 AND materialization.library_id = head.library_id
		JOIN carlina.source_assets AS source_asset
		  ON source_asset.source_object_id = materialization.source_object_id
		 AND source_asset.library_id = head.library_id
		JOIN carlina.source_objects AS source_object
		  ON source_object.source_object_id = source_asset.source_object_id
		 AND source_object.source_binding_id = source_asset.source_binding_id
		 AND source_object.library_id = source_asset.library_id
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_asset.source_binding_id
		 AND binding.library_id = source_asset.library_id
		JOIN carlina.source_selection_policies AS selection_policy
		  ON selection_policy.policy_id = binding.active_policy_id
		 AND selection_policy.source_binding_id = binding.source_binding_id
		WHERE head.revision_id = $1::uuid AND head.library_id = $2::uuid
		  AND head.materialization_id = materialization.materialization_id
		  AND materialization.state = 'cached' AND materialization.revision_id = $1::uuid
		  AND materialization.asset_id = source_asset.asset_id
		  AND materialization.library_id = source_asset.library_id
		  AND source_asset.asset_id = $3::uuid
		FOR UPDATE OF head
	`, target.RevisionID, target.LibraryID, target.AssetID).Scan(
		&head.MaterializationID, &head.AcquisitionJobID, &head.AcquisitionGen, &head.InputID,
		&head.SourceObjectID, &head.SourceBindingID, &head.BindingKind,
		&head.SourceETag, &head.SourceBytes, &head.SourceMediaType, &head.SourceName,
		&head.SourceModifiedAt, &head.ObjectETag, &head.ObjectBytes, &head.ObjectMediaType,
		&head.ObjectName, &head.ObjectModifiedAt, &head.SelectionPolicyID,
		&head.SelectionGeneration, &head.SelectionDigest, &head.MaterializationState,
	)
	return head, err
}

func revisionSourceHeadMatchesTarget(head revisionSourceInputHead, target revisionSourceTarget) bool {
	if head.MaterializationState != "cached" || head.SourceBytes != target.Bytes ||
		head.ObjectBytes != target.Bytes || head.SourceETag == "" ||
		head.SourceETag != head.ObjectETag || head.SourceMediaType != head.ObjectMediaType ||
		head.SourceName != head.ObjectName || !nullableTimesEqual(head.SourceModifiedAt, head.ObjectModifiedAt) ||
		head.SourceName != target.SourceFilename || head.AcquisitionGen < 1 ||
		!uuidPattern.MatchString(head.MaterializationID) || !uuidPattern.MatchString(head.AcquisitionJobID) ||
		!uuidPattern.MatchString(head.SourceObjectID) || !uuidPattern.MatchString(head.SourceBindingID) ||
		!uuidPattern.MatchString(head.SelectionPolicyID) || head.SelectionGeneration < 1 ||
		!digestPattern.MatchString(head.SelectionDigest) {
		return false
	}
	return nullableTimesEqual(head.SourceModifiedAt, target.SourceModifiedAt)
}

func nullableTimesEqual(left, right sql.NullTime) bool {
	if left.Valid != right.Valid {
		return false
	}
	return !left.Valid || left.Time.Equal(right.Time)
}

// revisionSourceAcquisitionJobState also says whether the job ended more than
// five minutes ago, which is the pause before a failed one is repeated.
func revisionSourceAcquisitionJobState(ctx context.Context, transaction pgx.Tx, jobID string) (string, bool, error) {
	var state, queue, kind string
	var longOver bool
	err := transaction.QueryRow(ctx, `
		SELECT state, queue, kind, COALESCE(finished_at < clock_timestamp() - interval '5 minutes', false)
		FROM carlina.jobs
		WHERE job_id = $1::uuid
	`, jobID).Scan(&state, &queue, &kind, &longOver)
	if err == nil && (queue != "source" || (kind != "source.materialize" && kind != "source.input")) {
		err = ErrSourceInputUnavailable
	}
	return state, longOver, err
}

func deferRevisionSourceConsumer(
	ctx context.Context,
	transaction pgx.Tx,
	jobRepository *jobs.Repository,
	consumer jobs.Lease,
	retryDelay time.Duration,
) (RevisionSourceInput, error) {
	job, err := jobRepository.DeferForTx(ctx, transaction, consumer, jobs.Failure{
		Code: sourceInputPendingCode, Message: sourceInputPendingMessage, Retryable: true,
	}, retryDelay)
	if err != nil {
		return RevisionSourceInput{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return RevisionSourceInput{}, fmt.Errorf("commit neutral source input deferral: %w", err)
	}
	return RevisionSourceInput{DeferredJob: &job}, nil
}

func enqueueRevisionSourceInput(
	ctx context.Context,
	transaction pgx.Tx,
	jobRepository *jobs.Repository,
	consumer jobs.Lease,
	target revisionSourceTarget,
	head revisionSourceInputHead,
	priority int16,
	retryDelay time.Duration,
) (RevisionSourceInput, error) {
	if head.AcquisitionGen == math.MaxInt64 {
		return RevisionSourceInput{}, ErrSourceInputUnavailable
	}
	generation := head.AcquisitionGen + 1
	payload, err := json.Marshal(map[string]string{"revision_id": target.RevisionID})
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("encode source input acquisition job: %w", err)
	}
	queued, err := jobRepository.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.input", Payload: payload, Priority: priority,
		IdempotencyKey: fmt.Sprintf("source.input:%s:%d", target.RevisionID, generation), MaxAttempts: 5,
	})
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("enqueue source input reacquisition: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_revision_inputs
		SET acquisition_job_id = $2::uuid, acquisition_generation = $3, input_id = NULL
		WHERE revision_id = $1::uuid AND library_id = $4::uuid
		  AND materialization_id = $5::uuid AND acquisition_job_id = $6::uuid
		  AND acquisition_generation = $7
	`, target.RevisionID, queued.Job.ID, generation, target.LibraryID,
		head.MaterializationID, head.AcquisitionJobID, head.AcquisitionGen)
	if err != nil {
		return RevisionSourceInput{}, fmt.Errorf("advance source input acquisition head: %w", err)
	}
	if command.RowsAffected() != 1 {
		return RevisionSourceInput{}, ErrSourceAuthorityLost
	}
	deferred, err := jobRepository.DeferForTx(ctx, transaction, consumer, jobs.Failure{
		Code: sourceInputPendingCode, Message: sourceInputPendingMessage, Retryable: true,
	}, retryDelay)
	if err != nil {
		return RevisionSourceInput{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return RevisionSourceInput{}, fmt.Errorf("commit source input reacquisition handoff: %w", err)
	}
	return RevisionSourceInput{DeferredJob: &deferred}, nil
}

func revisionSourceInputRequestMatches(
	request SourceInputRequest,
	target revisionSourceTarget,
	head revisionSourceInputHead,
) bool {
	if request.RevisionID != target.RevisionID || request.MaterializationID != head.MaterializationID ||
		request.SourceObjectID != head.SourceObjectID || request.AssetID != target.AssetID ||
		request.LibraryID != target.LibraryID || request.BackendKey != target.BackendKey ||
		request.Bytes != target.Bytes || request.SHA256 != target.SHA256 ||
		request.ETag != head.SourceETag || request.MediaType != head.SourceMediaType ||
		request.Filename != head.SourceName || request.SelectionPolicyID != head.SelectionPolicyID ||
		request.SelectionGeneration != head.SelectionGeneration || request.SelectionDigest != head.SelectionDigest {
		return false
	}
	if request.SourceModifiedAt == nil {
		return !head.SourceModifiedAt.Valid && !target.SourceModifiedAt.Valid
	}
	return head.SourceModifiedAt.Valid && target.SourceModifiedAt.Valid &&
		request.SourceModifiedAt.Equal(head.SourceModifiedAt.Time) &&
		request.SourceModifiedAt.Equal(target.SourceModifiedAt.Time)
}
