package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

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
