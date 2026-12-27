package capturetime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// ProcessCaptureTimezoneReprocess processes at most 250 immutable original
// facts. It locks policy state, then aggregate run, then the durable job, and
// finally reads/inserts fact results, preserving the frozen lock ordering.
func (repository *Repository) ProcessCaptureTimezoneReprocess(ctx context.Context, job jobs.Job) (jobs.State, error) {
	if job.Kind != ReprocessJobKind {
		return "", ErrInvalidInput
	}
	payload, err := decodeReprocessPayload(job.Payload)
	if err != nil {
		return "", err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin capture timezone reprocess: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	state, found, err := lockPendingState(ctx, transaction, payload.LibraryID)
	if err != nil {
		return "", err
	}
	if !found || state.pendingID != payload.PolicyRevisionID || state.pendingRun != payload.RunID {
		completed, completeErr := repository.jobs.CompleteTx(ctx, transaction, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"superseded"}`)})
		if completeErr != nil {
			return "", fmt.Errorf("complete superseded capture timezone job: %w", completeErr)
		}
		if err := transaction.Commit(ctx); err != nil {
			return "", fmt.Errorf("commit superseded capture timezone job: %w", err)
		}
		return completed.State, nil
	}

	run, err := lockRun(ctx, transaction, payload)
	if err != nil {
		return "", err
	}
	if err := verifyReprocessJobBinding(ctx, transaction, job.ID, payload); err != nil {
		return "", err
	}
	if run.state != "queued" && run.state != "running" {
		completed, completeErr := repository.jobs.CompleteTx(ctx, transaction, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"terminal"}`)})
		if completeErr != nil {
			return "", fmt.Errorf("complete terminal capture timezone job: %w", completeErr)
		}
		if err := transaction.Commit(ctx); err != nil {
			return "", fmt.Errorf("commit terminal capture timezone job: %w", err)
		}
		return completed.State, nil
	}

	heartbeat, err := repository.jobs.HeartbeatTx(ctx, transaction, job.CurrentLease(), json.RawMessage(`{"phase":"capture_timezone"}`))
	if err != nil {
		return "", fmt.Errorf("heartbeat capture timezone job: %w", err)
	}
	if heartbeat.CancelRequestedAt != nil {
		return repository.cancelReprocess(ctx, transaction, job, payload, run)
	}
	if err := RequireTZDataVersion(repository.resolver, run.tzdataVersion); err != nil {
		return repository.deadReprocess(ctx, transaction, job, payload, run, "capture_timezone.tzdata_drift")
	}
	if run.zone == "" {
		return repository.deadReprocess(ctx, transaction, job, payload, run, "capture_timezone.policy_invalid")
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET state = 'running', started_at = COALESCE(started_at, clock_timestamp()), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, payload.RunID); err != nil {
		return "", fmt.Errorf("start capture timezone reprocess run: %w", err)
	}

	facts, err := nextFacts(ctx, transaction, payload.RunID, run.cursorRevision, run.cursorSource, run.cursorRule)
	if err != nil {
		return "", err
	}
	lastCursorRevision, lastCursorSource, lastCursorRule := run.cursorRevision, run.cursorSource, run.cursorRule
	batchCounts := resultCounts{}
	for _, fact := range facts {
		resolution, resolveErr := resolveFact(repository.resolver, run.zone, fact.local)
		if resolveErr != nil {
			return repository.deadReprocess(ctx, transaction, job, payload, run, "capture_timezone.resolve_failed")
		}
		status, instant, offset := storedResolution(resolution)
		var insertedStatus string
		err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.capture_timezone_policy_results (
				policy_revision_id, fact_revision_id, asset_id, library_id, source, rule_version, status,
				captured_local, resolved_at, offset_seconds
			) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (policy_revision_id, fact_revision_id, source, rule_version) DO NOTHING
			RETURNING status`,
			payload.PolicyRevisionID, fact.revisionID, fact.assetID, fact.libraryID, fact.source, fact.rule, status,
			fact.local, instant, offset).Scan(&insertedStatus)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("insert capture timezone result: %w", err)
		}
		if err == nil {
			batchCounts.addStatus(insertedStatus)
		}
		lastCursorRevision, lastCursorSource, lastCursorRule = fact.revisionID, fact.source, fact.rule
	}
	counts := run.counts.plus(batchCounts)
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET cursor_revision_id = NULLIF($2, '')::uuid,
			cursor_source = NULLIF($3, ''), cursor_rule_version = NULLIF($4, ''),
			completed_count = $5, resolved_count = $6, ambiguous_count = $7, nonexistent_count = $8,
			updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, payload.RunID, lastCursorRevision, lastCursorSource, lastCursorRule,
		counts.completed, counts.resolved, counts.ambiguous, counts.nonexistent); err != nil {
		return "", fmt.Errorf("advance capture timezone reprocess cursor: %w", err)
	}

	if len(facts) == maximumReprocessBatch {
		if err := repository.enqueueContinuation(ctx, transaction, payload); err != nil {
			return "", err
		}
		completed, completeErr := repository.jobs.CompleteTx(ctx, transaction, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"continued"}`)})
		if completeErr != nil {
			return "", fmt.Errorf("complete capture timezone continuation job: %w", completeErr)
		}
		if err := transaction.Commit(ctx); err != nil {
			return "", fmt.Errorf("commit capture timezone continuation: %w", err)
		}
		return completed.State, nil
	}
	// The batch counters above are exact and transactionally coupled to the
	// INSERT ... RETURNING rows. Perform the one full frozen-workset proof only
	// at activation, never once per continuation batch.
	exactCounts, err := resultCount(ctx, transaction, payload.RunID, payload.PolicyRevisionID)
	if err != nil {
		return "", err
	}
	if !exactCounts.equal(counts) || exactCounts.completed != run.eligible {
		return repository.deadReprocess(ctx, transaction, job, payload, run, "capture_timezone.result_count_mismatch")
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET state = 'completed', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, payload.RunID); err != nil {
		return "", fmt.Errorf("complete capture timezone run: %w", err)
	}
	activated, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_policy_states
		SET active_policy_revision_id = $2::uuid, pending_policy_revision_id = NULL, pending_run_id = NULL,
			updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND pending_policy_revision_id = $2::uuid AND pending_run_id = $3::uuid`,
		payload.LibraryID, payload.PolicyRevisionID, payload.RunID)
	if err != nil {
		return "", fmt.Errorf("activate capture timezone policy: %w", err)
	}
	if activated.RowsAffected() != 1 {
		return "", fmt.Errorf("capture timezone policy pending state changed")
	}
	if err := insertAudit(ctx, transaction, run.actor, payload.LibraryID, "capture_timezone.policy_activated", payload.PolicyRevisionID,
		"success", map[string]any{"generation": run.generation, "mode": "reprocessed"}); err != nil {
		return "", err
	}
	completed, err := repository.jobs.CompleteTx(ctx, transaction, job.CurrentLease(), jobs.Completion{Result: json.RawMessage(`{"status":"completed"}`)})
	if err != nil {
		return "", fmt.Errorf("complete capture timezone job: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit capture timezone completion: %w", err)
	}
	return completed.State, nil
}

// FailCaptureTimezoneReprocess records a generic media-lane failure under the
// same policy-state -> run -> job lock order as ordinary processing. If the
// durable retry budget is exhausted, the aggregate becomes dead in the very
// same transaction, leaving Retry and Cancel recoverable rather than orphaned.
func (repository *Repository) FailCaptureTimezoneReprocess(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	if job.Kind != ReprocessJobKind {
		return jobs.Job{}, ErrInvalidInput
	}
	payload, err := decodeReprocessPayload(job.Payload)
	if err != nil {
		return jobs.Job{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin capture timezone failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	state, found, err := lockPendingState(ctx, transaction, payload.LibraryID)
	if err != nil {
		return jobs.Job{}, err
	}
	if !found || state.pendingID != payload.PolicyRevisionID || state.pendingRun != payload.RunID {
		failed, failErr := repository.jobs.FailTx(ctx, transaction, job.CurrentLease(), failure)
		if failErr != nil {
			return jobs.Job{}, fmt.Errorf("fail superseded capture timezone job: %w", failErr)
		}
		if err := transaction.Commit(ctx); err != nil {
			return jobs.Job{}, fmt.Errorf("commit superseded capture timezone failure: %w", err)
		}
		return failed, nil
	}
	run, err := lockRun(ctx, transaction, payload)
	if err != nil {
		return jobs.Job{}, err
	}
	if err := verifyReprocessJobBinding(ctx, transaction, job.ID, payload); err != nil {
		return jobs.Job{}, err
	}
	failed, err := repository.jobs.FailTx(ctx, transaction, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("fail capture timezone job: %w", err)
	}
	if failed.State == jobs.StateCancelled && (run.state == "queued" || run.state == "running") {
		if err := cancelPendingRun(ctx, transaction, payload.LibraryID, payload.PolicyRevisionID, payload.RunID); err != nil {
			return jobs.Job{}, err
		}
		if err := insertAudit(ctx, transaction, run.actor, payload.LibraryID, "capture_timezone.policy_cancelled", payload.PolicyRevisionID,
			"success", map[string]any{"generation": run.generation}); err != nil {
			return jobs.Job{}, err
		}
	} else if failed.State == jobs.StateDead && (run.state == "queued" || run.state == "running") {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.capture_timezone_reprocess_runs
			SET state = 'dead', completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE run_id = $1::uuid AND state IN ('queued', 'running')`, payload.RunID); err != nil {
			return jobs.Job{}, fmt.Errorf("mark exhausted capture timezone run dead: %w", err)
		}
		if err := insertAudit(ctx, transaction, run.actor, payload.LibraryID, "capture_timezone.policy_failed", payload.PolicyRevisionID,
			"failure", map[string]any{"generation": run.generation, "reason": "capture_timezone.job_exhausted"}); err != nil {
			return jobs.Job{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit capture timezone failure: %w", err)
	}
	return failed, nil
}

