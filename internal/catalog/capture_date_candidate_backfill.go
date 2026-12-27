package catalog

// This file deliberately keeps the historical candidate repair aggregate in
// catalog. It never receives a path or live source metadata: freeze observes
// immutable revision fields, publish rechecks current source authority.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturedate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	CandidateBackfillJobKind     = "media.capture_date_candidate_backfill"
	CandidateBackfillJobPriority = int16(-20)
	candidateBackfillBatch       = 250
	candidateBackfillMaxAttempts = int16(5)
)

var (
	ErrCandidateBackfillAccessDenied = errors.New("capture date candidate backfill is not permitted")
	ErrCandidateBackfillInvalidInput = errors.New("capture date candidate backfill input is invalid")
	ErrCandidateBackfillGeneration   = errors.New("capture date candidate backfill generation does not match")
	ErrCandidateBackfillReplay       = errors.New("capture date candidate backfill idempotency key conflicts")
	ErrCandidateBackfillNoRun        = errors.New("capture date candidate backfill has no matching run")
	candidateBackfillRequestPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	candidateBackfillKeyPattern      = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)
)

// CandidateBackfillActor carries hashed, already-validated browser values.
// They are rechecked with user, membership, and session state in every tx.
type CandidateBackfillActor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

type CandidateBackfillInput struct {
	ExpectedGeneration int64
	IdempotencyKey     string
}

// CandidateBackfillProgress contains aggregate-only counts; it deliberately
// contains neither work cursors, jobs, revisions, nor source witnesses.
type CandidateBackfillProgress struct {
	State            string `json:"state"`
	Examined         int64  `json:"examined"`
	Frozen           int64  `json:"frozen"`
	Processed        int64  `json:"processed"`
	Changed          int64  `json:"changed"`
	Stale            int64  `json:"stale"`
	Unchanged        int64  `json:"unchanged"`
	FilenameAppended int64  `json:"filename_appended"`
	SourceAppended   int64  `json:"source_appended"`
}

type CandidateBackfillRun struct {
	State    string                    `json:"state"`
	Progress CandidateBackfillProgress `json:"progress"`
}

type CandidateBackfillStatus struct {
	Generation  int64                 `json:"generation"`
	CursorEpoch int64                 `json:"cursor_epoch"`
	Run         *CandidateBackfillRun `json:"run,omitempty"`
	Replayed    bool                  `json:"replayed,omitempty"`
}

// CandidateBackfillService is the narrow browser-facing control contract.
type CandidateBackfillService interface {
	CandidateBackfillStatus(context.Context, CandidateBackfillActor, string) (CandidateBackfillStatus, error)
	StartCandidateBackfill(context.Context, CandidateBackfillActor, string, CandidateBackfillInput) (CandidateBackfillStatus, error)
	CancelCandidateBackfill(context.Context, CandidateBackfillActor, string, CandidateBackfillInput) (CandidateBackfillStatus, error)
	RetryCandidateBackfill(context.Context, CandidateBackfillActor, string, CandidateBackfillInput) (CandidateBackfillStatus, error)
}

type candidateBackfillPayload struct {
	RunID     string `json:"run_id"`
	LibraryID string `json:"library_id"`
}

type candidateBackfillState struct {
	generation, epoch int64
	current, latest   string
}

type candidateBackfillRunRow struct {
	id, library, state string
	freezeDone         bool
	cutoffCreated      *time.Time
	cutoffRevision     string
	freezeCreated      *time.Time
	freezeRevision     string
	publishRevision    string
	frozen, processed  int64
	changed, stale     int64
	unchanged          int64
	filename, source   int64
	currentJob         string
	actor              CandidateBackfillActor
}

func (repository *Repository) CandidateBackfillStatus(ctx context.Context, actor CandidateBackfillActor, libraryID string) (CandidateBackfillStatus, error) {
	return database.Retry(ctx, func() (CandidateBackfillStatus, error) {
		return repository.candidateBackfillStatusOnce(ctx, actor, libraryID)
	})
}

