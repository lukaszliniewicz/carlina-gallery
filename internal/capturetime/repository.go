package capturetime

import (
	"bytes"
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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

var (
	captureUUIDPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	captureRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	captureHexPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Repository owns policy mutations and the durable reprocess aggregate.
// It is intentionally independent of identity.Repository so it can fence the
// exact current browser facts in the same transaction as its own state.
type Repository struct {
	pool     *pgxpool.Pool
	jobs     *jobs.Repository
	resolver Resolver
	now      func() time.Time
}

// NewRepository creates the capture-timezone policy service. The caller must
// provide the exact jobs repository used by its worker so a heartbeat never
// shortens a lease that was claimed under a longer worker policy.
func NewRepository(pool *pgxpool.Pool, resolver Resolver, jobRepository *jobs.Repository) (*Repository, error) {
	if pool == nil || resolver == nil || jobRepository == nil || !validTZDataVersion(resolver.TZDataVersion()) {
		return nil, fmt.Errorf("capture timezone repository requires database, resolver, and jobs")
	}
	return &Repository{pool: pool, jobs: jobRepository, resolver: resolver, now: time.Now}, nil
}

// Options returns the resolver's fixed canonical zone set after the same live
// owner-session fence used by Status. It deliberately does not create policy
// state or reconcile work: this read is only the authoritative select list.
func (repository *Repository) Options(ctx context.Context, actor Actor, libraryID string) (TimezoneOptions, error) {
	return database.Retry(ctx, func() (TimezoneOptions, error) {
		return repository.optionsOnce(ctx, actor, libraryID)
	})
}

func (repository *Repository) optionsOnce(ctx context.Context, actor Actor, libraryID string) (TimezoneOptions, error) {
	libraryID, err := normalizeLibraryID(libraryID)
	if err != nil {
		return TimezoneOptions{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, false)
	if err != nil {
		return TimezoneOptions{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable, AccessMode: pgx.ReadOnly})
	if err != nil {
		return TimezoneOptions{}, fmt.Errorf("begin capture timezone options: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := authorizeOwner(ctx, transaction, actor, libraryID, repository.now().UTC()); err != nil {
		return TimezoneOptions{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return TimezoneOptions{}, fmt.Errorf("commit capture timezone options: %w", err)
	}
	version := repository.resolver.TZDataVersion()
	zones := append([]string(nil), repository.resolver.CanonicalZones()...)
	if !validTZDataVersion(version) || len(zones) == 0 {
		return TimezoneOptions{}, ErrTZDataUnavailable
	}
	for index, zone := range zones {
		if !validCanonicalZoneName(zone) || (index > 0 && zones[index-1] >= zone) {
			return TimezoneOptions{}, ErrTZDataUnavailable
		}
	}
	return TimezoneOptions{TZDataVersion: version, Timezones: zones}, nil
}

// Status reads one current owner-visible policy document. A supplied session
// hash is also fenced so a CSRF rotation cannot leave a stale browser view
// authorized for a subsequent mutation.
func (repository *Repository) Status(ctx context.Context, actor Actor, libraryID string) (Status, error) {
	return database.Retry(ctx, func() (Status, error) {
		return repository.statusOnce(ctx, actor, libraryID)
	})
}

func (repository *Repository) statusOnce(ctx context.Context, actor Actor, libraryID string) (Status, error) {
	libraryID, err := normalizeLibraryID(libraryID)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, false)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, fmt.Errorf("begin capture timezone status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := authorizeOwner(ctx, transaction, actor, libraryID, repository.now().UTC()); err != nil {
		return Status{}, err
	}
	state, err := lockPolicyState(ctx, transaction, libraryID)
	if err != nil {
		return Status{}, err
	}
	if _, err := repository.reconcileTerminalPendingRun(ctx, transaction, libraryID, state); err != nil {
		return Status{}, err
	}
	status, err := readStatus(ctx, transaction, libraryID)
	if err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit capture timezone status: %w", err)
	}
	return repository.withRebuildRequired(status), nil
}

// Update appends one policy revision under a session/CSRF/membership/CAS
// fence. Explicit unknown activates immediately; a real zone creates exactly
// one pending run and one priority-750 general-media job.
func (repository *Repository) Update(ctx context.Context, actor Actor, libraryID string, input UpdateInput) (Status, error) {
	return database.Retry(ctx, func() (Status, error) {
		return repository.updateOnce(ctx, actor, libraryID, input)
	})
}

func (repository *Repository) updateOnce(ctx context.Context, actor Actor, libraryID string, input UpdateInput) (Status, error) {
	libraryID, err := normalizeLibraryID(libraryID)
	if err != nil || input.ExpectedGeneration < 0 {
		return Status{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, true)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	var (
		zone          *string
		tzdataVersion *string
	)
	if input.Timezone != nil {
		canonical, canonicalErr := repository.resolver.CanonicalZone(*input.Timezone)
		if canonicalErr != nil {
			return Status{}, ErrInvalidInput
		}
		version := repository.resolver.TZDataVersion()
		if !validTZDataVersion(version) {
			return Status{}, ErrTZDataUnavailable
		}
		zone, tzdataVersion = &canonical, &version
	}

	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, fmt.Errorf("begin capture timezone update: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := authorizeOwner(ctx, transaction, actor, libraryID, repository.now().UTC()); err != nil {
		return Status{}, err
	}
	state, err := lockPolicyState(ctx, transaction, libraryID)
	if err != nil {
		return Status{}, err
	}
	if state.generation != input.ExpectedGeneration {
		return Status{}, ErrGeneration
	}
	if state.pendingID != "" {
		return Status{}, ErrPending
	}
	nextGeneration := state.generation + 1
	policyID, err := insertPolicyRevision(ctx, transaction, libraryID, nextGeneration, zone, tzdataVersion, state.activeID, actor)
	if err != nil {
		return Status{}, err
	}
	if zone == nil {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.capture_timezone_policy_states
			SET generation = $2, active_policy_revision_id = $3::uuid,
				pending_policy_revision_id = NULL, pending_run_id = NULL, updated_at = clock_timestamp()
			WHERE library_id = $1::uuid`, libraryID, nextGeneration, policyID); err != nil {
			return Status{}, fmt.Errorf("activate explicit unknown capture timezone: %w", err)
		}
		if err := insertAudit(ctx, transaction, actor, libraryID, "capture_timezone.policy_activated", policyID, "success",
			map[string]any{"generation": nextGeneration, "mode": "unknown"}); err != nil {
			return Status{}, err
		}
		status, readErr := readStatus(ctx, transaction, libraryID)
		if readErr != nil {
			return Status{}, readErr
		}
		if err := transaction.Commit(ctx); err != nil {
			return Status{}, fmt.Errorf("commit explicit unknown capture timezone: %w", err)
		}
		return repository.withRebuildRequired(status), nil
	}

	var runID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.capture_timezone_reprocess_runs (library_id, policy_revision_id)
		VALUES ($1::uuid, $2::uuid)
		RETURNING run_id::text`, libraryID, policyID).Scan(&runID); err != nil {
		return Status{}, fmt.Errorf("create capture timezone run: %w", err)
	}
	workset, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_timezone_reprocess_work_items (
			run_id, fact_revision_id, asset_id, library_id, source, rule_version
		)
		SELECT $1::uuid, fact.revision_id, fact.asset_id, fact.library_id, fact.source, fact.rule_version
		FROM carlina.asset_revision_date_facts AS fact
		JOIN carlina.capture_timezone_policy_revisions AS policy
		  ON policy.policy_revision_id = $3::uuid AND policy.library_id = fact.library_id
		WHERE fact.library_id = $2::uuid AND fact.status = 'unresolved_local'
		  AND (
			(policy.interpretation_scope = 'exif-only-v1'
				AND fact.source = 'exif' AND fact.rule_version = 'exif-original-v1')
			OR (policy.interpretation_scope = 'exif-filename-v2' AND (
				(fact.source = 'exif' AND fact.rule_version = 'exif-original-v1')
				OR (fact.source = 'filename' AND fact.rule_version = 'filename-date-v1')
			))
		  )`, runID, libraryID, policyID)
	if err != nil {
		return Status{}, fmt.Errorf("freeze capture timezone reprocess workset: %w", err)
	}
	eligible := workset.RowsAffected()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET eligible_count = $2, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, runID, eligible); err != nil {
		return Status{}, fmt.Errorf("record capture timezone workset size: %w", err)
	}
	payload, err := encodeReprocessPayload(reprocessPayload{RunID: runID, LibraryID: libraryID, PolicyRevisionID: policyID})
	if err != nil {
		return Status{}, err
	}
	enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: ReprocessJobKind, Payload: payload, Priority: ReprocessJobPriority,
		IdempotencyKey: reprocessJobKey(runID, 0), MaxAttempts: reprocessJobMaxAttempts,
	})
	if err != nil {
		return Status{}, fmt.Errorf("enqueue capture timezone reprocess: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET root_job_id = $2::uuid, updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, runID, enqueued.Job.ID); err != nil {
		return Status{}, fmt.Errorf("bind capture timezone root job: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_timezone_reprocess_jobs
			(job_id, run_id, library_id, policy_revision_id, batch_number)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 0)`, enqueued.Job.ID, runID, libraryID, policyID); err != nil {
		return Status{}, fmt.Errorf("bind capture timezone reprocess job: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_policy_states
		SET generation = $2, pending_policy_revision_id = $3::uuid, pending_run_id = $4::uuid,
			updated_at = clock_timestamp()
		WHERE library_id = $1::uuid`, libraryID, nextGeneration, policyID, runID); err != nil {
		return Status{}, fmt.Errorf("set pending capture timezone policy: %w", err)
	}
	if err := insertAudit(ctx, transaction, actor, libraryID, "capture_timezone.policy_created", policyID, "success",
		map[string]any{"generation": nextGeneration, "mode": "pending"}); err != nil {
		return Status{}, err
	}
	status, err := readStatus(ctx, transaction, libraryID)
	if err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit capture timezone update: %w", err)
	}
	return repository.withRebuildRequired(status), nil
}

// Cancel cooperatively cancels the sole active continuation for a pending
// policy. Queued work is terminal immediately; a live lease observes the
// durable request at its next heartbeat without any owner-membership check.
func (repository *Repository) Cancel(ctx context.Context, actor Actor, libraryID string) (Status, error) {
	return repository.controlPending(ctx, actor, libraryID, false)
}

// Retry resumes one dead aggregate using the existing immutable results and
// cursor. It never creates a new policy revision or repeats completed rows.
func (repository *Repository) Retry(ctx context.Context, actor Actor, libraryID string) (Status, error) {
	return repository.controlPending(ctx, actor, libraryID, true)
}

func (repository *Repository) controlPending(ctx context.Context, actor Actor, libraryID string, retry bool) (Status, error) {
	return database.Retry(ctx, func() (Status, error) {
		return repository.controlPendingOnce(ctx, actor, libraryID, retry)
	})
}

func (repository *Repository) controlPendingOnce(ctx context.Context, actor Actor, libraryID string, retry bool) (Status, error) {
	libraryID, err := normalizeLibraryID(libraryID)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, true)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, fmt.Errorf("begin capture timezone control: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := authorizeOwner(ctx, transaction, actor, libraryID, repository.now().UTC()); err != nil {
		return Status{}, err
	}
	state, err := lockPolicyState(ctx, transaction, libraryID)
	if err != nil {
		return Status{}, err
	}
	pendingCleared, err := repository.reconcileTerminalPendingRun(ctx, transaction, libraryID, state)
	if err != nil {
		return Status{}, err
	}
	if pendingCleared {
		status, readErr := readStatus(ctx, transaction, libraryID)
		if readErr != nil {
			return Status{}, readErr
		}
		if err := transaction.Commit(ctx); err != nil {
			return Status{}, fmt.Errorf("commit reconciled capture timezone cancellation: %w", err)
		}
		if !retry {
			return repository.withRebuildRequired(status), nil
		}
		return Status{}, ErrNoPending
	}
	if state.pendingID == "" || state.pendingRun == "" {
		return Status{}, ErrNoPending
	}
	control, err := lockControlRun(ctx, transaction, libraryID, state.pendingRun, state.pendingID)
	if err != nil {
		return Status{}, err
	}
	if retry {
		if control.state != "dead" {
			return Status{}, ErrNoPending
		}
		if err := RequireTZDataVersion(repository.resolver, control.tzdataVersion); err != nil {
			return Status{}, err
		}
		payload, encodeErr := encodeReprocessPayload(reprocessPayload{RunID: state.pendingRun, LibraryID: libraryID, PolicyRevisionID: state.pendingID})
		if encodeErr != nil {
			return Status{}, encodeErr
		}
		batch, batchErr := nextControlBatch(ctx, transaction, state.pendingRun)
		if batchErr != nil {
			return Status{}, batchErr
		}
		enqueued, enqueueErr := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: "media", Kind: ReprocessJobKind, Payload: payload, Priority: ReprocessJobPriority,
			IdempotencyKey: reprocessJobKey(state.pendingRun, batch), MaxAttempts: reprocessJobMaxAttempts,
		})
		if enqueueErr != nil {
			return Status{}, fmt.Errorf("enqueue capture timezone retry: %w", enqueueErr)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.capture_timezone_reprocess_jobs
				(job_id, run_id, library_id, policy_revision_id, batch_number)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5)`,
			enqueued.Job.ID, state.pendingRun, libraryID, state.pendingID, batch); err != nil {
			return Status{}, fmt.Errorf("bind capture timezone retry: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.capture_timezone_reprocess_runs
			SET state = 'queued', completed_at = NULL, root_job_id = $2::uuid, updated_at = clock_timestamp()
			WHERE run_id = $1::uuid`, state.pendingRun, enqueued.Job.ID); err != nil {
			return Status{}, fmt.Errorf("resume capture timezone run: %w", err)
		}
		if err := insertAudit(ctx, transaction, actor, libraryID, "capture_timezone.policy_retried", state.pendingID,
			"success", map[string]any{"generation": state.generation}); err != nil {
			return Status{}, err
		}
	} else if control.state == "dead" {
		if err := cancelPendingRun(ctx, transaction, libraryID, state.pendingID, state.pendingRun); err != nil {
			return Status{}, err
		}
		if err := insertAudit(ctx, transaction, actor, libraryID, "capture_timezone.policy_cancelled", state.pendingID,
			"success", map[string]any{"generation": state.generation}); err != nil {
			return Status{}, err
		}
	} else {
		jobID, jobErr := activeRunJob(ctx, transaction, state.pendingRun)
		if jobErr != nil {
			return Status{}, jobErr
		}
		cancelled, cancelErr := repository.jobs.RequestCancellationTx(ctx, transaction, jobID)
		if cancelErr != nil {
			return Status{}, fmt.Errorf("request capture timezone cancellation: %w", cancelErr)
		}
		if cancelled.State != jobs.StateRunning {
			if err := cancelPendingRun(ctx, transaction, libraryID, state.pendingID, state.pendingRun); err != nil {
				return Status{}, err
			}
		}
		eventType := "capture_timezone.policy_cancel_requested"
		if cancelled.State != jobs.StateRunning {
			eventType = "capture_timezone.policy_cancelled"
		}
		if err := insertAudit(ctx, transaction, actor, libraryID, eventType, state.pendingID,
			"success", map[string]any{"generation": state.generation}); err != nil {
			return Status{}, err
		}
	}
	status, err := readStatus(ctx, transaction, libraryID)
	if err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit capture timezone control: %w", err)
	}
	return repository.withRebuildRequired(status), nil
}

// withRebuildRequired keeps reads available after an OS tzdata upgrade. The
// safe remediation is a new policy revision/reprocess; no browser or worker
// ever guesses with the newer rules against an older immutable revision.
func (repository *Repository) withRebuildRequired(status Status) Status {
	for _, policy := range []*Policy{status.Active, status.Pending} {
		if policy != nil && (policy.interpretationScope != InterpretationScopeEXIFFilenameV2 ||
			(policy.Timezone != nil && policy.TZDataVersion != repository.resolver.TZDataVersion())) {
			policy.RebuildRequired = true
		}
	}
	return status
}

// reconcileTerminalPendingRun closes the gap where the generic durable-job
// reaper terminalizes an expired media lease outside this aggregate. Callers
// already hold policy state; this acquires run then bound job, preserving the
// policy-state -> run -> job order used by the worker paths. It is deliberately
// invoked only from owner-visible Status/Cancel/Retry control transactions.
// A dead job leaves the pending revision retryable; a cancelled job clears it.
func (repository *Repository) reconcileTerminalPendingRun(ctx context.Context, transaction pgx.Tx, libraryID string, state policyStateRow) (bool, error) {
	if state.pendingID == "" || state.pendingRun == "" {
		return false, nil
	}
	run, err := lockRun(ctx, transaction, reprocessPayload{
		RunID: state.pendingRun, LibraryID: libraryID, PolicyRevisionID: state.pendingID,
	})
	if err != nil {
		return false, err
	}
	if run.state != "queued" && run.state != "running" {
		return false, nil
	}
	var jobState string
	err = transaction.QueryRow(ctx, `
		SELECT job.state
		FROM carlina.capture_timezone_reprocess_jobs AS binding
		JOIN carlina.jobs AS job ON job.job_id = binding.job_id
		WHERE binding.run_id = $1::uuid
		ORDER BY binding.batch_number DESC
		LIMIT 1
		FOR UPDATE OF job`, state.pendingRun).Scan(&jobState)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock terminal capture timezone job: %w", err)
	}
	switch jobs.State(jobState) {
	case jobs.StateDead:
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.capture_timezone_reprocess_runs
			SET state = 'dead', completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND state IN ('queued', 'running')`, state.pendingRun); err != nil {
			return false, fmt.Errorf("reconcile dead capture timezone run: %w", err)
		}
		if err := insertAudit(ctx, transaction, run.actor, libraryID, "capture_timezone.policy_failed", state.pendingID,
			"failure", map[string]any{"generation": run.generation, "reason": "capture_timezone.job_reaped"}); err != nil {
			return false, err
		}
	case jobs.StateCancelled:
		if err := cancelPendingRun(ctx, transaction, libraryID, state.pendingID, state.pendingRun); err != nil {
			return false, err
		}
		if err := insertAudit(ctx, transaction, run.actor, libraryID, "capture_timezone.policy_cancelled", state.pendingID,
			"success", map[string]any{"generation": run.generation}); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

func cancelPendingRun(ctx context.Context, transaction pgx.Tx, libraryID, policyID, runID string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET state = 'cancelled', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, runID); err != nil {
		return fmt.Errorf("cancel capture timezone run: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_policy_states
		SET pending_policy_revision_id = NULL, pending_run_id = NULL, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND pending_policy_revision_id = $2::uuid AND pending_run_id = $3::uuid`,
		libraryID, policyID, runID); err != nil {
		return fmt.Errorf("clear cancelled capture timezone policy: %w", err)
	}
	return nil
}

type controlRun struct {
	state         string
	tzdataVersion string
}

func lockControlRun(ctx context.Context, transaction pgx.Tx, libraryID, runID, policyID string) (controlRun, error) {
	var run controlRun
	var tzdata sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT run.state, policy.tzdata_version
		FROM carlina.capture_timezone_reprocess_runs AS run
		JOIN carlina.capture_timezone_policy_revisions AS policy
		  ON policy.policy_revision_id = run.policy_revision_id AND policy.library_id = run.library_id
		WHERE run.run_id = $1::uuid AND run.library_id = $2::uuid AND run.policy_revision_id = $3::uuid
		FOR UPDATE OF run, policy`, runID, libraryID, policyID).Scan(&run.state, &tzdata)
	if errors.Is(err, pgx.ErrNoRows) {
		return controlRun{}, ErrNoPending
	}
	if err != nil {
		return controlRun{}, fmt.Errorf("lock capture timezone control run: %w", err)
	}
	run.tzdataVersion = nullableString(tzdata)
	return run, nil
}

func activeRunJob(ctx context.Context, transaction pgx.Tx, runID string) (string, error) {
	var jobID string
	err := transaction.QueryRow(ctx, `
		SELECT binding.job_id::text
		FROM carlina.capture_timezone_reprocess_jobs AS binding
		JOIN carlina.jobs AS job ON job.job_id = binding.job_id
		WHERE binding.run_id = $1::uuid AND job.state IN ('queued', 'waiting', 'running')
		ORDER BY binding.batch_number DESC
		LIMIT 1
		FOR UPDATE OF job`, runID).Scan(&jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoPending
	}
	if err != nil {
		return "", fmt.Errorf("lock active capture timezone job: %w", err)
	}
	return jobID, nil
}

func nextControlBatch(ctx context.Context, transaction pgx.Tx, runID string) (int64, error) {
	var batch int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(batch_number), 0) + 1
		FROM carlina.capture_timezone_reprocess_jobs
		WHERE run_id = $1::uuid`, runID).Scan(&batch); err != nil {
		return 0, fmt.Errorf("allocate capture timezone retry batch: %w", err)
	}
	return batch, nil
}

func normalizeLibraryID(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !captureUUIDPattern.MatchString(value) {
		return "", ErrInvalidInput
	}
	return value, nil
}

func normalizeActor(actor Actor, requireRequestID bool) (Actor, error) {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = strings.TrimSpace(actor.RequestID)
	if !captureUUIDPattern.MatchString(actor.UserID) || !captureUUIDPattern.MatchString(actor.SessionID) ||
		!captureHexPattern.MatchString(actor.CSRFHash) || (requireRequestID && !captureRequestIDPattern.MatchString(actor.RequestID)) {
		return Actor{}, ErrInvalidInput
	}
	if !requireRequestID {
		actor.RequestID = ""
	}
	return actor, nil
}

func authorizeOwner(ctx context.Context, transaction pgx.Tx, actor Actor, libraryID string, now time.Time) error {
	var allowed bool
	err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.sessions AS session
			JOIN carlina.users AS gallery_user ON gallery_user.user_id = session.user_id
			JOIN carlina.library_memberships AS membership
			  ON membership.user_id = session.user_id AND membership.library_id = $4::uuid
			WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid AND session.csrf_hash = $3
			  AND session.revoked_at IS NULL AND session.auth_revision = gallery_user.auth_revision
			  AND session.idle_expires_at > $5 AND session.absolute_expires_at > $5
			  AND gallery_user.state = 'active' AND membership.state = 'active' AND membership.role = 'owner'
		)`, actor.SessionID, actor.UserID, actor.CSRFHash, libraryID, now).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("authorize capture timezone owner: %w", err)
	}
	if !allowed {
		return ErrAccessDenied
	}
	return nil
}

func lockPolicyState(ctx context.Context, transaction pgx.Tx, libraryID string) (policyStateRow, error) {
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_timezone_policy_states (library_id, generation)
		VALUES ($1::uuid, 0)
		ON CONFLICT (library_id) DO NOTHING`, libraryID); err != nil {
		return policyStateRow{}, fmt.Errorf("ensure capture timezone policy state: %w", err)
	}
	var state policyStateRow
	var activeID, pendingID, pendingRun sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT generation, active_policy_revision_id::text, pending_policy_revision_id::text, pending_run_id::text
		FROM carlina.capture_timezone_policy_states
		WHERE library_id = $1::uuid
		FOR UPDATE`, libraryID).Scan(&state.generation, &activeID, &pendingID, &pendingRun)
	if err != nil {
		return policyStateRow{}, fmt.Errorf("lock capture timezone policy state: %w", err)
	}
	state.activeID = nullableString(activeID)
	state.pendingID = nullableString(pendingID)
	state.pendingRun = nullableString(pendingRun)
	return state, nil
}

func insertPolicyRevision(ctx context.Context, transaction pgx.Tx, libraryID string, generation int64, zone, tzdataVersion *string,
	supersedes string, actor Actor,
) (string, error) {
	var prior any
	if supersedes != "" {
		prior = supersedes
	}
	var policyID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.capture_timezone_policy_revisions (
			library_id, generation, canonical_zone, tzdata_version, resolver_version, interpretation_scope,
			supersedes_revision_id, created_by_user_id, created_by_session_id, request_id
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::uuid, $8::uuid, $9::uuid, $10)
		RETURNING policy_revision_id::text`, libraryID, generation, zone, tzdataVersion, ResolverVersion, InterpretationScopeEXIFFilenameV2, prior,
		actor.UserID, actor.SessionID, actor.RequestID).Scan(&policyID)
	if err != nil {
		return "", fmt.Errorf("append capture timezone policy revision: %w", err)
	}
	return policyID, nil
}

func readStatus(ctx context.Context, transaction pgx.Tx, libraryID string) (Status, error) {
	var (
		status                                                                          Status
		activeGeneration, pendingGeneration                                             sql.NullInt64
		activeZone, activeTZData, activeScope, pendingZone, pendingTZData, pendingScope sql.NullString
		runState                                                                        sql.NullString
		eligible, completed, resolved, ambiguous, nonexistent                           sql.NullInt64
	)
	err := transaction.QueryRow(ctx, `
		SELECT state.generation,
			active.generation, active.canonical_zone, active.tzdata_version, active.interpretation_scope,
			pending.generation, pending.canonical_zone, pending.tzdata_version, pending.interpretation_scope,
			run.state, run.eligible_count, run.completed_count, run.resolved_count,
			run.ambiguous_count, run.nonexistent_count
		FROM carlina.capture_timezone_policy_states AS state
		LEFT JOIN carlina.capture_timezone_policy_revisions AS active
		  ON active.policy_revision_id = state.active_policy_revision_id
		LEFT JOIN carlina.capture_timezone_policy_revisions AS pending
		  ON pending.policy_revision_id = state.pending_policy_revision_id
		LEFT JOIN carlina.capture_timezone_reprocess_runs AS run
		  ON run.run_id = state.pending_run_id
		WHERE state.library_id = $1::uuid`, libraryID).Scan(
		&status.Generation, &activeGeneration, &activeZone, &activeTZData, &activeScope,
		&pendingGeneration, &pendingZone, &pendingTZData, &pendingScope, &runState,
		&eligible, &completed, &resolved, &ambiguous, &nonexistent,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, nil
	}
	if err != nil {
		return Status{}, fmt.Errorf("read capture timezone status: %w", err)
	}
	if activeGeneration.Valid {
		status.Active = &Policy{Generation: activeGeneration.Int64, Timezone: nullableStringPointer(activeZone), TZDataVersion: nullableString(activeTZData), interpretationScope: nullableString(activeScope)}
	}
	if pendingGeneration.Valid {
		status.Pending = &Policy{Generation: pendingGeneration.Int64, Timezone: nullableStringPointer(pendingZone), TZDataVersion: nullableString(pendingTZData), interpretationScope: nullableString(pendingScope)}
		status.Progress = &Progress{Status: nullableString(runState), Eligible: nullableInt64(eligible), Completed: nullableInt64(completed),
			Resolved: nullableInt64(resolved), Ambiguous: nullableInt64(ambiguous), Nonexistent: nullableInt64(nonexistent)}
	}
	return status, nil
}

func insertAudit(ctx context.Context, transaction pgx.Tx, actor Actor, libraryID, eventType, subjectID, outcome string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil || len(document) > 4096 {
		return ErrInvalidInput
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id,
			outcome, request_id, details
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'capture_timezone_policy', $5,
			$6, $7, $8::jsonb)`, actor.UserID, actor.SessionID, libraryID, eventType, subjectID,
		outcome, actor.RequestID, document); err != nil {
		return fmt.Errorf("append capture timezone audit: %w", err)
	}
	return nil
}

func encodeReprocessPayload(payload reprocessPayload) (json.RawMessage, error) {
	if !captureUUIDPattern.MatchString(payload.RunID) || !captureUUIDPattern.MatchString(payload.LibraryID) ||
		!captureUUIDPattern.MatchString(payload.PolicyRevisionID) {
		return nil, ErrInvalidInput
	}
	document, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode capture timezone reprocess payload: %w", err)
	}
	return document, nil
}