// PublishActiveCaptureFact derives each eligible post-publication unresolved
// fact for the current active policy and, when present, its frozen pending
// successor. Locking mutable state prevents a policy replacement from
// exposing a mixed projection while keeping the pending workset frozen.
func (repository *Repository) PublishActiveCaptureFact(ctx context.Context, transaction pgx.Tx, input ActiveFactInput) (bool, error) {
	if !captureUUIDPattern.MatchString(strings.ToLower(input.RevisionID)) || !captureUUIDPattern.MatchString(strings.ToLower(input.AssetID)) {
		return false, ErrInvalidInput
	}
	libraryID, err := normalizeLibraryID(input.LibraryID)
	if err != nil {
		return false, ErrInvalidInput
	}
	type policyRow struct {
		id, zone, tzdata, scope sql.NullString
	}
	var active, pending policyRow
	err = transaction.QueryRow(ctx, `
		SELECT active.policy_revision_id::text, active.canonical_zone, active.tzdata_version, active.interpretation_scope,
			pending.policy_revision_id::text, pending.canonical_zone, pending.tzdata_version, pending.interpretation_scope
		FROM carlina.capture_timezone_policy_states AS state
		LEFT JOIN carlina.capture_timezone_policy_revisions AS active
		  ON active.policy_revision_id = state.active_policy_revision_id AND active.library_id = state.library_id
		LEFT JOIN carlina.capture_timezone_policy_revisions AS pending
		  ON pending.policy_revision_id = state.pending_policy_revision_id AND pending.library_id = state.library_id
		WHERE state.library_id = $1::uuid
		FOR UPDATE OF state`, libraryID).Scan(
		&active.id, &active.zone, &active.tzdata, &active.scope,
		&pending.id, &pending.zone, &pending.tzdata, &pending.scope,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock active capture timezone policy: %w", err)
	}
	changed := false
	for _, policy := range []policyRow{active, pending} {
		if !policy.id.Valid || !policy.zone.Valid || !policy.tzdata.Valid || !policy.scope.Valid {
			continue
		}
		if err := RequireTZDataVersion(repository.resolver, policy.tzdata.String); err != nil {
			// A pre-existing active/pending revision can be fenced by a normal
			// tzdata upgrade. Inspection must still publish its immutable fact;
			// the status rebuild flag directs the owner to create a fresh policy.
			if isUnavailablePolicyDerivation(err) {
				continue
			}
			return false, err
		}
		facts, queryErr := activeUnresolvedFacts(ctx, transaction, input, libraryID, policy.scope.String)
		if queryErr != nil {
			return false, queryErr
		}
		for _, fact := range facts {
			resolution, resolveErr := resolveFact(repository.resolver, policy.zone.String, fact.local)
			if resolveErr != nil {
				if isUnavailablePolicyDerivation(resolveErr) {
					break
				}
				return false, resolveErr
			}
			status, instant, offset := storedResolution(resolution)
			command, insertErr := transaction.Exec(ctx, `
				INSERT INTO carlina.capture_timezone_policy_results (
					policy_revision_id, fact_revision_id, asset_id, library_id, source, rule_version, status,
					captured_local, resolved_at, offset_seconds
				) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (policy_revision_id, fact_revision_id, source, rule_version) DO NOTHING`,
				policy.id.String, fact.revisionID, fact.assetID, fact.libraryID, fact.source, fact.rule,
				status, fact.local, instant, offset)
			if insertErr != nil {
				return false, fmt.Errorf("append active capture timezone result: %w", insertErr)
			}
			changed = changed || command.RowsAffected() > 0
		}
	}
	return changed, nil
}