func (repository *Repository) candidateBackfillStatusOnce(ctx context.Context, actor CandidateBackfillActor, libraryID string) (CandidateBackfillStatus, error) {
	libraryID, actor, err := normalizeCandidateBackfill(actor, libraryID, false, CandidateBackfillInput{})
	if err != nil {
		return CandidateBackfillStatus{}, ErrCandidateBackfillInvalidInput
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return CandidateBackfillStatus{}, fmt.Errorf("begin candidate backfill status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := authorizeCandidateBackfillOwner(ctx, tx, actor, libraryID); err != nil {
		return CandidateBackfillStatus{}, err
	}
	if state, stateErr := lockCandidateBackfillState(ctx, tx, libraryID); stateErr != nil {
		return CandidateBackfillStatus{}, stateErr
	} else if reconcileErr := reconcileCandidateBackfill(ctx, tx, libraryID, state.current); reconcileErr != nil {
		return CandidateBackfillStatus{}, reconcileErr
	}
	status, err := readCandidateBackfillStatus(ctx, tx, libraryID)
	if err != nil {
		return CandidateBackfillStatus{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CandidateBackfillStatus{}, fmt.Errorf("commit candidate backfill status: %w", err)
	}
	return status, nil
}

func (repository *Repository) StartCandidateBackfill(ctx context.Context, actor CandidateBackfillActor, libraryID string, input CandidateBackfillInput) (CandidateBackfillStatus, error) {
	return repository.controlCandidateBackfill(ctx, actor, libraryID, input, "start")
}
func (repository *Repository) CancelCandidateBackfill(ctx context.Context, actor CandidateBackfillActor, libraryID string, input CandidateBackfillInput) (CandidateBackfillStatus, error) {
	return repository.controlCandidateBackfill(ctx, actor, libraryID, input, "cancel")
}
func (repository *Repository) RetryCandidateBackfill(ctx context.Context, actor CandidateBackfillActor, libraryID string, input CandidateBackfillInput) (CandidateBackfillStatus, error) {
	return repository.controlCandidateBackfill(ctx, actor, libraryID, input, "retry")
}

func (repository *Repository) controlCandidateBackfill(ctx context.Context, actor CandidateBackfillActor, libraryID string, input CandidateBackfillInput, action string) (CandidateBackfillStatus, error) {
	libraryID, actor, err := normalizeCandidateBackfill(actor, libraryID, true, input)
	if err != nil || (action != "start" && action != "cancel" && action != "retry") {
		return CandidateBackfillStatus{}, ErrCandidateBackfillInvalidInput
	}
	digest := candidateBackfillCommandDigest(action, input.ExpectedGeneration)
	for attempt := 1; ; attempt++ {
		status, err := database.Retry(ctx, func() (CandidateBackfillStatus, error) {
			return repository.controlCandidateBackfillOnce(ctx, actor, libraryID, input, action, digest)
		})
		// The same command sent twice at once: the next attempt finds the stored one.
		if attempt < 4 && duplicateCandidateBackfill(err) {
			continue
		}
		return status, err
	}
}

func (repository *Repository) controlCandidateBackfillOnce(ctx context.Context, actor CandidateBackfillActor, libraryID string, input CandidateBackfillInput, action, digest string) (CandidateBackfillStatus, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return CandidateBackfillStatus{}, fmt.Errorf("begin candidate backfill control: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := authorizeCandidateBackfillOwner(ctx, tx, actor, libraryID); err != nil {
		return CandidateBackfillStatus{}, err
	}
	state, err := lockCandidateBackfillState(ctx, tx, libraryID)
	if err != nil {
		return CandidateBackfillStatus{}, err
	}
	if err := reconcileCandidateBackfill(ctx, tx, libraryID, state.current); err != nil {
		return CandidateBackfillStatus{}, err
	}
	state, err = lockCandidateBackfillState(ctx, tx, libraryID)
	if err != nil {
		return CandidateBackfillStatus{}, err
	}
	if replay, found, replayErr := candidateBackfillReplay(ctx, tx, actor, libraryID, input.IdempotencyKey, digest); replayErr != nil {
		return CandidateBackfillStatus{}, replayErr
	} else if found {
		status, statusErr := readCandidateBackfillStatus(ctx, tx, libraryID)
		if statusErr != nil {
			return CandidateBackfillStatus{}, statusErr
		}
		status.Replayed = replay
		if err := tx.Commit(ctx); err != nil {
			return CandidateBackfillStatus{}, err
		}
		return status, nil
	}
	if state.generation != input.ExpectedGeneration {
		return CandidateBackfillStatus{}, ErrCandidateBackfillGeneration
	}
	var runID string
	terminalCancelled := false
	switch action {
	case "start":
		if state.current != "" {
			return CandidateBackfillStatus{}, ErrCandidateBackfillNoRun
		}
		var cutoffCreated *time.Time
		var cutoffRevision sql.NullString
		err = tx.QueryRow(ctx, `SELECT created_at, revision_id::text AS revision_id_text FROM carlina.asset_revisions WHERE library_id=$1::uuid ORDER BY created_at DESC, asset_revisions.revision_id DESC LIMIT 1`, libraryID).Scan(&cutoffCreated, &cutoffRevision)
		if errors.Is(err, pgx.ErrNoRows) {
			cutoffCreated = nil
			err = nil
		}
		if err != nil {
			return CandidateBackfillStatus{}, fmt.Errorf("read candidate backfill cutoff: %w", err)
		}
		var cutoffID any
		if cutoffRevision.Valid {
			cutoffID = cutoffRevision.String
		}
		err = tx.QueryRow(ctx, `INSERT INTO carlina.capture_date_candidate_backfill_runs (library_id, cutoff_created_at, cutoff_revision_id, created_by_user_id, created_by_session_id, request_id) VALUES ($1::uuid,$2,$3::uuid,$4::uuid,$5::uuid,$6) RETURNING run_id::text`, libraryID, cutoffCreated, cutoffID, actor.UserID, actor.SessionID, actor.RequestID).Scan(&runID)
		if err != nil {
			return CandidateBackfillStatus{}, fmt.Errorf("create candidate backfill run: %w", err)
		}
		if err = repository.enqueueCandidateBackfill(ctx, tx, runID, libraryID, 0, 0, true); err != nil {
			return CandidateBackfillStatus{}, err
		}
	case "cancel":
		if state.current == "" {
			return CandidateBackfillStatus{}, ErrCandidateBackfillNoRun
		}
		runID = state.current
		var jobID sql.NullString
		var jobState string
		err = tx.QueryRow(ctx, `SELECT current_job_id::text, state FROM carlina.capture_date_candidate_backfill_runs WHERE run_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, runID, libraryID).Scan(&jobID, &jobState)
		if err != nil {
			return CandidateBackfillStatus{}, fmt.Errorf("lock candidate backfill run: %w", err)
		}
		if jobState == "completed" || jobState == "cancelled" {
			return CandidateBackfillStatus{}, ErrCandidateBackfillNoRun
		}
		if jobState == "dead" {
			_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='cancelled',updated_at=clock_timestamp() WHERE run_id=$1::uuid AND state='dead'`, runID)
			if err != nil {
				return CandidateBackfillStatus{}, err
			}
			_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET current_run_id=NULL,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, libraryID, runID)
			if err != nil {
				return CandidateBackfillStatus{}, err
			}
			terminalCancelled = true
		} else if jobID.Valid {
			job, cancelErr := repository.jobs.RequestCancellationTx(ctx, tx, jobID.String)
			if cancelErr != nil {
				return CandidateBackfillStatus{}, cancelErr
			}
			if job.State == jobs.StateCancelled {
				_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='cancelled', completed_at=clock_timestamp(), updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID)
				if err != nil {
					return CandidateBackfillStatus{}, err
				}
				terminalCancelled = true
				_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET current_run_id=NULL WHERE library_id=$1::uuid`, libraryID)
				if err != nil {
					return CandidateBackfillStatus{}, err
				}
			} else {
				_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='cancel_requested', updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID)
				if err != nil {
					return CandidateBackfillStatus{}, err
				}
			}
		}
	case "retry":
		if state.current == "" {
			return CandidateBackfillStatus{}, ErrCandidateBackfillNoRun
		}
		runID = state.current
		var runState string
		err = tx.QueryRow(ctx, `SELECT state FROM carlina.capture_date_candidate_backfill_runs WHERE run_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, runID, libraryID).Scan(&runState)
		if database.IsTransactionConflict(err) {
			return CandidateBackfillStatus{}, err
		}
		if err != nil || runState != "dead" {
			return CandidateBackfillStatus{}, ErrCandidateBackfillNoRun
		}
		var batch int64
		if err = tx.QueryRow(ctx, `SELECT COALESCE(max(batch_number),-1)+1 FROM carlina.capture_date_candidate_backfill_jobs WHERE run_id=$1::uuid`, runID).Scan(&batch); err != nil {
			return CandidateBackfillStatus{}, err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state=CASE WHEN freeze_completed_at IS NULL THEN 'queued' ELSE 'publishing' END, completed_at=NULL, updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID); err != nil {
			return CandidateBackfillStatus{}, err
		}
		if err = repository.enqueueCandidateBackfill(ctx, tx, runID, libraryID, batch, batch, false); err != nil {
			return CandidateBackfillStatus{}, err
		}
	}
	next := state.generation + 1
	if _, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states
		SET generation=$2,
			current_run_id=CASE WHEN $4='cancel' AND EXISTS (
				SELECT 1 FROM carlina.capture_date_candidate_backfill_runs run
				WHERE run.run_id=$3::uuid AND run.state='cancelled'
			) THEN NULL ELSE COALESCE(current_run_id,$3::uuid) END,
			latest_run_id=$3::uuid,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, libraryID, next, runID, action); err != nil {
		return CandidateBackfillStatus{}, err
	}
	if err = insertCandidateBackfillCommand(ctx, tx, actor, libraryID, runID, action, digest, input.ExpectedGeneration, next, input.IdempotencyKey); err != nil {
		return CandidateBackfillStatus{}, err
	}
	if err = insertCandidateBackfillAudit(ctx, tx, actor, libraryID, runID, "capture_date_candidate_backfill."+action, "success", map[string]any{"generation": next}); err != nil {
		return CandidateBackfillStatus{}, err
	}
	if terminalCancelled {
		if err = insertCandidateBackfillAudit(ctx, tx, actor, libraryID, runID, "capture_date_candidate_backfill.cancelled", "success", map[string]any{}); err != nil {
			return CandidateBackfillStatus{}, err
		}
	}
	status, err := readCandidateBackfillStatus(ctx, tx, libraryID)
	if err != nil {
		return CandidateBackfillStatus{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CandidateBackfillStatus{}, fmt.Errorf("commit candidate backfill control: %w", err)
	}
	return status, nil
}

