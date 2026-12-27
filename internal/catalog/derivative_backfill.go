package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

//lint:ignore U1000 Reserved for a future explicitly scoped, separately authorized backfill.
const derivativeBackfillBatch = 50

// DerivativeBackfillRequest is the immutable cursor carried by one bounded
// upgrade or policy-activation job.
type DerivativeBackfillRequest struct {
	LibraryID       string `json:"library_id"`
	PolicyID        string `json:"policy_id"`
	AfterRevisionID string `json:"after_revision_id"`
}

// DerivativeBackfillCompletion reports bounded catalog effects without
// exposing filenames, paths, or source metadata.
type DerivativeBackfillCompletion struct {
	Job       jobs.Job
	Scanned   int
	Enqueued  int
	Continued bool
	Stale     bool
}

// CompleteDerivativeBackfill creates missing automatic variant jobs for one
// page and atomically completes the fenced page job. A continuation is another
// durable job, so process restarts cannot lose the remaining catalogue.
func (repository *Repository) CompleteDerivativeBackfill(
	ctx context.Context,
	lease jobs.Lease,
	request DerivativeBackfillRequest,
) (DerivativeBackfillCompletion, error) {
	request.LibraryID = strings.ToLower(strings.TrimSpace(request.LibraryID))
	request.PolicyID = strings.ToLower(strings.TrimSpace(request.PolicyID))
	request.AfterRevisionID = strings.ToLower(strings.TrimSpace(request.AfterRevisionID))
	if !uuidPattern.MatchString(request.LibraryID) || !uuidPattern.MatchString(request.PolicyID) ||
		(request.AfterRevisionID != "" && !uuidPattern.MatchString(request.AfterRevisionID)) {
		return DerivativeBackfillCompletion{}, fmt.Errorf("%w: media derivative backfill cursor is invalid", ErrNotFound)
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return DerivativeBackfillCompletion{}, fmt.Errorf("begin media derivative backfill: %w", err)
	}
	defer rollback(transaction)

	completion := DerivativeBackfillCompletion{}
	// A schema-54 activation intentionally never starts historical backfill.
	// Legacy jobs carry only policy_id and therefore cannot prove one exact
	// executable binding generation. Complete the leased job as stale without
	// scanning, scheduling, or issuing a continuation.
	completion.Stale = true
	result, marshalErr := json.Marshal(map[string]any{
		"library_id": request.LibraryID, "policy_id": request.PolicyID,
		"scanned": 0, "enqueued": 0, "continued": false, "stale": true,
	})
	if marshalErr != nil {
		return DerivativeBackfillCompletion{}, fmt.Errorf("encode stale media derivative backfill result: %w", marshalErr)
	}
	completion.Job, err = repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: result})
	if err != nil {
		return DerivativeBackfillCompletion{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return DerivativeBackfillCompletion{}, fmt.Errorf("commit stale media derivative backfill: %w", err)
	}
	return completion, nil
}

//lint:ignore U1000 Reserved for a future explicitly scoped, separately authorized backfill.
func loadAutomaticVariants(ctx context.Context, transaction pgx.Tx, policyID string) ([]derivativeVariant, error) {
	rows, err := transaction.Query(ctx, `
		SELECT variant.variant_id::text, variant.priority
		FROM carlina.derivative_variants AS variant
		WHERE variant.policy_id = $1::uuid
		  AND variant.generation_mode IN ('eager', 'background')
		ORDER BY variant.priority DESC, variant.variant_id
	`, policyID)
	if err != nil {
		return nil, fmt.Errorf("list backfill derivative variants: %w", err)
	}
	defer rows.Close()
	variants := make([]derivativeVariant, 0, 12)
	for rows.Next() {
		var variant derivativeVariant
		if err := rows.Scan(&variant.ID, &variant.Priority); err != nil {
			return nil, fmt.Errorf("scan backfill derivative variant: %w", err)
		}
		variants = append(variants, variant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate backfill derivative variants: %w", err)
	}
	return variants, nil
}

//lint:ignore U1000 Reserved for a future explicitly scoped, separately authorized backfill.
func loadDerivativeBackfillPage(
	ctx context.Context,
	transaction pgx.Tx,
	request DerivativeBackfillRequest,
) ([]derivativeRevision, bool, error) {
	var after any
	if request.AfterRevisionID != "" {
		after = request.AfterRevisionID
	}
	rows, err := transaction.Query(ctx, `
		SELECT revision.revision_id::text, revision.asset_id::text,
			revision.library_id::text, asset.focal_revision
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id
		 AND asset.library_id = revision.library_id
		 AND asset.current_revision_id = revision.revision_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		WHERE revision.library_id = $1::uuid
		  AND revision.state = 'ready' AND asset.state = 'active'
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		  AND ($2::uuid IS NULL OR revision.revision_id > $2::uuid)
		ORDER BY revision.revision_id
		LIMIT $3
		FOR SHARE OF revision, asset, current_revision_blob
	`, request.LibraryID, after, derivativeBackfillBatch+1)
	if err != nil {
		return nil, false, fmt.Errorf("query media derivative backfill page: %w", err)
	}
	defer rows.Close()
	revisions := make([]derivativeRevision, 0, derivativeBackfillBatch+1)
	for rows.Next() {
		var revision derivativeRevision
		if err := rows.Scan(&revision.RevisionID, &revision.AssetID,
			&revision.LibraryID, &revision.FocalRevision); err != nil {
			return nil, false, fmt.Errorf("scan media derivative backfill page: %w", err)
		}
		revisions = append(revisions, revision)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate media derivative backfill page: %w", err)
	}
	hasMore := len(revisions) > derivativeBackfillBatch
	if hasMore {
		revisions = revisions[:derivativeBackfillBatch]
	}
	return revisions, hasMore, nil
}

//lint:ignore U1000 Reserved for a future explicitly scoped, separately authorized backfill.
func (repository *Repository) enqueueDerivativeBackfillContinuation(
	ctx context.Context,
	transaction pgx.Tx,
	request DerivativeBackfillRequest,
) error {
	payload, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encode media derivative backfill continuation: %w", err)
	}
	_, err = repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.derivative_backfill", Payload: payload,
		Priority: -10, MaxAttempts: 5,
		IdempotencyKey: "media.derivative_backfill:" + request.LibraryID + ":" +
			request.PolicyID + ":" + request.AfterRevisionID,
	})
	if err != nil {
		return fmt.Errorf("enqueue media derivative backfill continuation: %w", err)
	}
	return nil
}