// activeUnresolvedFacts reads only already-persisted immutable facts. The
// caller holds the policy-state lock, and the policy scope determines the
// closed candidate set; this never reopens a pending v1 workset or reads any
// worker/source metadata.
func activeUnresolvedFacts(ctx context.Context, transaction pgx.Tx, input ActiveFactInput, libraryID, scope string) ([]resultFact, error) {
	if scope != InterpretationScopeEXIFOnlyV1 && scope != InterpretationScopeEXIFFilenameV2 {
		return nil, fmt.Errorf("read active capture timezone facts: unknown interpretation scope")
	}
	rows, err := transaction.Query(ctx, `
		SELECT fact.revision_id::text, fact.asset_id::text, fact.library_id::text,
			fact.source, fact.rule_version, fact.captured_local
		FROM carlina.asset_revision_date_facts AS fact
		WHERE fact.revision_id = $1::uuid AND fact.asset_id = $2::uuid AND fact.library_id = $3::uuid
		  AND fact.status = 'unresolved_local'
		  AND (
			($4 = 'exif-only-v1' AND fact.source = 'exif' AND fact.rule_version = 'exif-original-v1')
			OR ($4 = 'exif-filename-v2' AND (
				(fact.source = 'exif' AND fact.rule_version = 'exif-original-v1')
				OR (fact.source = 'filename' AND fact.rule_version = 'filename-date-v1')
			))
		  )
		ORDER BY fact.source, fact.rule_version
		FOR KEY SHARE`, strings.ToLower(input.RevisionID), strings.ToLower(input.AssetID), libraryID, scope)
	if err != nil {
		return nil, fmt.Errorf("read active capture timezone facts: %w", err)
	}
	defer rows.Close()
	facts := make([]resultFact, 0, 2)
	for rows.Next() {
		var fact resultFact
		if err := rows.Scan(&fact.revisionID, &fact.assetID, &fact.libraryID, &fact.source, &fact.rule, &fact.local); err != nil {
			return nil, fmt.Errorf("scan active capture timezone fact: %w", err)
		}
		facts = append(facts, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active capture timezone facts: %w", err)
	}
	return facts, nil
}

func isUnavailablePolicyDerivation(err error) bool {
	return errors.Is(err, ErrTZDataDrift) || errors.Is(err, ErrTZDataUnavailable)
}

// verifyReprocessJobBinding fences a syntactically-valid media payload to the
// immutable job binding created with its aggregate. A manually enqueued job
// cannot attach itself to a pending policy merely by copying identifiers.
func verifyReprocessJobBinding(ctx context.Context, transaction pgx.Tx, jobID string, payload reprocessPayload) error {
	var found bool
	err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.capture_timezone_reprocess_jobs
			WHERE job_id = $1::uuid AND run_id = $2::uuid AND library_id = $3::uuid
			  AND policy_revision_id = $4::uuid
		)`, jobID, payload.RunID, payload.LibraryID, payload.PolicyRevisionID).Scan(&found)
	if err != nil {
		return fmt.Errorf("verify capture timezone reprocess job binding: %w", err)
	}
	if !found {
		return ErrInvalidInput
	}
	return nil
}

type lockedRun struct {
	state          string
	cursorRevision string
	cursorSource   string
	cursorRule     string
	eligible       int64
	counts         resultCounts
	zone           string
	tzdataVersion  string
	generation     int64
	actor          Actor
}

func lockPendingState(ctx context.Context, transaction pgx.Tx, libraryID string) (policyStateRow, bool, error) {
	var state policyStateRow
	var activeID, pendingID, pendingRun sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT generation, active_policy_revision_id::text, pending_policy_revision_id::text, pending_run_id::text
		FROM carlina.capture_timezone_policy_states
		WHERE library_id = $1::uuid
		FOR UPDATE`, libraryID).Scan(&state.generation, &activeID, &pendingID, &pendingRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return policyStateRow{}, false, nil
	}
	if err != nil {
		return policyStateRow{}, false, fmt.Errorf("lock capture timezone pending state: %w", err)
	}
	state.activeID, state.pendingID, state.pendingRun = nullableString(activeID), nullableString(pendingID), nullableString(pendingRun)
	return state, true, nil
}