func (repository *Repository) enqueueCandidateBackfill(ctx context.Context, tx pgx.Tx, runID, libraryID string, batch, sequence int64, root bool) error {
	payload, err := json.Marshal(candidateBackfillPayload{RunID: runID, LibraryID: libraryID})
	if err != nil {
		return err
	}
	enqueued, err := repository.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "media", Kind: CandidateBackfillJobKind, Payload: payload, Priority: CandidateBackfillJobPriority, IdempotencyKey: fmt.Sprintf("capture-date-candidate-backfill:%s:%d", runID, batch), MaxAttempts: candidateBackfillMaxAttempts})
	if err != nil {
		return fmt.Errorf("enqueue candidate backfill: %w", err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.capture_date_candidate_backfill_jobs (job_id,run_id,library_id,batch_number,sequence_number) VALUES ($1::uuid,$2::uuid,$3::uuid,$4,$5)`, enqueued.Job.ID, runID, libraryID, batch, sequence); err != nil {
		return fmt.Errorf("bind candidate backfill job: %w", err)
	}
	if root {
		_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET root_job_id=$2::uuid,current_job_id=$2::uuid WHERE run_id=$1::uuid`, runID, enqueued.Job.ID)
	} else {
		_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET current_job_id=$2::uuid WHERE run_id=$1::uuid`, runID, enqueued.Job.ID)
	}
	return err
}

// ProcessCaptureDateCandidateBackfill advances one durable 250-row phase.
// A freeze is always complete before the first append, making its membership
// independent of the interleaving of historical replacement/revocation work.
func (repository *Repository) ProcessCaptureDateCandidateBackfill(ctx context.Context, job jobs.Job) (jobs.State, error) {
	if job.Kind != CandidateBackfillJobKind {
		return "", ErrCandidateBackfillInvalidInput
	}
	payload, err := decodeCandidateBackfillPayload(job.Payload)
	if err != nil {
		return "", ErrCandidateBackfillInvalidInput
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin candidate backfill: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	state, err := lockCandidateBackfillState(ctx, tx, payload.LibraryID)
	if err != nil {
		return "", err
	}
	run, err := lockCandidateBackfillRun(ctx, tx, payload)
	if err != nil {
		return "", err
	}
	if err := verifyCandidateBackfillJob(ctx, tx, job.ID, payload); err != nil {
		return "", err
	}
	if state.current != run.id {
		completed, completeErr := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"superseded"}`)})
		if completeErr != nil {
			return "", completeErr
		}
		if err := tx.Commit(ctx); err != nil {
			return "", err
		}
		return completed.State, nil
	}
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), json.RawMessage(`{"phase":"capture_date_candidate_backfill"}`))
	if err != nil {
		return "", err
	}
	if heartbeat.CancelRequestedAt != nil || run.state == "cancel_requested" {
		return repository.cancelCandidateBackfillRun(ctx, tx, job, payload, run)
	}
	if run.state == "completed" || run.state == "cancelled" || run.state == "dead" {
		completed, completeErr := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"terminal"}`)})
		if completeErr != nil {
			return "", completeErr
		}
		if err := tx.Commit(ctx); err != nil {
			return "", err
		}
		return completed.State, nil
	}
	if run.state == "queued" || run.state == "freezing" {
		return repository.freezeCandidateBackfill(ctx, tx, job, payload, run)
	}
	return repository.publishCandidateBackfill(ctx, tx, job, payload, run)
}

func (repository *Repository) freezeCandidateBackfill(ctx context.Context, tx pgx.Tx, job jobs.Job, payload candidateBackfillPayload, run candidateBackfillRunRow) (jobs.State, error) {
	if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='freezing',started_at=COALESCE(started_at,clock_timestamp()),updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id); err != nil {
		return "", err
	}
	type frontierRow struct {
		revision string
		created  time.Time
	}
	frontier := make([]frontierRow, 0, candidateBackfillBatch)
	if run.cutoffCreated != nil {
		var rows pgx.Rows
		var err error
		if run.freezeCreated == nil {
			rows, err = tx.Query(ctx, `SELECT revision_id::text,created_at FROM carlina.asset_revisions
				WHERE library_id=$1::uuid AND (created_at,revision_id) <= ($2::timestamptz,$3::uuid)
				ORDER BY created_at,asset_revisions.revision_id LIMIT $4`, payload.LibraryID, run.cutoffCreated, run.cutoffRevision, candidateBackfillBatch)
		} else {
			rows, err = tx.Query(ctx, `SELECT revision_id::text,created_at FROM carlina.asset_revisions
				WHERE library_id=$1::uuid AND (created_at,revision_id) > ($2::timestamptz,$3::uuid)
				  AND (created_at,revision_id) <= ($4::timestamptz,$5::uuid)
				ORDER BY created_at,asset_revisions.revision_id LIMIT $6`, payload.LibraryID, run.freezeCreated, run.freezeRevision, run.cutoffCreated, run.cutoffRevision, candidateBackfillBatch)
		}
		if err != nil {
			return "", fmt.Errorf("read candidate backfill freeze frontier: %w", err)
		}
		for rows.Next() {
			var item frontierRow
			if err := rows.Scan(&item.revision, &item.created); err != nil {
				rows.Close()
				return "", fmt.Errorf("scan candidate backfill freeze frontier: %w", err)
			}
			frontier = append(frontier, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", fmt.Errorf("iterate candidate backfill freeze frontier: %w", err)
		}
		rows.Close()
	}
	frontierIDs := make([]string, len(frontier))
	for index := range frontier {
		frontierIDs[index] = frontier[index].revision
	}
	type frozenRow struct {
		revision, asset string
		filename        string
		modified        *time.Time
		created         time.Time
		filenameExists  bool
		sourceExists    bool
	}
	items := make([]frozenRow, 0, candidateBackfillBatch)
	if len(frontierIDs) > 0 {
		rows, err := tx.Query(ctx, `WITH frontier AS (
			SELECT revision_id,ordinality FROM unnest($1::uuid[]) WITH ORDINALITY AS selected(revision_id,ordinality)
		)
		SELECT revision.revision_id::text,revision.asset_id::text,revision.source_filename,revision.source_modified_at,revision.created_at,
			filename_fact.revision_id IS NOT NULL,source_fact.revision_id IS NOT NULL
		FROM frontier
		JOIN carlina.asset_revisions revision ON revision.revision_id=frontier.revision_id AND revision.library_id=$2::uuid
		JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
		LEFT JOIN carlina.asset_revision_date_facts filename_fact ON filename_fact.revision_id=revision.revision_id AND filename_fact.source='filename' AND filename_fact.rule_version='filename-date-v1'
		LEFT JOIN carlina.asset_revision_date_facts source_fact ON source_fact.revision_id=revision.revision_id AND source_fact.source='source' AND source_fact.rule_version='source-modified-v1'
		WHERE asset.state='active' AND asset.current_revision_id=revision.revision_id AND revision.state='ready'
		  AND (filename_fact.revision_id IS NULL OR source_fact.revision_id IS NULL)
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		ORDER BY frontier.ordinality`, frontierIDs, payload.LibraryID)
		if err != nil {
			return "", fmt.Errorf("read candidate backfill eligible frontier: %w", err)
		}
		for rows.Next() {
			var item frozenRow
			if err := rows.Scan(&item.revision, &item.asset, &item.filename, &item.modified, &item.created, &item.filenameExists, &item.sourceExists); err != nil {
				rows.Close()
				return "", fmt.Errorf("scan candidate backfill eligible frontier: %w", err)
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", fmt.Errorf("iterate candidate backfill eligible frontier: %w", err)
		}
		rows.Close()
	}
	var frozen int64
	var lastCreated *time.Time
	lastRevision := ""
	if len(frontier) > 0 {
		lastCreated = &frontier[len(frontier)-1].created
		lastRevision = frontier[len(frontier)-1].revision
	}
	for _, item := range items {
		candidate := capturedate.FilenameV1(item.filename)
		var local any
		var precision any
		if candidate != nil && !item.filenameExists {
			local = candidate.CapturedLocal
			precision = candidate.Precision
		}
		modified := item.modified
		if item.sourceExists {
			modified = nil
		}
		if modified != nil {
			v := modified.UTC().Truncate(time.Second)
			modified = &v
		}
		if local == nil && modified == nil {
			continue
		}
		command, err := tx.Exec(ctx, `INSERT INTO carlina.capture_date_candidate_backfill_work_items(run_id,revision_id,asset_id,library_id,filename_captured_local,filename_precision,source_modified_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7) ON CONFLICT DO NOTHING`, run.id, item.revision, item.asset, payload.LibraryID, local, precision, modified)
		if err != nil {
			return "", fmt.Errorf("freeze candidate witness: %w", err)
		}
		frozen += command.RowsAffected()
	}
	if len(frontier) == candidateBackfillBatch {
		if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET freeze_cursor_created_at=$2,freeze_cursor_revision_id=$3::uuid,freeze_scanned_count=freeze_scanned_count+$4,frozen_count=frozen_count+$5,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, lastCreated, lastRevision, len(frontier), frozen); err != nil {
			return "", err
		}
		if err := repository.continueCandidateBackfill(ctx, tx, run.id, payload.LibraryID); err != nil {
			return "", err
		}
		return repository.completeCandidateBackfillJob(ctx, tx, job, `{"status":"freezing"}`)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='publishing',freeze_completed_at=clock_timestamp(),freeze_scanned_count=freeze_scanned_count+$2,frozen_count=frozen_count+$3,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, len(frontier), frozen); err != nil {
		return "", err
	}
	if err := repository.continueCandidateBackfill(ctx, tx, run.id, payload.LibraryID); err != nil {
		return "", err
	}
	return repository.completeCandidateBackfillJob(ctx, tx, job, `{"status":"frozen"}`)
}

func (repository *Repository) publishCandidateBackfill(ctx context.Context, tx pgx.Tx, job jobs.Job, payload candidateBackfillPayload, run candidateBackfillRunRow) (jobs.State, error) {
	rows, err := tx.Query(ctx, `SELECT revision_id::text,asset_id::text,filename_captured_local,filename_precision,source_modified_at FROM carlina.capture_date_candidate_backfill_work_items WHERE run_id=$1::uuid AND ($2::uuid IS NULL OR revision_id>$2::uuid) ORDER BY revision_id LIMIT $3 FOR KEY SHARE`, run.id, nullableUUID(run.publishRevision), candidateBackfillBatch)
	if err != nil {
		return "", fmt.Errorf("read candidate backfill publish frontier: %w", err)
	}
	defer rows.Close()
	type work struct {
		revision, asset string
		local           *time.Time
		precision       sql.NullString
		modified        *time.Time
	}
	items := make([]work, 0, candidateBackfillBatch)
	for rows.Next() {
		var x work
		if err := rows.Scan(&x.revision, &x.asset, &x.local, &x.precision, &x.modified); err != nil {
			return "", err
		}
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	changed, stale, unchanged, filename, source := int64(0), int64(0), int64(0), int64(0), int64(0)
	derivedChanged := false
	last := ""
	for _, item := range items {
		last = item.revision
		binding, lockErr := access.LockDerivativeSourceBinding(ctx, tx, item.asset, payload.LibraryID)
		if errors.Is(lockErr, ErrSourceAuthorityLost) {
			stale++
			continue
		}
		if lockErr != nil {
			return "", lockErr
		}
		var exists bool
		err := tx.QueryRow(ctx, `SELECT TRUE FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id WHERE asset.asset_id=$1::uuid AND asset.library_id=$2::uuid AND asset.current_revision_id=$3::uuid AND asset.state='active' AND revision.state='ready' AND blob.state='available' FOR UPDATE OF asset,revision,blob`, item.asset, payload.LibraryID, item.revision).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			stale++
			continue
		}
		if err != nil {
			return "", err
		}
		if err = access.LockCurrentAssetSourceAuthority(ctx, tx, item.asset, payload.LibraryID, binding); errors.Is(err, ErrSourceAuthorityLost) {
			stale++
			continue
		}
		if err != nil {
			return "", err
		}
		if err = access.RequireCurrentAssetSourceAuthority(ctx, tx, item.asset, payload.LibraryID); errors.Is(err, ErrSourceAuthorityLost) {
			stale++
			continue
		}
		if err != nil {
			return "", err
		}
		itemChanged := false
		if item.local != nil && item.precision.Valid {
			command, insertErr := tx.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,captured_local,precision) VALUES($1::uuid,$2::uuid,$3::uuid,'filename','filename-date-v1','unresolved_local','filename_structured',$4,$5) ON CONFLICT(revision_id,source,rule_version) DO NOTHING`, item.revision, item.asset, payload.LibraryID, item.local, item.precision.String)
			if insertErr != nil {
				return "", insertErr
			}
			if command.RowsAffected() > 0 {
				filename++
				itemChanged = true
			}
		}
		if item.modified != nil {
			command, insertErr := tx.Exec(ctx, `INSERT INTO carlina.asset_revision_date_facts(revision_id,asset_id,library_id,source,rule_version,status,confidence,resolved_at,precision) VALUES($1::uuid,$2::uuid,$3::uuid,'source','source-modified-v1','resolved','source_reported',$4,'second') ON CONFLICT(revision_id,source,rule_version) DO NOTHING`, item.revision, item.asset, payload.LibraryID, item.modified.UTC().Truncate(time.Second))
			if insertErr != nil {
				return "", insertErr
			}
			if command.RowsAffected() > 0 {
				source++
				itemChanged = true
			}
		}
		if item.local != nil && repository.captureTimezonePublisher != nil {
			derived, deriveErr := repository.captureTimezonePublisher.PublishActiveCaptureFact(ctx, tx, capturetime.ActiveFactInput{RevisionID: item.revision, AssetID: item.asset, LibraryID: payload.LibraryID})
			if deriveErr != nil {
				return "", deriveErr
			}
			derivedChanged = derivedChanged || derived
			itemChanged = itemChanged || derived
		}
		if itemChanged {
			changed++
		} else {
			unchanged++
		}
	}
	if (filename+source) > 0 || derivedChanged {
		if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET cursor_epoch=cursor_epoch+1,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, payload.LibraryID); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET publish_cursor_revision_id=NULLIF($2,'')::uuid,processed_count=processed_count+$3,changed_item_count=changed_item_count+$4,stale_item_count=stale_item_count+$5,unchanged_item_count=unchanged_item_count+$6,filename_appended_count=filename_appended_count+$7,source_appended_count=source_appended_count+$8,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, last, len(items), changed, stale, unchanged, filename, source); err != nil {
		return "", err
	}
	if len(items) == candidateBackfillBatch {
		if err := repository.continueCandidateBackfill(ctx, tx, run.id, payload.LibraryID); err != nil {
			return "", err
		}
		return repository.completeCandidateBackfillJob(ctx, tx, job, `{"status":"publishing"}`)
	}
	var examined, frozen, processed, totalChanged, totalStale, totalUnchanged, totalFilename, totalSource int64
	if err := tx.QueryRow(ctx, `SELECT freeze_scanned_count,frozen_count,processed_count,changed_item_count,stale_item_count,unchanged_item_count,filename_appended_count,source_appended_count FROM carlina.capture_date_candidate_backfill_runs WHERE run_id=$1::uuid`, run.id).Scan(&examined, &frozen, &processed, &totalChanged, &totalStale, &totalUnchanged, &totalFilename, &totalSource); err != nil {
		return "", err
	}
	if frozen != processed {
		return "", fmt.Errorf("candidate backfill completion proof failed")
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='completed',completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET current_run_id=NULL,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, payload.LibraryID, run.id); err != nil {
		return "", err
	}
	if err := insertCandidateBackfillAudit(ctx, tx, run.actor, payload.LibraryID, run.id, "capture_date_candidate_backfill.completed", "success", map[string]any{
		"examined": examined, "frozen": frozen, "processed": processed,
		"changed": totalChanged, "stale": totalStale, "unchanged": totalUnchanged,
		"filename_appended": totalFilename, "source_appended": totalSource,
	}); err != nil {
		return "", err
	}
	return repository.completeCandidateBackfillJob(ctx, tx, job, `{"status":"completed"}`)
}