func decodeReprocessPayload(document json.RawMessage) (reprocessPayload, error) {
	fields, ok := decodeExactObject(document)
	if !ok || len(fields) != 3 {
		return reprocessPayload{}, ErrInvalidInput
	}
	var payload reprocessPayload
	var valid bool
	if payload.RunID, valid = decodeExactString(fields["run_id"]); !valid {
		return reprocessPayload{}, ErrInvalidInput
	}
	if payload.LibraryID, valid = decodeExactString(fields["library_id"]); !valid {
		return reprocessPayload{}, ErrInvalidInput
	}
	if payload.PolicyRevisionID, valid = decodeExactString(fields["policy_revision_id"]); !valid {
		return reprocessPayload{}, ErrInvalidInput
	}
	if _, err := encodeReprocessPayload(payload); err != nil {
		return reprocessPayload{}, ErrInvalidInput
	}
	return payload, nil
}

func decodeExactObject(raw []byte) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		name, isName := token.(string)
		if err != nil || !isName {
			return nil, false
		}
		if _, exists := fields[name]; exists {
			return nil, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = bytes.TrimSpace(value)
	}
	last, err := decoder.Token()
	if err != nil || last != json.Delim('}') {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return fields, true
}

func decodeExactString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	encoded, err := json.Marshal(value)
	return value, err == nil && bytes.Equal(encoded, raw)
}

func reprocessJobKey(runID string, batch int64) string {
	sum := sha256.Sum256([]byte(runID))
	return "capture-timezone:" + hex.EncodeToString(sum[:16]) + ":" + fmt.Sprintf("%d", batch)
}

func nullableString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}

func nullableStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	result := value.String
	return &result
}

func nullableInt64(value sql.NullInt64) int64 {
	if value.Valid {
		return value.Int64
	}
	return 0
}
