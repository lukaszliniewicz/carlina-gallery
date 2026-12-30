package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const selectionActivationJobKind = "source.selection_activate"
const selectionActivationDeadline = time.Hour

// SelectionActivationWork exposes aggregate durable progress, never source paths.
type SelectionActivationWork struct {
	ID              string    `json:"id"`
	PolicyID        string    `json:"policy_id"`
	State           string    `json:"state"`
	ChecksCompleted int64     `json:"checks_completed"`
	Passes          int       `json:"passes"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	FailureCode     string    `json:"failure_code,omitempty"`
}

type SelectionActivationJob struct {
	WorkID   string `json:"work_id"`
	Sequence int64  `json:"sequence"`
}

type SelectionActivationBatch struct {
	State           string `json:"state"`
	ChecksCompleted int64  `json:"checks_completed"`
}

type lockedSelectionActivation struct {
	SelectionActivationWork
	BindingID, PreviousPolicyID, ActorUserID, ActorSessionID, RequestID, JobID, Cursor string
	Generation, AuthorityRevision, Sequence                                            int64
	// TakesBack is the entry in the log of changes that this takes back, if it does.
	TakesBack string
	// Adding means that somebody has chosen this while they added the folder.
	Adding bool
}

const selectionActivationColumns = `work_id::text, policy_id::text, state, checks_completed, passes,
 created_at, updated_at, COALESCE(failure_code,'')`

func scanSelectionActivation(row pgx.Row) (*SelectionActivationWork, error) {
	var work SelectionActivationWork
	err := row.Scan(&work.ID, &work.PolicyID, &work.State, &work.ChecksCompleted, &work.Passes, &work.CreatedAt, &work.UpdatedAt, &work.FailureCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load source selection activation: %w", err)
	}
	return &work, nil
}

func loadLatestSelectionActivation(ctx context.Context, tx pgx.Tx, bindingID string) (*SelectionActivationWork, error) {
	return scanSelectionActivation(tx.QueryRow(ctx, `SELECT `+selectionActivationColumns+`
 FROM carlina.source_selection_activation_work WHERE source_binding_id=$1::uuid
 ORDER BY created_at DESC,work_id DESC LIMIT 1`, bindingID))
}

func (repository *Repository) enqueueSelectionActivation(ctx context.Context, tx pgx.Tx, workID string, sequence int64) (string, error) {
	payload, err := json.Marshal(SelectionActivationJob{WorkID: workID, Sequence: sequence})
	if err != nil {
		return "", err
	}
	queued, err := repository.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: selectionActivationJobKind,
		Payload: payload, Priority: 100, IdempotencyKey: fmt.Sprintf("source.selection_activate:%s:%d", workID, sequence), MaxAttempts: 5})
	if err != nil {
		return "", err
	}
	return queued.Job.ID, nil
}

// The caller owns binding and selection advisory locks. Existing same-snapshot
// work wins even if a shrinking inventory would now fit the synchronous path.
func (repository *Repository) startSelectionActivationIfNeeded(ctx context.Context, tx pgx.Tx, session identity.Session,
	authorization selectionAuthorization, policy SelectionPolicyVersion, requestID string,
) (*SelectionActivationWork, error) {
	var authority int64
	if err := tx.QueryRow(ctx, `SELECT authority_revision FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, authorization.SourceBindingID).Scan(&authority); err != nil {
		return nil, err
	}
	var existingID, existingPolicy, previous string
	var generation, revision int64
	err := tx.QueryRow(ctx, `SELECT work_id::text,policy_id::text,previous_policy_id::text,expected_selection_generation,expected_authority_revision
 FROM carlina.source_selection_activation_work WHERE source_binding_id=$1::uuid AND state IN ('queued','running')`, authorization.SourceBindingID).Scan(&existingID, &existingPolicy, &previous, &generation, &revision)
	if err == nil {
		if existingPolicy != policy.ID || previous != authorization.ActivePolicyID || generation != authorization.SelectionGeneration || revision != authority {
			return nil, ErrConflict
		}
		if entry := changelog.TakenBackIn(ctx); entry != "" {
			// Somebody takes back what is on its way back anyway. The entry is done with it.
			linked, err := tx.Exec(ctx, `UPDATE carlina.source_selection_activation_work SET takes_back=$2::uuid
 WHERE work_id=$1::uuid AND COALESCE(takes_back,$2::uuid)=$2::uuid`, existingID, entry)
			if err != nil {
				return nil, fmt.Errorf("link an entry of the log to a choice of folders: %w", err)
			}
			if linked.RowsAffected() == 0 {
				return nil, ErrConflict
			}
		}
		return scanSelectionActivation(tx.QueryRow(ctx, `SELECT `+selectionActivationColumns+` FROM carlina.source_selection_activation_work WHERE work_id=$1::uuid`, existingID))
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	var overflow bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.source_objects WHERE source_binding_id=$1::uuid
 AND state='active' AND mutation_state='active' OFFSET $2 LIMIT 1)`, authorization.SourceBindingID, selectionActivationPage).Scan(&overflow); err != nil {
		return nil, err
	}
	if !overflow {
		return nil, nil
	}
	var workID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&workID); err != nil {
		return nil, err
	}
	jobID, err := repository.enqueueSelectionActivation(ctx, tx, workID, 1)
	if err != nil {
		return nil, err
	}
	return scanSelectionActivation(tx.QueryRow(ctx, `INSERT INTO carlina.source_selection_activation_work
 (work_id,source_binding_id,policy_id,previous_policy_id,expected_selection_generation,expected_authority_revision,
 actor_user_id,actor_session_id,request_id,job_id,takes_back,adding) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7::uuid,$8::uuid,$9,$10::uuid,NULLIF($11,'')::uuid,$12)
 RETURNING `+selectionActivationColumns, workID, authorization.SourceBindingID, policy.ID, authorization.ActivePolicyID,
		authorization.SelectionGeneration, authority, session.User.ID, session.ID, requestID, jobID, changelog.TakenBackIn(ctx), authorization.Adding))
}

// Only the initial binding discovery is unlocked. Every writer then locks
// binding -> live job -> work, so a page never carries locks into the next job.
func (repository *Repository) lockSelectionActivation(ctx context.Context, tx pgx.Tx, lease jobs.Lease, payload SelectionActivationJob) (lockedSelectionActivation, error) {
	var work lockedSelectionActivation
	if err := tx.QueryRow(ctx, `SELECT source_binding_id::text FROM carlina.source_selection_activation_work WHERE work_id=$1::uuid`, payload.WorkID).Scan(&work.BindingID); err != nil {
		return work, err
	}
	if err := tx.QueryRow(ctx, `SELECT authority_revision FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, work.BindingID).Scan(&work.AuthorityRevision); err != nil {
		return work, err
	}
	job, err := repository.jobs.LockLiveLeaseTx(ctx, tx, lease)
	if err != nil {
		return work, err
	}
	if job.Queue != "source" || job.Kind != selectionActivationJobKind {
		return work, jobs.ErrLeaseLost
	}
	if job.CancelRequestedAt != nil {
		return work, jobs.ErrCancellationRequested
	}
	err = tx.QueryRow(ctx, `SELECT `+selectionActivationColumns+`,previous_policy_id::text,
 expected_selection_generation,expected_authority_revision,actor_user_id::text,actor_session_id::text,request_id,
 job_id::text,COALESCE(cursor_source_object_id::text,''),sequence,COALESCE(takes_back::text,''),adding
 FROM carlina.source_selection_activation_work WHERE work_id=$1::uuid FOR UPDATE`, payload.WorkID).Scan(
		&work.ID, &work.PolicyID, &work.State, &work.ChecksCompleted, &work.Passes, &work.CreatedAt, &work.UpdatedAt, &work.FailureCode,
		&work.PreviousPolicyID, &work.Generation, &work.AuthorityRevision, &work.ActorUserID, &work.ActorSessionID, &work.RequestID, &work.JobID, &work.Cursor, &work.Sequence, &work.TakesBack, &work.Adding)
	if err != nil {
		return work, err
	}
	if work.JobID != lease.JobID || work.Sequence != payload.Sequence || (work.State != "queued" && work.State != "running") {
		return work, ErrConflict
	}
	return work, nil
}