func (repository *Repository) continueCandidateBackfill(ctx context.Context, tx pgx.Tx, runID, libraryID string) error {
	var batch int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(batch_number),-1)+1 FROM carlina.capture_date_candidate_backfill_jobs WHERE run_id=$1::uuid`, runID).Scan(&batch); err != nil {
		return err
	}
	return repository.enqueueCandidateBackfill(ctx, tx, runID, libraryID, batch, batch, false)
}
func (repository *Repository) completeCandidateBackfillJob(ctx context.Context, tx pgx.Tx, job jobs.Job, result string) (jobs.State, error) {
	completed, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(result)})
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return completed.State, nil
}
func (repository *Repository) cancelCandidateBackfillRun(ctx context.Context, tx pgx.Tx, job jobs.Job, payload candidateBackfillPayload, run candidateBackfillRunRow) (jobs.State, error) {
	failed, err := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), jobs.Failure{Code: "capture_date_candidate_backfill.cancelled", Message: "cancellation requested", Retryable: false})
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, payload.LibraryID, run.id); err != nil {
		return "", err
	}
	if err = insertCandidateBackfillAudit(ctx, tx, run.actor, payload.LibraryID, run.id, "capture_date_candidate_backfill.cancelled", "success", map[string]any{}); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return failed.State, nil
}

// FailCaptureDateCandidateBackfill couples generic retry exhaustion to the
// aggregate, so Status can recover without trusting opaque job payloads.
func (repository *Repository) FailCaptureDateCandidateBackfill(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	if job.Kind != CandidateBackfillJobKind {
		return jobs.Job{}, ErrCandidateBackfillInvalidInput
	}
	payload, err := decodeCandidateBackfillPayload(job.Payload)
	if err != nil {
		return jobs.Job{}, ErrCandidateBackfillInvalidInput
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	state, err := lockCandidateBackfillState(ctx, tx, payload.LibraryID)
	if err != nil {
		return jobs.Job{}, err
	}
	run, err := lockCandidateBackfillRun(ctx, tx, payload)
	if err != nil {
		return jobs.Job{}, err
	}
	if err = verifyCandidateBackfillJob(ctx, tx, job.ID, payload); err != nil {
		return jobs.Job{}, err
	}
	if state.current != run.id {
		failed, failErr := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
		if failErr != nil {
			return jobs.Job{}, failErr
		}
		if err := tx.Commit(ctx); err != nil {
			return jobs.Job{}, err
		}
		return failed, nil
	}
	failed, err := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if failed.State == jobs.StateCancelled {
		_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE run_id=$1::uuid AND state NOT IN('completed','cancelled','dead')`, run.id)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET current_run_id=NULL WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, payload.LibraryID, run.id)
		}
		if err == nil {
			err = insertCandidateBackfillAudit(ctx, tx, run.actor, payload.LibraryID, run.id, "capture_date_candidate_backfill.cancelled", "success", map[string]any{})
		}
	}
	if failed.State == jobs.StateDead {
		_, err = tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state='dead',completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE run_id=$1::uuid AND state NOT IN('completed','cancelled','dead')`, run.id)
		if err == nil {
			err = insertCandidateBackfillAudit(ctx, tx, run.actor, payload.LibraryID, run.id, "capture_date_candidate_backfill.dead", "failure", map[string]any{})
		}
	}
	if err != nil {
		return jobs.Job{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return failed, nil
}

func normalizeCandidateBackfill(actor CandidateBackfillActor, libraryID string, mutation bool, input CandidateBackfillInput) (string, CandidateBackfillActor, error) {
	libraryID = strings.ToLower(strings.TrimSpace(libraryID))
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = strings.TrimSpace(actor.RequestID)
	if !uuidPattern.MatchString(libraryID) || !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(actor.SessionID) || !digestPattern.MatchString(actor.CSRFHash) || (mutation && (!candidateBackfillRequestPattern.MatchString(actor.RequestID) || input.ExpectedGeneration < 0 || input.IdempotencyKey != strings.TrimSpace(input.IdempotencyKey) || !candidateBackfillKeyPattern.MatchString(input.IdempotencyKey))) {
		return "", CandidateBackfillActor{}, ErrCandidateBackfillInvalidInput
	}
	return libraryID, actor, nil
}
func authorizeCandidateBackfillOwner(ctx context.Context, tx pgx.Tx, actor CandidateBackfillActor, libraryID string) error {
	var allowed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=s.user_id AND m.library_id=$4::uuid WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.csrf_hash=$3 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND m.role='owner')`, actor.SessionID, actor.UserID, actor.CSRFHash, libraryID).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("authorize candidate backfill owner: %w", err)
	}
	if !allowed {
		return ErrCandidateBackfillAccessDenied
	}
	return nil
}
func lockCandidateBackfillState(ctx context.Context, tx pgx.Tx, libraryID string) (candidateBackfillState, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.capture_date_candidate_backfill_library_states(library_id)VALUES($1::uuid) ON CONFLICT DO NOTHING`, libraryID); err != nil {
		return candidateBackfillState{}, err
	}
	var s candidateBackfillState
	var current, latest sql.NullString
	err := tx.QueryRow(ctx, `SELECT generation,cursor_epoch,current_run_id::text,latest_run_id::text FROM carlina.capture_date_candidate_backfill_library_states WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&s.generation, &s.epoch, &current, &latest)
	s.current = nullableCandidateString(current)
	s.latest = nullableCandidateString(latest)
	return s, err
}
func readCandidateBackfillStatus(ctx context.Context, tx pgx.Tx, libraryID string) (CandidateBackfillStatus, error) {
	var status CandidateBackfillStatus
	var state sql.NullString
	var examined, frozen, processed, changed, stale, unchanged, filename, source sql.NullInt64
	err := tx.QueryRow(ctx, `SELECT s.generation,s.cursor_epoch,r.state,r.freeze_scanned_count,r.frozen_count,r.processed_count,r.changed_item_count,r.stale_item_count,r.unchanged_item_count,r.filename_appended_count,r.source_appended_count FROM carlina.capture_date_candidate_backfill_library_states s LEFT JOIN carlina.capture_date_candidate_backfill_runs r ON r.run_id=s.latest_run_id WHERE s.library_id=$1::uuid`, libraryID).Scan(&status.Generation, &status.CursorEpoch, &state, &examined, &frozen, &processed, &changed, &stale, &unchanged, &filename, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return CandidateBackfillStatus{}, nil
	}
	if err != nil {
		return CandidateBackfillStatus{}, err
	}
	if state.Valid {
		status.Run = &CandidateBackfillRun{State: state.String, Progress: CandidateBackfillProgress{State: state.String, Examined: nullableCandidateInt64(examined), Frozen: nullableCandidateInt64(frozen), Processed: nullableCandidateInt64(processed), Changed: nullableCandidateInt64(changed), Stale: nullableCandidateInt64(stale), Unchanged: nullableCandidateInt64(unchanged), FilenameAppended: nullableCandidateInt64(filename), SourceAppended: nullableCandidateInt64(source)}}
	}
	return status, nil
}
func candidateBackfillReplay(ctx context.Context, tx pgx.Tx, actor CandidateBackfillActor, libraryID, key, digest string) (bool, bool, error) {
	var existing string
	err := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.capture_date_candidate_backfill_commands WHERE actor_user_id=$1::uuid AND library_id=$2::uuid AND idempotency_key=$3`, actor.UserID, libraryID, key).Scan(&existing)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if existing != digest {
		return false, false, ErrCandidateBackfillReplay
	}
	return true, true, nil
}
func insertCandidateBackfillCommand(ctx context.Context, tx pgx.Tx, actor CandidateBackfillActor, libraryID, runID, action, digest string, expected, result int64, key string) error {
	_, err := tx.Exec(ctx, `INSERT INTO carlina.capture_date_candidate_backfill_commands(library_id,run_id,command,command_sha256,expected_generation,resulting_generation,actor_user_id,actor_session_id,request_id,idempotency_key)VALUES($1::uuid,$2::uuid,$3,$4,$5,$6,$7::uuid,$8::uuid,$9,$10)`, libraryID, runID, action, digest, expected, result, actor.UserID, actor.SessionID, actor.RequestID, key)
	return err
}
func insertCandidateBackfillAudit(ctx context.Context, tx pgx.Tx, actor CandidateBackfillActor, libraryID, runID, event, outcome string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details)VALUES($1::uuid,$2::uuid,$3::uuid,$4,'capture_date_candidate_backfill',$5,$6,$7,$8::jsonb)`, actor.UserID, actor.SessionID, libraryID, event, runID, outcome, actor.RequestID, document)
	return err
}
func candidateBackfillCommandDigest(action string, generation int64) string {
	value := sha256.Sum256([]byte(fmt.Sprintf("candidate-backfill-v1\x00%s\x00%d", action, generation)))
	return hex.EncodeToString(value[:])
}
func decodeCandidateBackfillPayload(raw json.RawMessage) (candidateBackfillPayload, error) {
	var p candidateBackfillPayload
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil || dec.Decode(&struct{}{}) != io.EOF || !uuidPattern.MatchString(strings.ToLower(p.RunID)) || !uuidPattern.MatchString(strings.ToLower(p.LibraryID)) {
		return candidateBackfillPayload{}, ErrCandidateBackfillInvalidInput
	}
	return p, nil
}
func lockCandidateBackfillRun(ctx context.Context, tx pgx.Tx, p candidateBackfillPayload) (candidateBackfillRunRow, error) {
	var r candidateBackfillRunRow
	var cutoffCreated, freezeCreated sql.NullTime
	var cutoffRevision, freezeRevision, publish, current sql.NullString
	err := tx.QueryRow(ctx, `SELECT run_id::text,library_id::text,state,freeze_completed_at IS NOT NULL,cutoff_created_at,cutoff_revision_id::text,freeze_cursor_created_at,freeze_cursor_revision_id::text,publish_cursor_revision_id::text,frozen_count,processed_count,changed_item_count,stale_item_count,unchanged_item_count,filename_appended_count,source_appended_count,current_job_id::text,created_by_user_id::text,created_by_session_id::text,request_id FROM carlina.capture_date_candidate_backfill_runs WHERE run_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, p.RunID, p.LibraryID).Scan(&r.id, &r.library, &r.state, &r.freezeDone, &cutoffCreated, &cutoffRevision, &freezeCreated, &freezeRevision, &publish, &r.frozen, &r.processed, &r.changed, &r.stale, &r.unchanged, &r.filename, &r.source, &current, &r.actor.UserID, &r.actor.SessionID, &r.actor.RequestID)
	r.cutoffCreated = nullableTime(cutoffCreated)
	r.cutoffRevision = nullableCandidateString(cutoffRevision)
	r.freezeCreated = nullableTime(freezeCreated)
	r.freezeRevision = nullableCandidateString(freezeRevision)
	r.publishRevision = nullableCandidateString(publish)
	r.currentJob = nullableCandidateString(current)
	if errors.Is(err, pgx.ErrNoRows) {
		return candidateBackfillRunRow{}, ErrCandidateBackfillNoRun
	}
	return r, err
}
func verifyCandidateBackfillJob(ctx context.Context, tx pgx.Tx, jobID string, p candidateBackfillPayload) error {
	var found bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.capture_date_candidate_backfill_jobs WHERE job_id=$1::uuid AND run_id=$2::uuid AND library_id=$3::uuid)`, jobID, p.RunID, p.LibraryID).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return ErrCandidateBackfillInvalidInput
	}
	return nil
}

