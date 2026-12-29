package jobs

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// keepFinished is how long a finished job can still be looked at.
const keepFinished = 7 * 24 * time.Hour

// references are the columns that point to a job or to one of its attempts. A
// job stays while a row does. Uploads are left out: they only lose the pointer.
var references = []string{
	"analysis_batch_items.job_id",
	"analysis_direct_observations.job_id",
	"analysis_run_items.job_id",
	"asset_revisions.inspection_job_id",
	"deep_zoom_evictions.job_id",
	"deep_zoom_pyramids.job_id",
	"managed_ingests.job_id",
	"source_input_holds.job_id",
	"source_input_reservations.producer_job_id",
	"source_materializations.inspection_job_id",
	"source_materializations.materialization_job_id",
	"source_revision_inputs.acquisition_job_id",
	"source_selection_activation_work.job_id",
}

// retryable are the kinds whose failed jobs can be started again. Such a job with a
// key is the record of the failure: the photo can be tried again while it is there.
var retryable = []string{"media.preview", "media.faces"}

// deleteFinished takes the kinds that can be started again, the age and the number
// of jobs.
var deleteFinished = func() string {
	var query strings.Builder
	query.WriteString(`DELETE FROM carlina.jobs WHERE job_id IN (
		SELECT job.job_id FROM carlina.jobs AS job
		WHERE job.state IN ('succeeded', 'cancelled', 'dead') AND job.updated_at < now() - $2::interval
		  AND NOT (job.kind = ANY($1) AND job.state = 'dead' AND job.idempotency_key IS NOT NULL)`)
	for _, reference := range references {
		table, column, _ := strings.Cut(reference, ".")
		fmt.Fprintf(&query, "\n\t\t  AND NOT EXISTS (SELECT FROM carlina.%s AS row WHERE row.%s = job.job_id)", table, column)
	}
	query.WriteString("\n\t\tLIMIT $3\n\t\tFOR UPDATE SKIP LOCKED)")
	return query.String()
}()

// DeleteFinished removes up to limit jobs that finished a week ago or earlier
// and that nothing points to, together with their attempts.
func (repository *Repository) DeleteFinished(ctx context.Context, limit int) (int, error) {
	deleted, err := repository.pool.Exec(ctx, deleteFinished, retryable, keepFinished, limit)
	if err != nil {
		return 0, fmt.Errorf("delete finished jobs: %w", err)
	}
	return int(deleted.RowsAffected()), nil
}