func selectionActivationSession(work lockedSelectionActivation) identity.Session {
	return identity.Session{ID: work.ActorSessionID, User: identity.User{ID: work.ActorUserID}}
}

func (repository *Repository) ProcessSelectionActivationBatch(ctx context.Context, lease jobs.Lease, payload SelectionActivationJob) (SelectionActivationBatch, error) {
	if !uuidPattern.MatchString(payload.WorkID) || payload.Sequence < 1 {
		return SelectionActivationBatch{}, ErrInvalidInput
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return SelectionActivationBatch{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	work, err := repository.lockSelectionActivation(ctx, tx, lease, payload)
	if err != nil {
		return SelectionActivationBatch{}, err
	}
	if repository.now().UTC().Sub(work.CreatedAt) > selectionActivationDeadline {
		return SelectionActivationBatch{}, fmt.Errorf("%w: source selection activation deadline", ErrConflict)
	}
	session := selectionActivationSession(work)
	authorization, err := repository.lockSelectionFor(ctx, tx, session, work.BindingID, work.Adding)
	if err != nil {
		return SelectionActivationBatch{}, err
	}
	var authority int64
	if err := tx.QueryRow(ctx, `SELECT authority_revision FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, work.BindingID).Scan(&authority); err != nil {
		return SelectionActivationBatch{}, err
	}
	if authority != work.AuthorityRevision || authorization.ActivePolicyID != work.PreviousPolicyID || authorization.SelectionGeneration != work.Generation {
		return SelectionActivationBatch{}, ErrConflict
	}
	policy, err := loadSelectionPolicy(ctx, tx, work.BindingID, work.PolicyID)
	if err != nil {
		return SelectionActivationBatch{}, err
	}
	compiled, err := compileStoredSelection(policy)
	if err != nil {
		return SelectionActivationBatch{}, err
	}
	var evaluation SelectionEvaluation
	next, count, err := repository.activateSelectionDecisionPage(ctx, tx, authorization, policy, compiled, &evaluation, work.Cursor)
	if err != nil {
		return SelectionActivationBatch{}, err
	}
	work.State = "running"
	work.Cursor = next
	work.ChecksCompleted += int64(count)
	if count < selectionActivationPage {
		complete, err := selectionActivationCoverage(ctx, tx, work)
		if err != nil {
			return SelectionActivationBatch{}, err
		}
		if !complete {
			work.Cursor = ""
			work.Passes++
		} else {
			evaluation, err = selectionActivationEvaluation(ctx, tx, work)
			if err != nil {
				return SelectionActivationBatch{}, err
			}
			logging := ctx
			if work.TakesBack != "" {
				logging = changelog.Quietly(ctx)
				if err := changelog.Done(ctx, tx, changelog.Entry{ID: work.TakesBack, LastStep: math.MaxInt64}); err != nil {
					return SelectionActivationBatch{}, err
				}
			}
			if _, err = repository.flipSelectionAuthority(logging, tx, session, authorization, policy, work.RequestID, evaluation); err != nil {
				return SelectionActivationBatch{}, err
			}
			document, err := json.Marshal(evaluation)
			if err != nil {
				return SelectionActivationBatch{}, err
			}
			if _, err = tx.Exec(ctx, `UPDATE carlina.source_selection_activation_work SET evaluation=$2::jsonb WHERE work_id=$1::uuid`, work.ID, document); err != nil {
				return SelectionActivationBatch{}, err
			}
			work.State = "completed"
			work.Cursor = ""
		}
	}
	if err := repository.finishSelectionActivationBatch(ctx, tx, lease, &work); err != nil {
		return SelectionActivationBatch{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return SelectionActivationBatch{}, err
	}
	return SelectionActivationBatch{State: work.State, ChecksCompleted: work.ChecksCompleted}, nil
}

func (repository *Repository) finishSelectionActivationBatch(ctx context.Context, tx pgx.Tx, lease jobs.Lease, work *lockedSelectionActivation) error {
	if _, err := repository.jobs.CompleteTx(ctx, tx, lease, jobs.Completion{Result: json.RawMessage(`{"state":"` + work.State + `"}`)}); err != nil {
		return err
	}
	jobID := work.JobID
	if work.State != "completed" {
		var err error
		jobID, err = repository.enqueueSelectionActivation(ctx, tx, work.ID, work.Sequence+1)
		if err != nil {
			return err
		}
		work.Sequence++
	}
	_, err := tx.Exec(ctx, `UPDATE carlina.source_selection_activation_work SET state=$2,job_id=$3::uuid,sequence=$4,
 cursor_source_object_id=NULLIF($5,'')::uuid,checks_completed=$6,passes=$7,updated_at=clock_timestamp(),
 completed_at=CASE WHEN $2='completed' THEN clock_timestamp() ELSE NULL END WHERE work_id=$1::uuid`,
		work.ID, work.State, jobID, work.Sequence, work.Cursor, work.ChecksCompleted, work.Passes)
	return err
}

// Match Go's component-prefix root handling; malformed or out-of-root paths
// produce NULL and cannot pass the final coverage predicate.
const selectionActivationRelativePathSQL = `CASE WHEN root='/' THEN object.path WHEN object.path=root THEN '/'
 WHEN left(object.path,length(root)+1)=root||'/' THEN substring(object.path FROM length(root)+1) ELSE NULL END`

func selectionActivationCoverage(ctx context.Context, tx pgx.Tx, work lockedSelectionActivation) (bool, error) {
	// The decisions of a new policy are not in the planner's statistics yet. It
	// expects one row and would compare every object with every decision. OFFSET 0
	// keeps this a lookup by primary key for each object.
	var complete bool
	err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM carlina.source_objects object
 CROSS JOIN (SELECT CASE WHEN kind='local_readonly' THEN COALESCE(NULLIF(local_root_path,''),'/') ELSE root_reference END root
 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid) roots
 LEFT JOIN LATERAL (SELECT decision.source_object_id, decision.normalized_path FROM carlina.source_selection_decisions decision
 WHERE decision.source_object_id=object.source_object_id AND decision.policy_id=$2::uuid OFFSET 0) candidate ON TRUE
 WHERE object.source_binding_id=$1::uuid AND object.state='active' AND object.mutation_state='active'
 AND (candidate.normalized_path IS DISTINCT FROM (`+selectionActivationRelativePathSQL+`) OR candidate.source_object_id IS NULL))`, work.BindingID, work.PolicyID).Scan(&complete)
	return complete, err
}

func selectionActivationEvaluation(ctx context.Context, tx pgx.Tx, work lockedSelectionActivation) (SelectionEvaluation, error) {
	var result SelectionEvaluation
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE candidate.action='include'),count(*) FILTER(WHERE candidate.action='exclude'),
 count(*) FILTER(WHERE candidate.action<>COALESCE(previous.action,'exclude')),
 count(*) FILTER(WHERE candidate.action='exclude' AND previous.action='include'),
 count(*) FILTER(WHERE candidate.action='include' AND COALESCE(previous.action,'exclude')='exclude'),count(*)
 FROM carlina.source_objects object JOIN carlina.source_selection_decisions candidate ON candidate.source_object_id=object.source_object_id AND candidate.policy_id=$2::uuid
 LEFT JOIN carlina.source_selection_decisions previous ON previous.source_object_id=object.source_object_id AND previous.policy_id=$3::uuid
 WHERE object.source_binding_id=$1::uuid AND object.state='active' AND object.mutation_state='active'`, work.BindingID, work.PolicyID, work.PreviousPolicyID).Scan(
		&result.Included, &result.Excluded, &result.Changed, &result.Hidden, &result.Reactivated, &result.Evaluated)
	return result, err
}

func (repository *Repository) FailSelectionActivation(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var bindingID string
	if err := tx.QueryRow(ctx, `SELECT source_binding_id::text FROM carlina.source_selection_activation_work WHERE job_id=$1::uuid`, lease.JobID).Scan(&bindingID); err != nil {
		return jobs.Job{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID); err != nil {
		return jobs.Job{}, err
	}
	job, err := repository.jobs.FailTx(ctx, tx, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateDead || job.State == jobs.StateCancelled {
		if _, err := tx.Exec(ctx, `UPDATE carlina.source_selection_activation_work
  SET state=CASE WHEN $2<>'cancelled' THEN 'failed' ELSE 'cancelled' END,
  failure_code=CASE WHEN $2<>'cancelled' THEN $3 ELSE NULL END,
  completed_at=clock_timestamp(),updated_at=clock_timestamp()
  WHERE job_id=$1::uuid AND state IN ('queued','running')`, lease.JobID, string(job.State), failure.Code); err != nil {
			return jobs.Job{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return job, nil
}

// RecoverSelectionActivations only projects terminal queue outcomes. The jobs
// repository remains the sole lease retry/reaping authority.
func (repository *Repository) RecoverSelectionActivations(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 10000 {
		return 0, ErrInvalidInput
	}
	rows, err := repository.pool.Query(ctx, `SELECT work.work_id::text,work.source_binding_id::text
 FROM carlina.source_selection_activation_work work JOIN carlina.jobs job ON job.job_id=work.job_id
 WHERE work.state IN ('queued','running') AND job.state IN ('dead','cancelled')
 ORDER BY work.created_at,work.work_id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	type candidate struct{ id, bindingID string }
	page := make([]candidate, 0, limit)
	for rows.Next() {
		var row candidate
		if err := rows.Scan(&row.id, &row.bindingID); err != nil {
			rows.Close()
			return 0, err
		}
		page = append(page, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	recovered := 0
	for _, row := range page {
		count, err := repository.recoverSelectionActivation(ctx, row.id, row.bindingID)
		if err != nil {
			return recovered, err
		}
		recovered += count
	}
	return recovered, nil
}

func (repository *Repository) recoverSelectionActivation(ctx context.Context, id, bindingID string) (int, error) {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID); err != nil {
		return 0, err
	}
	command, err := tx.Exec(ctx, `UPDATE carlina.source_selection_activation_work work
 SET state=CASE WHEN job.state='cancelled' THEN 'cancelled' ELSE 'failed' END,
 failure_code=CASE WHEN job.state='cancelled' THEN NULL ELSE COALESCE(NULLIF(job.last_error_code,''),'source.selection_activation_exhausted') END,
 completed_at=clock_timestamp(),updated_at=clock_timestamp()
 FROM carlina.jobs job WHERE work.work_id=$1::uuid AND work.job_id=job.job_id
 AND work.state IN ('queued','running') AND job.state IN ('dead','cancelled')`, id)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(command.RowsAffected()), nil
}

func (repository *Repository) cancelSelectionActivation(ctx context.Context, session identity.Session, bindingID, workID, requestID string) (SelectionState, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(workID) {
		return SelectionState{}, ErrInvalidInput
	}
	if _, err := normalizeSelectionRequestID(requestID); err != nil {
		return SelectionState{}, err
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return SelectionState{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID); err != nil {
		return SelectionState{}, err
	}
	authorization, err := repository.lockProcessingSelection(ctx, tx, session, bindingID)
	if err != nil {
		return SelectionState{}, err
	}
	var state, jobID, previous string
	var generation int64
	if err := tx.QueryRow(ctx, `SELECT state,job_id::text,previous_policy_id::text,expected_selection_generation
 FROM carlina.source_selection_activation_work WHERE work_id=$1::uuid AND source_binding_id=$2::uuid`, workID, bindingID).Scan(&state, &jobID, &previous, &generation); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SelectionState{}, ErrNotFound
		}
		return SelectionState{}, err
	}
	if state != "cancelled" && (state != "queued" && state != "running" || authorization.ActivePolicyID != previous || authorization.SelectionGeneration != generation) {
		return SelectionState{}, ErrConflict
	}
	if state != "cancelled" {
		if _, err := tx.Exec(ctx, `UPDATE carlina.jobs SET cancel_requested_at=COALESCE(cancel_requested_at,clock_timestamp()),
  state=CASE WHEN state IN ('queued','waiting') THEN 'cancelled' ELSE state END,
  finished_at=CASE WHEN state IN ('queued','waiting') THEN clock_timestamp() ELSE finished_at END,updated_at=clock_timestamp()
  WHERE job_id=$1::uuid AND queue='source' AND kind='source.selection_activate' AND state IN ('queued','waiting','running')`, jobID); err != nil {
			return SelectionState{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.source_selection_activation_work SET state='cancelled',completed_at=clock_timestamp(),updated_at=clock_timestamp()
  WHERE work_id=$1::uuid AND state IN ('queued','running')`, workID); err != nil {
			return SelectionState{}, err
		}
		if err := insertAudit(ctx, tx, session, authorization.LibraryID, "source.selection_activation_cancelled", "source_selection_activation", workID, requestID, map[string]any{"policy_unchanged": true}); err != nil {
			return SelectionState{}, err
		}
	}
	policy, err := loadSelectionPolicy(ctx, tx, bindingID, authorization.ActivePolicyID)
	if err != nil {
		return SelectionState{}, err
	}
	policies, err := listSelectionPolicies(ctx, tx, bindingID)
	if err != nil {
		return SelectionState{}, err
	}
	work, err := loadLatestSelectionActivation(ctx, tx, bindingID)
	if err != nil {
		return SelectionState{}, err
	}
	result := selectionState(authorization, policy, policies)
	result.Activation = work
	if err := tx.Commit(ctx); err != nil {
		return SelectionState{}, err
	}
	return result, nil
}