// reconcileCandidateBackfill closes an aggregate whose current durable job was
// terminalized by the generic queue reaper while no worker held its lease.
func reconcileCandidateBackfill(ctx context.Context, tx pgx.Tx, libraryID, runID string) error {
	if runID == "" {
		return nil
	}
	var state string
	var jobState sql.NullString
	var actor CandidateBackfillActor
	err := tx.QueryRow(ctx, `SELECT run.state,job.state,run.created_by_user_id::text,run.created_by_session_id::text,run.request_id
		FROM carlina.capture_date_candidate_backfill_runs run
		LEFT JOIN carlina.jobs job ON job.job_id=run.current_job_id
		WHERE run.run_id=$1::uuid AND run.library_id=$2::uuid FOR UPDATE OF run`, runID, libraryID).Scan(&state, &jobState, &actor.UserID, &actor.SessionID, &actor.RequestID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !jobState.Valid || (jobState.String != string(jobs.StateDead) && jobState.String != string(jobs.StateCancelled)) || state == "completed" || state == "cancelled" || state == "dead" {
		return err
	}
	next := "dead"
	outcome := "failure"
	event := "capture_date_candidate_backfill.dead"
	if jobState.String == string(jobs.StateCancelled) {
		next, outcome, event = "cancelled", "success", "capture_date_candidate_backfill.cancelled"
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_runs SET state=$2,completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE run_id=$1::uuid`, runID, next); err != nil {
		return err
	}
	if next == "cancelled" {
		if _, err := tx.Exec(ctx, `UPDATE carlina.capture_date_candidate_backfill_library_states SET current_run_id=NULL,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND current_run_id=$2::uuid`, libraryID, runID); err != nil {
			return err
		}
	}
	return insertCandidateBackfillAudit(ctx, tx, actor, libraryID, runID, event, outcome, map[string]any{})
}
func nullableUUID(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func nullableTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	result := value.Time.UTC()
	return &result
}
func nullableCandidateString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}
func nullableCandidateInt64(value sql.NullInt64) int64 {
	if value.Valid {
		return value.Int64
	}
	return 0
}
func duplicateCandidateBackfill(err error) bool {
	var postgres *pgconn.PgError
	return errors.As(err, &postgres) && postgres.Code == "23505"
}