func lockRun(ctx context.Context, transaction pgx.Tx, payload reprocessPayload) (lockedRun, error) {
	var run lockedRun
	var cursor, cursorSource, cursorRule, zone, tzdata sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT run.state, run.cursor_revision_id::text, run.cursor_source, run.cursor_rule_version, run.eligible_count,
			run.completed_count, run.resolved_count, run.ambiguous_count, run.nonexistent_count,
			policy.canonical_zone, policy.tzdata_version, policy.generation,
			policy.created_by_user_id::text, policy.created_by_session_id::text, policy.request_id
		FROM carlina.capture_timezone_reprocess_runs AS run
		JOIN carlina.capture_timezone_policy_revisions AS policy
		  ON policy.policy_revision_id = run.policy_revision_id AND policy.library_id = run.library_id
		WHERE run.run_id = $1::uuid AND run.library_id = $2::uuid AND run.policy_revision_id = $3::uuid
		FOR UPDATE OF run, policy`, payload.RunID, payload.LibraryID, payload.PolicyRevisionID).Scan(
		&run.state, &cursor, &cursorSource, &cursorRule, &run.eligible,
		&run.counts.completed, &run.counts.resolved, &run.counts.ambiguous, &run.counts.nonexistent,
		&zone, &tzdata, &run.generation,
		&run.actor.UserID, &run.actor.SessionID, &run.actor.RequestID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedRun{}, ErrInvalidInput
	}
	if err != nil {
		return lockedRun{}, fmt.Errorf("lock capture timezone reprocess run: %w", err)
	}
	run.cursorRevision, run.cursorSource, run.cursorRule = nullableString(cursor), nullableString(cursorSource), nullableString(cursorRule)
	run.zone, run.tzdataVersion = nullableString(zone), nullableString(tzdata)
	return run, nil
}

func nextFacts(ctx context.Context, transaction pgx.Tx, runID, cursorRevision, cursorSource, cursorRule string) ([]resultFact, error) {
	rows, err := transaction.Query(ctx, `
		SELECT fact.revision_id::text, fact.asset_id::text, fact.library_id::text,
			fact.source, fact.rule_version, fact.captured_local
		FROM carlina.capture_timezone_reprocess_work_items AS work
		JOIN carlina.asset_revision_date_facts AS fact
		  ON fact.revision_id = work.fact_revision_id
		 AND fact.asset_id = work.asset_id AND fact.library_id = work.library_id
		 AND fact.source = work.source AND fact.rule_version = work.rule_version
		WHERE work.run_id = $1::uuid
		  AND (
			NULLIF($2, '')::uuid IS NULL
			OR (work.fact_revision_id, work.source, work.rule_version) >
				(NULLIF($2, '')::uuid, NULLIF($3, ''), NULLIF($4, ''))
		  )
		ORDER BY work.fact_revision_id, work.source, work.rule_version
		LIMIT $5
		FOR KEY SHARE OF fact`, runID, cursorRevision, cursorSource, cursorRule, maximumReprocessBatch)
	if err != nil {
		return nil, fmt.Errorf("select capture timezone fact batch: %w", err)
	}
	defer rows.Close()
	facts := make([]resultFact, 0, maximumReprocessBatch)
	for rows.Next() {
		var fact resultFact
		if err := rows.Scan(&fact.revisionID, &fact.assetID, &fact.libraryID, &fact.source, &fact.rule, &fact.local); err != nil {
			return nil, fmt.Errorf("scan capture timezone fact: %w", err)
		}
		facts = append(facts, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate capture timezone fact batch: %w", err)
	}
	return facts, nil
}

// resolveFact treats a date no camera can have recorded as a time that never
// existed, so that one odd photo does not stop the whole library.
func resolveFact(resolver Resolver, zone string, local time.Time) (Resolution, error) {
	resolution, err := resolver.Resolve(zone, local)
	if errors.Is(err, ErrInvalidWallTime) {
		return Resolution{Status: StatusNonexistent}, nil
	}
	return resolution, err
}

func storedResolution(resolution Resolution) (string, any, any) {
	switch resolution.Status {
	case StatusResolved:
		return string(StatusResolved), resolution.Instant.UTC(), resolution.OffsetSeconds
	case StatusAmbiguous:
		return string(StatusAmbiguous), nil, nil
	default:
		return string(StatusNonexistent), nil, nil
	}
}

func resultCount(ctx context.Context, transaction pgx.Tx, runID, policyID string) (resultCounts, error) {
	var counts resultCounts
	err := transaction.QueryRow(ctx, `
		SELECT count(*),
			count(*) FILTER (WHERE status = 'resolved'),
			count(*) FILTER (WHERE status = 'ambiguous'),
			count(*) FILTER (WHERE status = 'nonexistent')
		FROM carlina.capture_timezone_policy_results AS result
		JOIN carlina.capture_timezone_reprocess_work_items AS work
		  ON work.run_id = $1::uuid AND work.fact_revision_id = result.fact_revision_id
		 AND work.asset_id = result.asset_id AND work.library_id = result.library_id
		 AND work.source = result.source AND work.rule_version = result.rule_version
		WHERE result.policy_revision_id = $2::uuid`, runID, policyID).Scan(
		&counts.completed, &counts.resolved, &counts.ambiguous, &counts.nonexistent)
	if err != nil {
		return resultCounts{}, fmt.Errorf("count capture timezone results: %w", err)
	}
	return counts, nil
}

func (repository *Repository) enqueueContinuation(ctx context.Context, transaction pgx.Tx, payload reprocessPayload) error {
	var nextBatch int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(batch_number), 0) + 1
		FROM carlina.capture_timezone_reprocess_jobs
		WHERE run_id = $1::uuid`, payload.RunID).Scan(&nextBatch); err != nil {
		return fmt.Errorf("allocate capture timezone continuation batch: %w", err)
	}
	document, err := encodeReprocessPayload(payload)
	if err != nil {
		return err
	}
	enqueued, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "media", Kind: ReprocessJobKind, Payload: document, Priority: ReprocessJobPriority,
		IdempotencyKey: reprocessJobKey(payload.RunID, nextBatch), MaxAttempts: reprocessJobMaxAttempts,
	})
	if err != nil {
		return fmt.Errorf("enqueue capture timezone continuation: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_timezone_reprocess_jobs
			(job_id, run_id, library_id, policy_revision_id, batch_number)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5)
		ON CONFLICT (job_id) DO NOTHING`, enqueued.Job.ID, payload.RunID, payload.LibraryID, payload.PolicyRevisionID, nextBatch); err != nil {
		return fmt.Errorf("bind capture timezone continuation: %w", err)
	}
	return nil
}

func (repository *Repository) cancelReprocess(ctx context.Context, transaction pgx.Tx, job jobs.Job, payload reprocessPayload, run lockedRun) (jobs.State, error) {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET state = 'cancelled', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, payload.RunID); err != nil {
		return "", fmt.Errorf("cancel capture timezone run: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_policy_states
		SET pending_policy_revision_id = NULL, pending_run_id = NULL, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND pending_policy_revision_id = $2::uuid AND pending_run_id = $3::uuid`,
		payload.LibraryID, payload.PolicyRevisionID, payload.RunID); err != nil {
		return "", fmt.Errorf("clear cancelled capture timezone pending state: %w", err)
	}
	if err := insertAudit(ctx, transaction, run.actor, payload.LibraryID, "capture_timezone.policy_cancelled", payload.PolicyRevisionID,
		"success", map[string]any{"generation": run.generation}); err != nil {
		return "", err
	}
	cancelled, err := repository.jobs.FailTx(ctx, transaction, job.CurrentLease(), jobs.Failure{
		Code: "capture_timezone.cancelled", Message: "capture timezone reprocess cancelled", Retryable: false,
	})
	if err != nil {
		return "", fmt.Errorf("acknowledge capture timezone cancellation: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit capture timezone cancellation: %w", err)
	}
	return cancelled.State, nil
}

func (repository *Repository) deadReprocess(ctx context.Context, transaction pgx.Tx, job jobs.Job, payload reprocessPayload, run lockedRun, code string) (jobs.State, error) {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_timezone_reprocess_runs
		SET state = 'dead', completed_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE run_id = $1::uuid`, payload.RunID); err != nil {
		return "", fmt.Errorf("mark capture timezone run dead: %w", err)
	}
	if err := insertAudit(ctx, transaction, run.actor, payload.LibraryID, "capture_timezone.policy_failed", payload.PolicyRevisionID,
		"failure", map[string]any{"generation": run.generation, "reason": code}); err != nil {
		return "", err
	}
	dead, err := repository.jobs.FailTx(ctx, transaction, job.CurrentLease(), jobs.Failure{
		Code: code, Message: "capture timezone reprocess cannot continue", Retryable: false,
	})
	if err != nil {
		return "", fmt.Errorf("fail capture timezone job: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit dead capture timezone reprocess: %w", err)
	}
	return dead.State, nil
}
