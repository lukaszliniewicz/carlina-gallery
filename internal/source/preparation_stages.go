package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const preparationStageProjectionBatchSize = 250

// PreparationStageProjectionJob is private durable-worker input. It contains
// only an opaque preparation identity plus generation/continuation fences.
type PreparationStageProjectionJob struct {
	PreparationID string `json:"preparation_id"`
	Generation    int64  `json:"generation"`
	Sequence      int64  `json:"sequence"`
}

type preparationStageProjection struct {
	State              string
	DirtyGeneration    int64
	ObservedGeneration int64
	WorkingGeneration  int64
	Sequence           int64
	CursorObjectID     string
	ActiveJobID        string
	Queued             int64
	Cached             int64
	Inspecting         int64
	CatalogueReady     int64
	Failed             int64
}

func (repository *Repository) getPreparationStages(ctx context.Context, session identity.Session, bindingID,
	preparationID string,
) (PreparationStages, error) {
	bindingID, preparationID = strings.ToLower(strings.TrimSpace(bindingID)), strings.ToLower(strings.TrimSpace(preparationID))
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(preparationID) {
		return PreparationStages{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return PreparationStages{}, fmt.Errorf("begin source preparation stages: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return PreparationStages{}, err
	}
	if _, err := repository.authorizePreparationAccess(ctx, transaction, bindingID, session.User.ID, false); err != nil {
		if errors.Is(err, ErrForbidden) {
			return PreparationStages{}, ErrNotFound
		}
		return PreparationStages{}, err
	}
	preparation, err := scanPreparation(transaction.QueryRow(ctx, `
		SELECT preparation_id::text, scan_id::text, state, eligible_count, processed_count,
			enqueued_count, replayed_count, skipped_count, run_revision, created_at, updated_at,
			started_at, completed_at, failure_code
		FROM carlina.source_preparations
		WHERE preparation_id=$1::uuid AND source_binding_id=$2::uuid`, preparationID, bindingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return PreparationStages{}, ErrNotFound
	}
	if err != nil {
		return PreparationStages{}, fmt.Errorf("read source preparation stage scope: %w", err)
	}
	// A projection must never be read through a superseded scan, selection, or
	// binding. Returning ordinary not-found preserves preparation/source
	// non-enumerability and makes stale scope fail closed.
	if err := repository.requireCurrentPreparationStageScope(ctx, transaction, preparationID, bindingID); err != nil {
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrForbidden) || errors.Is(err, pgx.ErrNoRows) {
			return PreparationStages{}, ErrNotFound
		}
		return PreparationStages{}, err
	}
	projection, err := scanPreparationStageProjection(transaction.QueryRow(ctx, `
		SELECT projection_state, dirty_generation, observed_generation, working_generation, page_sequence,
			COALESCE(cursor_source_object_id::text, ''), COALESCE(active_job_id::text, ''),
			queued_count, cached_count, inspecting_count, catalogue_ready_count, failed_count
		FROM carlina.source_preparation_stage_projections WHERE preparation_id = $1::uuid`, preparationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return PreparationStages{}, ErrNotFound
	}
	if err != nil {
		return PreparationStages{}, fmt.Errorf("read source preparation stages: %w", err)
	}
	result := PreparationStages{Preparation: preparation, ProjectionState: projection.State}
	if projection.State == "stale" {
		return PreparationStages{}, ErrNotFound
	}
	if projection.State == "clean" {
		result.Queued, result.Cached, result.Inspecting = projection.Queued, projection.Cached, projection.Inspecting
		result.CatalogueReady, result.Failed = projection.CatalogueReady, projection.Failed
	}
	if err := transaction.Commit(ctx); err != nil {
		return PreparationStages{}, fmt.Errorf("commit source preparation stages: %w", err)
	}
	return result, nil
}

// RecoverPreparationStageProjections coalesces one queued projector per dirty
// projection. It is called by the source worker before claiming work; GET is
// deliberately read-only and never wakes or creates a job.
func (repository *Repository) RecoverPreparationStageProjections(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 10_000 {
		return 0, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin source preparation stage recovery: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	rows, err := transaction.Query(ctx, `
		SELECT projection.preparation_id::text, projection.dirty_generation, projection.page_sequence
		FROM carlina.source_preparation_stage_projections AS projection
		LEFT JOIN carlina.jobs AS job ON job.job_id = projection.active_job_id
		WHERE projection.projection_state = 'refreshing'
		  AND (job.job_id IS NULL OR job.state NOT IN ('queued', 'running'))
		ORDER BY projection.updated_at, projection.preparation_id
		FOR UPDATE OF projection SKIP LOCKED
		LIMIT $1`, limit)
	if err != nil {
		return 0, fmt.Errorf("select source preparation stage recoveries: %w", err)
	}
	defer rows.Close()
	type candidate struct {
		preparationID        string
		generation, sequence int64
	}
	candidates := make([]candidate, 0, limit)
	for rows.Next() {
		var value candidate
		if err := rows.Scan(&value.preparationID, &value.generation, &value.sequence); err != nil {
			return 0, fmt.Errorf("scan source preparation stage recovery: %w", err)
		}
		candidates = append(candidates, value)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate source preparation stage recoveries: %w", err)
	}
	for _, candidate := range candidates {
		jobID, err := repository.enqueuePreparationStageProjectionTx(ctx, transaction, candidate.preparationID,
			candidate.generation, candidate.sequence+1)
		if err != nil {
			return 0, err
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.source_preparation_stage_projections
			SET active_job_id=$2::uuid, page_sequence=$3, updated_at=clock_timestamp()
			WHERE preparation_id=$1::uuid AND dirty_generation=$4`, candidate.preparationID, jobID, candidate.sequence+1, candidate.generation)
		if err != nil {
			return 0, fmt.Errorf("link recovered source preparation stage job: %w", err)
		}
		if command.RowsAffected() != 1 {
			return 0, ErrConflict
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit source preparation stage recovery: %w", err)
	}
	return len(candidates), nil
}

func (repository *Repository) ProcessPreparationStageProjectionBatch(ctx context.Context, lease jobs.Lease,
	payload PreparationStageProjectionJob,
) (string, error) {
	if !validPreparationStageProjectionJob(payload) {
		return "", ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin source preparation stage projection: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	locked, projection, err := repository.lockPreparationStageProjection(ctx, transaction, lease, payload)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := repository.completeStalePreparationStageProjection(ctx, transaction, lease, payload.PreparationID); err != nil {
			return "", err
		}
		return "stale", nil
	}
	if err != nil {
		return "", err
	}
	// The stage projector already owns binding -> preparation -> projection. Do
	// not take membership/provider locks afterwards: their synchronous schema-61
	// triggers dirty this projection, so a concurrent authority commit either is
	// observed here or waits and invalidates after this committed old-truth pass.
	if err := repository.revalidatePreparationStageAuthority(ctx, transaction, locked); err != nil {
		if errors.Is(err, errPreparationAuthorityLost) {
			if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: json.RawMessage(`{"state":"stale"}`)}); err != nil {
				return "", err
			}
			if _, err := transaction.Exec(ctx, `UPDATE carlina.source_preparation_stage_projections
				SET active_job_id=NULL, projection_state='stale', working_generation=0, page_sequence=0,
					cursor_source_object_id=NULL, queued_count=0, cached_count=0, inspecting_count=0,
					catalogue_ready_count=0, failed_count=0, updated_at=clock_timestamp()
				WHERE preparation_id=$1::uuid AND active_job_id=$2::uuid`, locked.ID, lease.JobID); err != nil {
				return "", fmt.Errorf("clear stale source preparation stage job: %w", err)
			}
			if err := transaction.Commit(ctx); err != nil {
				return "", fmt.Errorf("commit stale source preparation stages: %w", err)
			}
			return "stale", nil
		}
		return "", err
	}
	if projection.DirtyGeneration != payload.Generation || projection.WorkingGeneration != payload.Generation {
		projection.WorkingGeneration, projection.Sequence, projection.CursorObjectID = projection.DirtyGeneration, payload.Sequence, ""
		projection.Queued, projection.Cached, projection.Inspecting, projection.CatalogueReady, projection.Failed = 0, 0, 0, 0, 0
		payload.Generation = projection.DirtyGeneration
	}
	if _, err := repository.jobs.HeartbeatTx(ctx, transaction, lease, nil); err != nil {
		return "", err
	}
	page, err := repository.loadPreparationStagePage(ctx, transaction, locked, projection.CursorObjectID)
	if err != nil {
		return "", err
	}
	projection.Queued += page.queued
	projection.Cached += page.cached
	projection.Inspecting += page.inspecting
	projection.CatalogueReady += page.catalogueReady
	projection.Failed += page.failed
	if len(page.objectIDs) == preparationStageProjectionBatchSize {
		nextSequence := payload.Sequence + 1
		nextJobID, err := repository.enqueuePreparationStageProjectionTx(ctx, transaction, locked.ID, payload.Generation, nextSequence)
		if err != nil {
			return "", err
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.source_preparation_stage_projections
			SET working_generation=$2, page_sequence=$3, cursor_source_object_id=$4::uuid, active_job_id=$5::uuid,
				queued_count=$6, cached_count=$7, inspecting_count=$8, catalogue_ready_count=$9, failed_count=$10,
				projection_state='refreshing', updated_at=clock_timestamp()
			WHERE preparation_id=$1::uuid AND dirty_generation=$2 AND active_job_id=$11::uuid`,
			locked.ID, payload.Generation, nextSequence, page.objectIDs[len(page.objectIDs)-1], nextJobID,
			projection.Queued, projection.Cached, projection.Inspecting, projection.CatalogueReady, projection.Failed, lease.JobID)
		if err != nil {
			return "", fmt.Errorf("advance source preparation stage projection: %w", err)
		}
		if command.RowsAffected() != 1 {
			return "", ErrConflict
		}
		if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: json.RawMessage(`{"state":"refreshing"}`)}); err != nil {
			return "", err
		}
		if err := transaction.Commit(ctx); err != nil {
			return "", fmt.Errorf("commit source preparation stage continuation: %w", err)
		}
		return "refreshing", nil
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_preparation_stage_projections
		SET observed_generation=$2, working_generation=$2, page_sequence=$3, cursor_source_object_id=NULL,
			active_job_id=NULL, queued_count=$4, cached_count=$5, inspecting_count=$6, catalogue_ready_count=$7,
			failed_count=$8, projection_state='clean', updated_at=clock_timestamp()
		WHERE preparation_id=$1::uuid AND dirty_generation=$2 AND active_job_id=$9::uuid`, locked.ID,
		payload.Generation, payload.Sequence, projection.Queued, projection.Cached, projection.Inspecting,
		projection.CatalogueReady, projection.Failed, lease.JobID)
	if err != nil {
		return "", fmt.Errorf("publish source preparation stages: %w", err)
	}
	if command.RowsAffected() != 1 {
		return "", ErrConflict
	}
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: json.RawMessage(`{"state":"clean"}`)}); err != nil {
		return "", err
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit source preparation stages: %w", err)
	}
	return "clean", nil
}

// revalidatePreparationStageAuthority is intentionally non-locking. Unlike
// source.prepare, it has no source-object transition to protect; publication
// is fenced by projection dirty_generation and every mutable authority fact
// synchronously invalidates that projection in schema 61.
func (repository *Repository) revalidatePreparationStageAuthority(ctx context.Context, transaction pgx.Tx, locked lockedPreparation) error {
	var present bool
	var err error
	switch locked.Kind {
	case "local_readonly":
		err = transaction.QueryRow(ctx, `
			SELECT TRUE FROM carlina.source_bindings binding
			JOIN carlina.library_memberships membership ON membership.library_id=binding.library_id AND membership.user_id=$2::uuid
			JOIN carlina.users user_record ON user_record.user_id=membership.user_id
			WHERE binding.source_binding_id=$1::uuid AND binding.state='active' AND binding.kind='local_readonly'
				AND binding.runtime_available AND binding.authority_revision=$3 AND membership.state='active'
				AND membership.role IN ('owner','manager','contributor') AND user_record.state='active'`, locked.BindingID, locked.RequestedBy, locked.AuthorityRevision).Scan(&present)
	case "nextcloud_dav":
		err = transaction.QueryRow(ctx, `
			SELECT TRUE FROM carlina.source_bindings binding
			JOIN carlina.library_memberships membership ON membership.library_id=binding.library_id AND membership.user_id=$2::uuid
			JOIN carlina.users user_record ON user_record.user_id=membership.user_id
			JOIN carlina.source_grants source_grant ON source_grant.source_grant_id=binding.nextcloud_source_grant_id
			JOIN carlina.connector_accounts connector ON connector.connector_account_id=source_grant.connector_account_id
			WHERE binding.source_binding_id=$1::uuid AND binding.state='active' AND binding.kind='nextcloud_dav'
				AND binding.authority_revision=$3 AND membership.state='active' AND membership.role IN ('owner','manager','contributor')
				AND user_record.state='active' AND source_grant.state='active' AND source_grant.grant_revision=$3
				AND connector.provider='nextcloud' AND connector.user_id=$2::uuid AND connector.state='active'
				AND EXISTS(SELECT 1 FROM carlina.connector_credentials credential WHERE credential.connector_account_id=connector.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active')`, locked.BindingID, locked.RequestedBy, locked.AuthorityRevision).Scan(&present)
	default:
		return fmt.Errorf("%w: provider kind %q", errPreparationAuthorityLost, locked.Kind)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errPreparationAuthorityLost
	}
	if err != nil {
		return fmt.Errorf("revalidate source preparation stage authority: %w", err)
	}
	if !present {
		return errPreparationAuthorityLost
	}
	return nil
}

func (repository *Repository) FailPreparationStageProjection(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin source preparation stage failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateDead || job.State == jobs.StateCancelled {
		if _, err := transaction.Exec(ctx, `UPDATE carlina.source_preparation_stage_projections
			SET active_job_id=NULL, projection_state='refreshing', updated_at=clock_timestamp()
			WHERE active_job_id=$1::uuid`, lease.JobID); err != nil {
			return jobs.Job{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit source preparation stage failure: %w", err)
	}
	return job, nil
}

type preparationStagePage struct {
	objectIDs                                          []string
	queued, cached, inspecting, catalogueReady, failed int64
}

func (repository *Repository) loadPreparationStagePage(ctx context.Context, transaction pgx.Tx, locked lockedPreparation, cursor string) (preparationStagePage, error) {
	rows, err := transaction.Query(ctx, `
		WITH scope AS (
			SELECT object.source_object_id, object.etag, object.content_length, object.media_type, object.name, object.modified_at
			FROM carlina.source_objects object
			JOIN carlina.source_selection_decisions decision ON decision.source_object_id=object.source_object_id
			 AND decision.source_binding_id=object.source_binding_id AND decision.policy_id=$3::uuid
			WHERE object.source_binding_id=$1::uuid AND object.seen_scan_id=$2::uuid AND object.state='active'
			 AND object.mutation_state='active' AND NOT object.is_collection AND decision.action='include'
			 AND (NULLIF($4,'')::uuid IS NULL OR object.source_object_id > NULLIF($4,'')::uuid)
			ORDER BY object.source_object_id LIMIT $5
		)
		SELECT scope.source_object_id::text,
			COALESCE(materialization.state='requested',FALSE) AS queued,
			COALESCE(materialization.state='cached' AND materialization.cache_blob_id IS NOT NULL AND materialization.revision_id IS NOT NULL,FALSE) AS cached,
			COALESCE(materialization.state='cached' AND inspection.state IN ('queued','running'),FALSE) AS inspecting,
			COALESCE(materialization.state='cached' AND asset.state='active' AND asset.current_revision_id=materialization.revision_id
				 AND revision.state='ready' AND current_revision_blob.state='available' AND `+access.CurrentAssetSourceVisibilitySQL+`,FALSE) AS catalogue_ready,
			COALESCE(materialization.state='failed' OR (materialization.state='cached' AND (inspection.state IN ('dead','cancelled') OR revision.state='failed')),FALSE) AS failed
		FROM scope
		LEFT JOIN LATERAL (
			SELECT * FROM carlina.source_materializations materialization
			WHERE materialization.source_object_id=scope.source_object_id AND materialization.source_binding_id=$1::uuid
			 AND materialization.source_etag=scope.etag AND materialization.source_byte_length=scope.content_length
			 AND materialization.source_media_type=scope.media_type AND materialization.source_name=scope.name
			 AND materialization.source_modified_at IS NOT DISTINCT FROM scope.modified_at
			ORDER BY materialization.created_at DESC, materialization.materialization_id DESC LIMIT 1
		) materialization ON TRUE
		LEFT JOIN carlina.jobs inspection ON inspection.job_id=materialization.inspection_job_id
		LEFT JOIN carlina.assets asset ON asset.asset_id=materialization.asset_id AND asset.library_id=materialization.library_id
		LEFT JOIN carlina.asset_revisions revision ON revision.revision_id=materialization.revision_id AND revision.library_id=materialization.library_id
		LEFT JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
		ORDER BY scope.source_object_id`, locked.BindingID, locked.ScanID, locked.PolicyID, cursor, preparationStageProjectionBatchSize)
	if err != nil {
		return preparationStagePage{}, fmt.Errorf("load source preparation stage page: %w", err)
	}
	defer rows.Close()
	page := preparationStagePage{objectIDs: make([]string, 0, preparationStageProjectionBatchSize)}
	for rows.Next() {
		var id string
		var queued, cached, inspecting, ready, failed bool
		if err := rows.Scan(&id, &queued, &cached, &inspecting, &ready, &failed); err != nil {
			return preparationStagePage{}, fmt.Errorf("scan source preparation stage page: %w", err)
		}
		page.objectIDs = append(page.objectIDs, id)
		if queued {
			page.queued++
		}
		if cached {
			page.cached++
		}
		if inspecting {
			page.inspecting++
		}
		if ready {
			page.catalogueReady++
		}
		if failed {
			page.failed++
		}
	}
	if err := rows.Err(); err != nil {
		return preparationStagePage{}, fmt.Errorf("iterate source preparation stage page: %w", err)
	}
	return page, nil
}

func (repository *Repository) lockPreparationStageProjection(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, payload PreparationStageProjectionJob) (lockedPreparation, preparationStageProjection, error) {
	var locked lockedPreparation
	var projection preparationStageProjection
	var cursor sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT p.preparation_id::text,p.scan_id::text,p.state,p.eligible_count,p.processed_count,p.enqueued_count,p.replayed_count,p.skipped_count,p.run_revision,p.created_at,p.updated_at,p.started_at,p.completed_at,COALESCE(p.failure_code,''),
		 p.source_binding_id::text,b.library_id::text,b.kind,p.selection_policy_id::text,p.requested_by::text,p.authority_revision,
		 projection.projection_state,projection.dirty_generation,projection.observed_generation,projection.working_generation,projection.page_sequence,projection.cursor_source_object_id::text,COALESCE(projection.active_job_id::text,''),projection.queued_count,projection.cached_count,projection.inspecting_count,projection.catalogue_ready_count,projection.failed_count
		FROM carlina.source_bindings b JOIN carlina.source_preparations p ON p.source_binding_id=b.source_binding_id
		 JOIN carlina.source_scans scan ON scan.scan_id=p.scan_id JOIN carlina.source_selection_policies policy ON policy.policy_id=b.active_policy_id AND policy.source_binding_id=b.source_binding_id
		 JOIN carlina.source_preparation_stage_projections projection ON projection.preparation_id=p.preparation_id
		 JOIN carlina.jobs job ON job.job_id=projection.active_job_id
		WHERE p.preparation_id=$1::uuid AND carlina.source_preparation_stage_projection_is_current(p.preparation_id)
		 AND job.job_id=$2::uuid AND job.queue='source' AND job.kind='source.preparation_stage_projection' AND job.state='running' AND job.lease_owner=$3 AND job.lease_token=$4::uuid AND job.lease_expires_at>clock_timestamp()
		FOR UPDATE OF b,p,projection,job`, payload.PreparationID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&locked.ID, &locked.ScanID, &locked.State, &locked.EligibleCount, &locked.ProcessedCount, &locked.EnqueuedCount, &locked.ReplayedCount, &locked.SkippedCount, &locked.RunRevision, &locked.CreatedAt, &locked.UpdatedAt, &locked.StartedAt, &locked.CompletedAt, &locked.FailureCode, &locked.BindingID, &locked.LibraryID, &locked.Kind, &locked.PolicyID, &locked.RequestedBy, &locked.AuthorityRevision,
		&projection.State, &projection.DirtyGeneration, &projection.ObservedGeneration, &projection.WorkingGeneration, &projection.Sequence, &cursor, &projection.ActiveJobID, &projection.Queued, &projection.Cached, &projection.Inspecting, &projection.CatalogueReady, &projection.Failed)
	if err != nil {
		return lockedPreparation{}, preparationStageProjection{}, err
	}
	if cursor.Valid {
		projection.CursorObjectID = cursor.String
	}
	return locked, projection, nil
}

func (repository *Repository) requireCurrentPreparationStageScope(ctx context.Context, transaction pgx.Tx, preparationID, bindingID string) error {
	var present bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.source_preparations p JOIN carlina.source_bindings b ON b.source_binding_id=p.source_binding_id
		 JOIN carlina.source_scans scan ON scan.scan_id=p.scan_id JOIN carlina.source_selection_policies policy ON policy.policy_id=b.active_policy_id AND policy.source_binding_id=b.source_binding_id
		WHERE p.preparation_id=$1::uuid AND p.source_binding_id=$2::uuid
			AND carlina.source_preparation_stage_projection_is_current(p.preparation_id)`, preparationID, bindingID).Scan(&present)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("validate current source preparation stage scope: %w", err)
	}
	if !present {
		return ErrConflict
	}
	return nil
}

func (repository *Repository) enqueuePreparationStageProjectionTx(ctx context.Context, transaction pgx.Tx, preparationID string, generation, sequence int64) (string, error) {
	payload, err := json.Marshal(PreparationStageProjectionJob{PreparationID: preparationID, Generation: generation, Sequence: sequence})
	if err != nil {
		return "", err
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{Queue: "source", Kind: "source.preparation_stage_projection", Payload: payload, Priority: 4, IdempotencyKey: fmt.Sprintf("source.preparation-stage:%s:%d:%d", preparationID, generation, sequence), MaxAttempts: 5})
	if err != nil {
		return "", fmt.Errorf("enqueue source preparation stage projection: %w", err)
	}
	return job.Job.ID, nil
}

func (repository *Repository) completeStalePreparationStageProjection(ctx context.Context, transaction pgx.Tx, lease jobs.Lease, preparationID string) error {
	if _, err := repository.jobs.CompleteTx(ctx, transaction, lease, jobs.Completion{Result: json.RawMessage(`{"state":"stale"}`)}); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `UPDATE carlina.source_preparation_stage_projections
		SET active_job_id=NULL, projection_state='stale', working_generation=0, page_sequence=0,
			cursor_source_object_id=NULL, queued_count=0, cached_count=0, inspecting_count=0,
			catalogue_ready_count=0, failed_count=0, updated_at=clock_timestamp()
		WHERE preparation_id=$1::uuid AND active_job_id=$2::uuid`, preparationID, lease.JobID); err != nil {
		return fmt.Errorf("terminalize stale source preparation stage projection: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit stale source preparation stage projection: %w", err)
	}
	return nil
}

func scanPreparationStageProjection(row interface{ Scan(...any) error }) (preparationStageProjection, error) {
	var value preparationStageProjection
	if err := row.Scan(&value.State, &value.DirtyGeneration, &value.ObservedGeneration, &value.WorkingGeneration, &value.Sequence, &value.CursorObjectID, &value.ActiveJobID, &value.Queued, &value.Cached, &value.Inspecting, &value.CatalogueReady, &value.Failed); err != nil {
		return preparationStageProjection{}, err
	}
	return value, nil
}

func validPreparationStageProjectionJob(value PreparationStageProjectionJob) bool {
	return uuidPattern.MatchString(value.PreparationID) && value.Generation > 0 && value.Sequence > 0
}
