package catalog

// This file contains the closed control-plane for speculative derivative
// preparation.  It intentionally does not expose a worker concurrency knob:
// the profile's limits are per-library logical scheduling limits and native
// media limits remain installation-runtime authority.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

var (
	ErrBackgroundPregenerationAccessDenied = errors.New("background pregeneration access denied")
	ErrBackgroundPregenerationConflict     = errors.New("background pregeneration generation conflict")
	ErrBackgroundPregenerationInvalidInput = errors.New("background pregeneration input is invalid")
	ErrReviewPregenerationAccessDenied     = errors.New("review pregeneration access denied")
	ErrReviewPregenerationConflict         = errors.New("review pregeneration generation conflict")
	ErrReviewPregenerationInvalidInput     = errors.New("review pregeneration input is invalid")
)

const BackgroundPregenerationJobKind = "media.derivative_background_pregeneration"

const backgroundPregenerationCapacityRetryDelay = 5 * time.Second

// WakeBackgroundPregeneration coalesces a library wake into one exact current
// profile/binding coordinator.  It is safe from inspection publication and
// periodic/startup reconciliation; off profiles deliberately produce no work.
func (repository *Repository) WakeBackgroundPregeneration(ctx context.Context, tx pgx.Tx, libraryID string) error {
	if !uuidPattern.MatchString(libraryID) {
		return ErrBackgroundPregenerationInvalidInput
	}
	// This lock deliberately comes before loading the profile head.  Profile
	// replacement takes it before its own head lock too, so two publishers can
	// neither both observe absence nor invert the profile/wake lock order.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`, "media.derivative_background_pregeneration:"+libraryID, derivativeSchedulingSeed); err != nil {
		return fmt.Errorf("lock background pregeneration wake: %w", err)
	}
	var profileID, bindingID, digest string
	var profileGeneration, bindingGeneration int64
	var mode string
	err := tx.QueryRow(ctx, `SELECT profile.profile_id::text,profile.generation,profile.mode,binding.binding_id::text,binding.generation,binding.policy_definition_digest FROM carlina.library_background_pregeneration_current head JOIN carlina.library_background_pregeneration_profiles profile ON profile.profile_id=head.profile_id JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=head.library_id JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest AND policy.version=3 JOIN carlina.derivative_policy_v3_definitions definition ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest WHERE head.library_id=$1::uuid FOR SHARE OF head,profile,binding,policy,definition`, libraryID).Scan(&profileID, &profileGeneration, &mode, &bindingID, &bindingGeneration, &digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load background pregeneration wake scope: %w", err)
	}
	if mode == "off" {
		return nil
	}
	var wakeGeneration int64
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.library_background_pregeneration_wakes(library_id,generation) VALUES($1::uuid,1) ON CONFLICT(library_id) DO UPDATE SET generation=carlina.library_background_pregeneration_wakes.generation+1 RETURNING generation`, libraryID).Scan(&wakeGeneration); err != nil {
		return fmt.Errorf("record background pregeneration wake: %w", err)
	}
	var existing bool
	// This is a coalescing observation, not an authority witness. Do not lock a
	// running coordinator: after waiting for its completion, the same statement
	// snapshot can reject that row without seeing its newly inserted continuation,
	// and incorrectly enqueue a second frontier. The library advisory lock still
	// serializes root creation, and the shared current-scope locks above remain.
	// The durable generation above makes arrivals outside its cursor visible to
	// the terminal pass, without restarting each continuation.
	err = tx.QueryRow(ctx, `SELECT TRUE FROM carlina.library_background_pregeneration_jobs coordinator JOIN carlina.jobs job ON job.job_id=coordinator.job_id WHERE coordinator.library_id=$1::uuid AND coordinator.profile_id=$2::uuid AND coordinator.profile_generation=$3 AND coordinator.derivative_policy_binding_id=$4::uuid AND coordinator.derivative_policy_binding_generation=$5 AND coordinator.state IN ('queued','running') AND job.state IN ('queued','running','waiting') LIMIT 1`, libraryID, profileID, profileGeneration, bindingID, bindingGeneration).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read background pregeneration coordinator: %w", err)
	}
	var coordinatorID string
	if err = tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&coordinatorID); err != nil {
		return err
	}
	payload := []byte(`{"coordinator_id":"` + coordinatorID + `"}`)
	job, err := repository.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "media", Kind: BackgroundPregenerationJobKind, Payload: payload, Priority: 700, MaxAttempts: 5, IdempotencyKey: "media.derivative_background_pregeneration:" + libraryID + ":" + profileID + ":" + fmt.Sprint(profileGeneration) + ":" + bindingID + ":" + fmt.Sprint(bindingGeneration) + ":" + coordinatorID})
	if err != nil {
		return fmt.Errorf("enqueue background pregeneration coordinator: %w", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.library_background_pregeneration_jobs(coordinator_id,library_id,profile_id,profile_generation,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,job_id,wake_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5::uuid,$6,$7,$8::uuid,$9)`, coordinatorID, libraryID, profileID, profileGeneration, bindingID, bindingGeneration, digest, job.Job.ID, wakeGeneration)
	return err
}

// ReconcileBackgroundPregeneration performs the bounded startup/periodic
// wake pass; each library still coalesces to one exact live coordinator.
func (repository *Repository) ReconcileBackgroundPregeneration(ctx context.Context, limit int) error {
	if limit < 1 || limit > 512 {
		return ErrBackgroundPregenerationInvalidInput
	}
	// The cursor is an availability optimisation, not durable authority.  A
	// process restart may revisit earlier libraries, while each exact wake is
	// still safely coalesced by PostgreSQL.
	repository.backgroundPregenerationReconcileMu.Lock()
	defer repository.backgroundPregenerationReconcileMu.Unlock()
	cursor := repository.backgroundPregenerationReconcileCursor
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	rows, err := tx.Query(ctx, `
		SELECT head.library_id::text
		FROM carlina.library_background_pregeneration_current head
		JOIN carlina.library_background_pregeneration_profiles profile ON profile.profile_id=head.profile_id
		WHERE profile.mode<>'off'
		ORDER BY CASE WHEN $1='' OR head.library_id::text>$1 THEN 0 ELSE 1 END,
			head.library_id::text
		LIMIT $2
	`, cursor, limit)
	if err != nil {
		return err
	}
	libraryIDs := make([]string, 0, limit)
	for rows.Next() {
		var libraryID string
		if err = rows.Scan(&libraryID); err != nil {
			rows.Close()
			return err
		}
		libraryIDs = append(libraryIDs, libraryID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	// pgx permits one active portal per connection.  More importantly, nested
	// wake queries must not depend on an open rows cursor for their locks.
	rows.Close()
	for _, libraryID := range libraryIDs {
		if err = repository.WakeBackgroundPregeneration(ctx, tx, libraryID); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if len(libraryIDs) > 0 {
		repository.backgroundPregenerationReconcileCursor = libraryIDs[len(libraryIDs)-1]
	}
	return nil
}

func (repository *Repository) enqueueBackgroundContinuation(ctx context.Context, tx pgx.Tx, libraryID, profileID string, generation, wakeGeneration int64, scope derivativePolicyScope, digest string, cursorAt sql.NullTime, cursorID sql.NullString, scanned int, availableAt time.Time) error {
	var coordinatorID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&coordinatorID); err != nil {
		return err
	}
	payload := []byte(`{"coordinator_id":"` + coordinatorID + `"}`)
	cursorKey := "root"
	if cursorID.Valid {
		cursorKey = cursorID.String
	}
	job, err := repository.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{
		Queue: "media", Kind: BackgroundPregenerationJobKind, Payload: payload,
		Priority: 700, MaxAttempts: 5, AvailableAt: availableAt,
		IdempotencyKey: "media.derivative_background_pregeneration:" + libraryID + ":" + profileID + ":" + fmt.Sprint(generation) + ":" + scope.BindingID + ":" + fmt.Sprint(scope.Generation) + ":" + cursorKey + ":" + coordinatorID,
	})
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.library_background_pregeneration_jobs(coordinator_id,library_id,profile_id,profile_generation,derivative_policy_binding_id,derivative_policy_binding_generation,derivative_policy_definition_digest,job_id,cursor_created_at,cursor_revision_id,scanned_count,wake_generation) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5::uuid,$6,$7,$8::uuid,$9,$10::uuid,$11,$12)`, coordinatorID, libraryID, profileID, generation, scope.BindingID, scope.Generation, digest, job.Job.ID, cursorAt, cursorID, scanned, wakeGeneration)
	return err
}

// releaseBackgroundPregenerationCapacityWaiter makes an exact current delayed
// continuation claimable as soon as a derivative operation releases one slot.
// The five-second availability is only crash/event-loss recovery, not the
// ordinary scheduling path.
func (repository *Repository) releaseBackgroundPregenerationCapacityWaiter(ctx context.Context, tx pgx.Tx, libraryID string) error {
	if !uuidPattern.MatchString(libraryID) {
		return ErrBackgroundPregenerationInvalidInput
	}
	_, err := tx.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET available_at=clock_timestamp(),updated_at=clock_timestamp()
		FROM carlina.library_background_pregeneration_jobs AS coordinator,
			carlina.library_background_pregeneration_current AS head,
			carlina.library_background_pregeneration_profiles AS profile,
			carlina.library_derivative_policy_executable_current AS binding
		WHERE coordinator.library_id=$1::uuid
		  AND head.library_id=coordinator.library_id
		  AND head.profile_id=coordinator.profile_id
		  AND head.generation=coordinator.profile_generation
		  AND profile.profile_id=head.profile_id
		  AND profile.library_id=head.library_id
		  AND profile.generation=head.generation
		  AND profile.mode<>'off'
		  AND binding.library_id=head.library_id
		  AND binding.binding_id=coordinator.derivative_policy_binding_id
		  AND binding.generation=coordinator.derivative_policy_binding_generation
		  AND job.job_id=coordinator.job_id
		  AND coordinator.state='queued'
		  AND job.queue='media' AND job.kind=$2
		  AND job.state='queued' AND job.available_at>clock_timestamp()
	`, libraryID, BackgroundPregenerationJobKind)
	if err != nil {
		return fmt.Errorf("release background pregeneration capacity waiter: %w", err)
	}
	return nil
}

// ProcessBackgroundPregeneration consumes one deliberately small newest-first
// page. A terminal catch-up pass observes coalesced wakes; this keeps import bursts
// from turning into one unbounded transaction or a false worker-concurrency
// promise.
func (repository *Repository) ProcessBackgroundPregeneration(ctx context.Context, job jobs.Job) (jobs.State, error) {
	var payload struct {
		CoordinatorID string `json:"coordinator_id"`
	}
	if json.Unmarshal(job.Payload, &payload) != nil || !uuidPattern.MatchString(payload.CoordinatorID) {
		return jobs.StateDead, ErrBackgroundPregenerationInvalidInput
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer rollback(tx)
	// Load the immutable coordinator first.  Its current profile/binding may
	// have moved on before the job is claimed; that is a stale terminal domain
	// fact, never an ordinary successful completion.
	var libraryID, profileID, coordinatorBindingID, mode, digest string
	var generation, bindingGeneration, wakeGeneration int64
	var recentDays, recentLimit, lightboxLimit, maxOutstanding, maxSchedulePerPass int
	var cursorAt sql.NullTime
	var cursorID sql.NullString
	var scannedCount int
	err = tx.QueryRow(ctx, `
		SELECT coordinator.library_id::text, coordinator.profile_id::text,
			coordinator.profile_generation, coordinator.derivative_policy_binding_id::text,
			coordinator.derivative_policy_binding_generation,
			coordinator.derivative_policy_definition_digest,
			coordinator.cursor_created_at, coordinator.cursor_revision_id::text,
			coordinator.scanned_count, coordinator.wake_generation
		FROM carlina.library_background_pregeneration_jobs coordinator
		WHERE coordinator.coordinator_id=$1::uuid AND coordinator.job_id=$2::uuid
		  AND coordinator.state='queued'
		FOR UPDATE OF coordinator
	`, payload.CoordinatorID, job.ID).Scan(&libraryID, &profileID, &generation, &coordinatorBindingID, &bindingGeneration, &digest, &cursorAt, &cursorID, &scannedCount, &wakeGeneration)
	if errors.Is(err, pgx.ErrNoRows) {
		completed, e := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
		if e != nil {
			return "", e
		}
		if e = tx.Commit(ctx); e != nil {
			return "", e
		}
		return completed.State, nil
	}
	if err != nil {
		return "", err
	}
	// Serialize automatic admission with Start/cancel and the initial barrier.
	// This precedes profile/binding/assets/library locks. The recent scheduler
	// uses read-only source authority checks and acquires no source-binding lock.
	if _, err = lockDerivativePreparationState(ctx, tx, libraryID); err != nil {
		return "", err
	}
	var currentBindingID string
	err = tx.QueryRow(ctx, `
		SELECT profile.mode, profile.recent_days, profile.recent_limit,
			profile.lightbox_recent_limit, profile.max_outstanding,
			profile.max_schedule_per_pass, binding.binding_id::text
		FROM carlina.library_background_pregeneration_current head
		JOIN carlina.library_background_pregeneration_profiles profile
		  ON profile.profile_id=head.profile_id
		JOIN carlina.library_derivative_policy_executable_current binding
		  ON binding.library_id=head.library_id
		JOIN carlina.derivative_policies policy
		  ON policy.policy_id=binding.policy_id
		 AND policy.definition_digest=binding.policy_definition_digest AND policy.version=3
		JOIN carlina.derivative_policy_v3_definitions definition
		  ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest
		WHERE head.library_id=$1::uuid AND head.profile_id=$2::uuid AND head.generation=$3
		  AND binding.binding_id=$4::uuid AND binding.generation=$5
		  AND binding.policy_definition_digest=$6
		FOR SHARE OF head,profile,binding,policy,definition
	`, libraryID, profileID, generation, coordinatorBindingID, bindingGeneration, digest).Scan(
		&mode, &recentDays, &recentLimit, &lightboxLimit, &maxOutstanding,
		&maxSchedulePerPass, &currentBindingID,
	)
	if errors.Is(err, pgx.ErrNoRows) || mode == "off" {
		return repository.completeStaleBackgroundPregeneration(ctx, tx, job, payload.CoordinatorID)
	}
	if err != nil {
		return "", fmt.Errorf("load current background pregeneration scope: %w", err)
	}
	var scope derivativePolicyScope
	if err = tx.QueryRow(ctx, `SELECT binding.binding_id::text,binding.generation,binding.policy_id::text,policy.version,binding.policy_definition_digest FROM carlina.library_derivative_policy_executable_current binding JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest WHERE binding.library_id=$1::uuid`, libraryID).Scan(&scope.BindingID, &scope.Generation, &scope.PolicyID, &scope.PolicyVersion, &scope.DefinitionDigest); err != nil {
		return "", err
	}
	if currentBindingID != coordinatorBindingID || scope.PolicyVersion != derivativepolicy.Version || scope.BindingID != coordinatorBindingID || scope.Generation != bindingGeneration || scope.DefinitionDigest != digest {
		return repository.completeStaleBackgroundPregeneration(ctx, tx, job, payload.CoordinatorID)
	}
	var initialOwned bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(
  SELECT 1 FROM carlina.library_derivative_preparation_states h
  JOIN carlina.library_derivative_preparation_runs r ON r.run_id=h.latest_run_id
  JOIN carlina.library_derivative_preparation_refinement_plans p ON p.run_id=r.run_id
  WHERE h.library_id=$1::uuid AND p.plan_version=2 AND p.initial_pass_completed_at IS NULL
   AND p.phase IN ('capturing','preparing') AND r.state IN ('queued','freezing','scheduling','completed')
 )`, libraryID).Scan(&initialOwned); err != nil {
		return "", err
	}
	if initialOwned {
		// Preserve the complete frontier and all issued work. Existing durable
		// delayed continuation/reconciliation resumes this producer after release.
		if err = repository.enqueueBackgroundContinuation(ctx, tx, libraryID, profileID, generation, wakeGeneration, scope, digest, cursorAt, cursorID, scannedCount, time.Now().UTC().Add(backgroundPregenerationCapacityRetryDelay)); err != nil {
			return "", err
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.library_background_pregeneration_jobs SET state='complete',updated_at=clock_timestamp() WHERE coordinator_id=$1::uuid`, payload.CoordinatorID); err != nil {
			return "", err
		}
		completed, completeErr := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
		if completeErr != nil {
			return "", completeErr
		}
		if err = tx.Commit(ctx); err != nil {
			return "", err
		}
		return completed.State, nil
	}
	var recipes, formats []string
	if err = tx.QueryRow(ctx, `SELECT recipes,formats FROM carlina.library_background_pregeneration_profiles WHERE profile_id=$1::uuid`, profileID).Scan(&recipes, &formats); err != nil {
		return "", err
	}
	creationBudget := maxSchedulePerPass
	if creationBudget > 50 {
		creationBudget = 50
	}
	operationBudget := 0
	richBudget := 0
	deferredRich := false
	capacityBlocked := false
	continued := false
	if mode != "off" && creationBudget > 0 {
		var outstanding, richOutstanding int
		if err = tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE EXISTS(SELECT 1 FROM carlina.derivatives member WHERE member.operation_id=operation.operation_id AND member.service_level='rich_background')) FROM carlina.derivative_operations operation JOIN carlina.jobs job ON job.job_id=operation.job_id WHERE operation.library_id=$1::uuid AND job.state IN ('queued','waiting','running')`, libraryID).Scan(&outstanding, &richOutstanding); err != nil {
			return "", err
		}
		operationBudget = maxOutstanding - outstanding
		// Reserve admission headroom for initial work without changing the
		// global target or cancelling rich work admitted by another producer.
		richBudget = max(1, maxOutstanding/2) - richOutstanding
		if operationBudget < 1 {
			creationBudget = 0
			capacityBlocked = scannedCount < recentLimit
		}
	}
	if creationBudget > 0 && mode != "off" {
		limit := recentLimit - scannedCount
		if limit > 50 {
			limit = 50
		}
		if limit > 0 {
			rows, e := tx.Query(ctx, `SELECT revision.created_at,revision.revision_id::text,revision.asset_id::text,revision.library_id::text,revision.blob_id::text,revision.sha256,revision.byte_length,revision.source_filename,revision.media_type,revision.source_width,revision.source_height,revision.width,revision.height,revision.orientation,asset.focal_revision FROM carlina.asset_revisions revision JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id WHERE revision.library_id=$1::uuid AND revision.state='ready' AND asset.current_revision_id=revision.revision_id AND asset.state='active' AND revision.created_at>=clock_timestamp()-($2::integer * interval '1 day') AND (($4::timestamptz IS NULL) OR (revision.created_at,revision.revision_id)<($4::timestamptz,$5::uuid)) ORDER BY revision.created_at DESC,revision.revision_id DESC LIMIT $3 FOR SHARE OF revision,asset`, libraryID, recentDays, limit, cursorAt, cursorID)
			if e != nil {
				return "", e
			}
			type backgroundCandidate struct {
				createdAt     time.Time
				focalRevision int64
				target        InspectionTarget
			}
			candidates := make([]backgroundCandidate, 0, limit)
			for rows.Next() {
				var target InspectionTarget
				var createdAt time.Time
				var focalRevision int64
				var sourceFilename, sourceMediaType string
				if e = rows.Scan(&createdAt, &target.RevisionID, &target.AssetID, &target.LibraryID, &target.BlobID, &target.SHA256, &target.Bytes, &sourceFilename, &sourceMediaType, &target.SourceWidth, &target.SourceHeight, &target.Width, &target.Height, &target.Orientation, &focalRevision); e != nil {
					rows.Close()
					return "", e
				}
				target.SourceFormat, e = resolveTargetSourceFormat(sourceFilename, sourceMediaType)
				if e != nil {
					rows.Close()
					return "", fmt.Errorf("resolve background pregeneration source format: %w", e)
				}
				candidates = append(candidates, backgroundCandidate{createdAt: createdAt, focalRevision: focalRevision, target: target})
			}
			if e = rows.Err(); e != nil {
				rows.Close()
				return "", e
			}
			// Close before nested authority, planner, and scheduling queries.  The
			// row locks obtained above persist to commit, but pgx has no live portal.
			rows.Close()
			createdCount := 0
			processedCount := 0
			var processedLastAt time.Time
			var processedLastID string
			variantPlan := backgroundVariantPlan{}
			for ordinal, candidate := range candidates {
				target := candidate.target
				globalOrdinal := scannedCount + ordinal
				if e = requireCurrentAssetSourceAuthority(ctx, tx, target.AssetID, target.LibraryID); e != nil {
					if errors.Is(e, ErrSourceAuthorityLost) {
						processedCount++
						processedLastAt = candidate.createdAt
						processedLastID = target.RevisionID
						continue
					}
					return "", e
				}
				var selected []derivativeVariant
				var selectionErr error
				if mode == "policy_refinement" {
					selected, selectionErr = repository.backgroundRefinementVariants(ctx, tx, target, candidate.focalRevision, scope, &variantPlan, globalOrdinal < lightboxLimit)
				} else {
					selected, selectionErr = repository.backgroundScheduledVariants(ctx, tx, target.LibraryID, scope, mode, recipes, formats, &variantPlan, globalOrdinal < lightboxLimit)
				}
				if selectionErr != nil {
					return "", selectionErr
				}
				groups, groupErr := backgroundServiceClassGroups(selected)
				if groupErr != nil {
					return "", groupErr
				}
				createdForPhoto := false
				completePhoto := true
				for _, group := range groups {
					if len(group) == 0 {
						continue
					}
					if operationBudget < 1 {
						completePhoto = false
						capacityBlocked = true
						break
					}
					alreadyScheduled, observeErr := automaticDerivativeOperationAlreadyScheduled(ctx, tx, target, candidate.focalRevision, scope, group)
					if observeErr != nil {
						return "", observeErr
					}
					if alreadyScheduled {
						continue
					}
					rich := group[0].ServiceLevel == string(derivativepolicy.ServiceRichBackground)
					if rich && richBudget < 1 {
						// Keep scanning older candidates for missing initial work.
						// The terminal wake counter retains this skipped demand.
						deferredRich = true
						continue
					}
					result, scheduleErr := repository.scheduleAutomaticDerivativeOperation(ctx, tx, target, scope, group)
					if scheduleErr != nil && !errors.Is(scheduleErr, ErrDerivativeTargetStale) {
						return "", scheduleErr
					}
					if scheduleErr == nil && result.Created {
						operationBudget--
						if rich {
							richBudget--
						}
						createdForPhoto = true
					}
				}
				if !completePhoto {
					break
				}
				processedCount++
				processedLastAt = candidate.createdAt
				processedLastID = target.RevisionID
				if createdForPhoto {
					createdCount++
					if createdCount >= creationBudget || operationBudget < 1 {
						capacityBlocked = operationBudget < 1
						break
					}
				}
			}
			scannedTotal := scannedCount + processedCount
			continuationCursorAt := cursorAt
			continuationCursorID := cursorID
			if processedCount > 0 {
				continuationCursorAt = sql.NullTime{Time: processedLastAt, Valid: true}
				continuationCursorID = sql.NullString{String: processedLastID, Valid: true}
			}
			more := capacityBlocked && scannedTotal < recentLimit
			if !more && processedCount > 0 && scannedTotal < recentLimit {
				e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.asset_revisions revision JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id WHERE revision.library_id=$1::uuid AND revision.state='ready' AND asset.current_revision_id=revision.revision_id AND asset.state='active' AND revision.created_at>=clock_timestamp()-($2::integer * interval '1 day') AND (revision.created_at,revision.revision_id)<($3::timestamptz,$4::uuid))`, libraryID, recentDays, processedLastAt, processedLastID).Scan(&more)
				if e != nil {
					return "", e
				}
			}
			if more {
				var availableAt time.Time
				if capacityBlocked {
					availableAt = time.Now().UTC().Add(backgroundPregenerationCapacityRetryDelay)
				}
				if e = repository.enqueueBackgroundContinuation(ctx, tx, libraryID, profileID, generation, wakeGeneration, scope, digest, continuationCursorAt, continuationCursorID, scannedTotal, availableAt); e != nil {
					return "", e
				}
				continued = true
			}
		}
	}
	if capacityBlocked && creationBudget == 0 && scannedCount < recentLimit {
		if err = repository.enqueueBackgroundContinuation(ctx, tx, libraryID, profileID, generation, wakeGeneration, scope, digest, cursorAt, cursorID, scannedCount, time.Now().UTC().Add(backgroundPregenerationCapacityRetryDelay)); err != nil {
			return "", err
		}
		continued = true
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_background_pregeneration_jobs SET state='complete',updated_at=clock_timestamp() WHERE coordinator_id=$1::uuid`, payload.CoordinatorID)
	if err != nil {
		return "", err
	}
	completed, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
	if err != nil {
		return "", err
	}
	if deferredRich || !continued {
		// Lock availability last, after all scope/publication/lease witnesses.
		// Creating zero also serializes a legacy coordinator's first wake: a
		// missing row alone cannot be locked by SELECT FOR UPDATE.
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.library_background_pregeneration_wakes(library_id,generation) VALUES($1::uuid,0) ON CONFLICT(library_id) DO NOTHING`, libraryID); err != nil {
			return "", fmt.Errorf("initialize terminal background pregeneration wake: %w", err)
		}
		var currentWakeGeneration int64
		if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_background_pregeneration_wakes WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&currentWakeGeneration); err != nil {
			return "", fmt.Errorf("read terminal background pregeneration wake: %w", err)
		}
		if deferredRich {
			// Advance once per transaction, including pages with a continuation.
			// Its captured generation stays unchanged so earlier-page deferrals
			// remain visible when the bounded cursor walk eventually terminates.
			if err = tx.QueryRow(ctx, `UPDATE carlina.library_background_pregeneration_wakes SET generation=generation+1 WHERE library_id=$1::uuid RETURNING generation`, libraryID).Scan(&currentWakeGeneration); err != nil {
				return "", fmt.Errorf("record deferred background pregeneration wake: %w", err)
			}
		}
		if !continued && currentWakeGeneration != wakeGeneration {
			// No earlier advisory or scope locks may be acquired after the counter.
			var availableAt time.Time
			if operationBudget < 1 || richBudget < 1 {
				availableAt = time.Now().UTC().Add(backgroundPregenerationCapacityRetryDelay)
			}
			if err = repository.enqueueBackgroundContinuation(ctx, tx, libraryID, profileID, generation, currentWakeGeneration, scope, digest, sql.NullTime{}, sql.NullString{}, 0, availableAt); err != nil {
				return "", err
			}
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return completed.State, nil
}

func (repository *Repository) completeStaleBackgroundPregeneration(ctx context.Context, tx pgx.Tx, job jobs.Job, coordinatorID string) (jobs.State, error) {
	if _, err := tx.Exec(ctx, `UPDATE carlina.library_background_pregeneration_jobs SET state='stale',updated_at=clock_timestamp() WHERE coordinator_id=$1::uuid AND state IN ('queued','running')`, coordinatorID); err != nil {
		return "", fmt.Errorf("mark stale background pregeneration coordinator: %w", err)
	}
	completed, err := repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
	if err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return completed.State, nil
}

// backgroundVariantPlan holds immutable planning data for one coordinator
// transaction. Candidate authority and operation publication checks still run
// separately for every asset.
type backgroundVariantPlan struct {
	policy   *derivativepolicy.Policy
	variants map[string]derivativeVariant
	selected map[bool][]derivativeVariant
}

// backgroundScheduledVariants materializes a complete operation plan from
// the active v3 definition.  Profile strings merely choose a subset: format,
// contract, service, priority and ordinal come from the policy/planner and the
// closed background controller table below.  In particular, presence in the
// representable v3 variant table is not enough to make JXL a Recommended
// background output.
func (repository *Repository) backgroundScheduledVariants(ctx context.Context, tx pgx.Tx, libraryID string, scope derivativePolicyScope, mode string, requestedRecipes, requestedFormats []string, plan *backgroundVariantPlan, includeLightbox bool) ([]derivativeVariant, error) {
	if err := loadBackgroundVariantPlan(ctx, tx, libraryID, scope, plan); err != nil {
		return nil, err
	}
	if plan.selected == nil {
		plan.selected = make(map[bool][]derivativeVariant, 2)
	}
	if selected, ok := plan.selected[includeLightbox]; ok {
		return selected, nil
	}
	if mode == "all" {
		requestedRecipes = []string{"micro", "dense", "tile", "catalogue", "lightbox"}
		requestedFormats = nil
	}
	var allowed map[string]backgroundVariantScheduling
	var err error
	if mode == "policy" {
		allowed, err = backgroundPolicyV3Variants(*plan.policy, includeLightbox)
	} else {
		allowed, err = backgroundAllowedV3Variants(*plan.policy, requestedRecipes, requestedFormats, includeLightbox)
	}
	if err != nil {
		return nil, err
	}
	if len(allowed) == 0 {
		plan.selected[includeLightbox] = nil
		return nil, nil
	}
	variants := make([]derivativeVariant, 0, len(allowed))
	for _, key := range backgroundVariantOrder() {
		scheduling, wanted := allowed[key]
		if !wanted {
			continue
		}
		variant, available := plan.variants[key]
		if !available {
			continue
		}
		variant.Priority = scheduling.Priority
		variant.ServiceLevel = scheduling.ServiceLevel
		variant.Ordinal = int16(len(variants))
		if variant.GeneratorContract != derivativepolicy.RenderContract || !automaticDerivativeOperationServiceLevel(variant.ServiceLevel) {
			return nil, ErrConfigurationConflict
		}
		variants = append(variants, variant)
	}
	if len(variants) != len(allowed) {
		return nil, ErrConfigurationConflict
	}
	plan.selected[includeLightbox] = variants
	return variants, nil
}

func loadBackgroundVariantPlan(ctx context.Context, tx pgx.Tx, libraryID string, scope derivativePolicyScope, plan *backgroundVariantPlan) error {
	if plan.policy == nil {
		loadedScope, policy, typed, err := loadAutomaticDerivativePolicy(ctx, tx, libraryID)
		if err != nil {
			return err
		}
		if !typed || loadedScope.PolicyVersion != derivativepolicy.Version || loadedScope.BindingID != scope.BindingID || loadedScope.Generation != scope.Generation || loadedScope.DefinitionDigest != scope.DefinitionDigest {
			return ErrDerivativeTargetStale
		}
		plan.policy = &policy
	}
	if plan.variants == nil {
		rows, err := tx.Query(ctx, `
			SELECT variant.variant_id::text, recipe.recipe_key, format.format_key,
				variant.generator_contract
			FROM carlina.derivative_variants variant
			JOIN carlina.derivative_recipes recipe
			  ON recipe.recipe_id=variant.recipe_id AND recipe.policy_id=variant.policy_id
			JOIN carlina.derivative_formats format
			  ON format.format_id=variant.format_id AND format.policy_id=variant.policy_id
			WHERE variant.policy_id=$1::uuid
			ORDER BY recipe.sort_order, format.sort_order, variant.variant_id
		`, scope.PolicyID)
		if err != nil {
			return fmt.Errorf("load v3 background derivative variants: %w", err)
		}
		defer rows.Close()
		rawVariants := make(map[string]derivativeVariant)
		for rows.Next() {
			var variant derivativeVariant
			if err := rows.Scan(&variant.ID, &variant.RecipeKey, &variant.FormatKey, &variant.GeneratorContract); err != nil {
				rows.Close()
				return fmt.Errorf("scan v3 background derivative variant: %w", err)
			}
			key := automaticV2VariantKey(variant.RecipeKey, variant.FormatKey)
			rawVariants[key] = variant
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate v3 background derivative variants: %w", err)
		}
		rows.Close()
		plan.variants = rawVariants
	}
	return nil
}

// Refinement is per photo: every exact initial output must be currently ready
// before any final or speculative lightbox work can enter the rich queue.
func (repository *Repository) backgroundRefinementVariants(ctx context.Context, tx pgx.Tx, target InspectionTarget, focalRevision int64, scope derivativePolicyScope, plan *backgroundVariantPlan, includeLightbox bool) ([]derivativeVariant, error) {
	if err := loadBackgroundVariantPlan(ctx, tx, target.LibraryID, scope, plan); err != nil {
		return nil, err
	}
	source, err := automaticDerivativeSourceFacts(target)
	if err != nil {
		return nil, err
	}
	preparation, err := derivativepolicy.Prepare(source, *plan.policy, derivativepolicy.PreparationFollowPolicy)
	if err != nil {
		return nil, fmt.Errorf("plan background policy refinement: %w", err)
	}
	initial, err := backgroundPreparationVariants(preparation.Initial, plan.variants)
	if err != nil {
		return nil, err
	}
	ready, err := derivativePreparationOutputsReady(ctx, tx, target.RevisionID, focalRevision, scope, initial)
	if err != nil {
		return nil, err
	}
	selected := initial
	if ready {
		selected, err = backgroundPreparationVariants(preparation.Final, plan.variants)
		if err != nil {
			return nil, err
		}
		if includeLightbox {
			lightbox, ok := plan.variants[automaticV2VariantKey("lightbox", string(plan.policy.PreferredBrowsingFormat))]
			if !ok || lightbox.GeneratorContract != derivativepolicy.RenderContract {
				return nil, ErrConfigurationConflict
			}
			lightbox.Priority = 100
			lightbox.ServiceLevel = string(derivativepolicy.ServiceRichBackground)
			selected = append(selected, lightbox)
		}
	}
	missing := make([]derivativeVariant, 0, len(selected))
	for _, variant := range selected {
		ready, err := derivativePreparationOutputsReady(ctx, tx, target.RevisionID, focalRevision, scope, []derivativeVariant{variant})
		if err != nil {
			return nil, err
		}
		if !ready {
			variant.Ordinal = int16(len(missing))
			missing = append(missing, variant)
		}
	}
	return missing, nil
}

func backgroundPreparationVariants(decisions []derivativepolicy.Decision, variants map[string]derivativeVariant) ([]derivativeVariant, error) {
	selected := make([]derivativeVariant, 0, len(decisions))
	for _, decision := range decisions {
		variant, ok := variants[automaticV2VariantKey(decision.RecipeKey, string(decision.Format))]
		if !ok || variant.GeneratorContract != derivativepolicy.RenderContract {
			return nil, ErrConfigurationConflict
		}
		variant.ServiceLevel = string(decision.Service)
		switch decision.Service {
		case derivativepolicy.ServiceImmediateCatalogue:
			priority, err := automaticV2JobPriority(decision.RecipeKey)
			if err != nil {
				return nil, err
			}
			variant.Priority = priority
		case derivativepolicy.ServiceRichBackground:
			variant.Priority = 100
		default:
			return nil, ErrConfigurationConflict
		}
		variant.Ordinal = int16(len(selected))
		selected = append(selected, variant)
	}
	return selected, nil
}

type backgroundVariantScheduling struct {
	Priority     int16
	ServiceLevel string
}

// backgroundPolicyV3Variants prepares each purpose's primary output without
// turning compatibility fallbacks into speculative work. Explicit catalogue
// JPEG compatibility remains an additional small-output requirement.
func backgroundPolicyV3Variants(policy derivativepolicy.Policy, includeLightbox bool) (map[string]backgroundVariantScheduling, error) {
	if policy.Version != derivativepolicy.Version {
		return nil, ErrConfigurationConflict
	}
	if err := derivativepolicy.ValidatePolicy(policy); err != nil {
		return nil, err
	}
	allowed := make(map[string]backgroundVariantScheduling, 7)
	for _, recipe := range []string{"catalogue", "dense", "micro"} {
		priority, err := automaticV2JobPriority(recipe)
		if err != nil {
			return nil, err
		}
		scheduling := backgroundVariantScheduling{Priority: priority, ServiceLevel: string(derivativepolicy.ServiceImmediateCatalogue)}
		allowed[automaticV2VariantKey(recipe, string(policy.CatalogueFormat))] = scheduling
		if policy.JPEGCompatibility == derivativepolicy.JPEGCatalogue {
			allowed[automaticV2VariantKey(recipe, string(derivativepolicy.FormatJPEG))] = scheduling
		}
	}
	if includeLightbox {
		priority, err := automaticV2JobPriority("lightbox")
		if err != nil {
			return nil, err
		}
		allowed[automaticV2VariantKey("lightbox", string(policy.PreferredBrowsingFormat))] = backgroundVariantScheduling{
			Priority: priority, ServiceLevel: string(derivativepolicy.ServiceRichBackground),
		}
	}
	return allowed, nil
}

func backgroundAllowedV3Variants(policy derivativepolicy.Policy, recipes, formats []string, includeLightbox bool) (map[string]backgroundVariantScheduling, error) {
	if policy.Version != derivativepolicy.Version {
		return nil, ErrConfigurationConflict
	}
	negotiation, err := derivativepolicy.DeriveBrowserDerivativeNegotiation(policy)
	if err != nil {
		return nil, err
	}
	requestedRecipe := make(map[string]bool, len(recipes))
	for _, recipe := range recipes {
		requestedRecipe[recipe] = true
	}
	requestedFormat := make(map[string]bool, len(formats))
	for _, format := range formats {
		requestedFormat[format] = true
	}
	accept := func(recipe, format string) bool {
		return requestedRecipe[recipe] && (len(requestedFormat) == 0 || requestedFormat[format])
	}
	allowed := make(map[string]backgroundVariantScheduling, 15)
	add := func(recipe, format string, priority int16, service string) {
		if accept(recipe, format) {
			allowed[automaticV2VariantKey(recipe, format)] = backgroundVariantScheduling{Priority: priority, ServiceLevel: service}
		}
	}
	for _, recipe := range []string{"catalogue", "dense", "micro", "tile", "lightbox"} {
		if recipe == "lightbox" && !includeLightbox {
			continue
		}
		priority, priorityErr := automaticV2JobPriority(recipe)
		if priorityErr != nil {
			return nil, priorityErr
		}
		service := string(derivativepolicy.ServiceImmediateCatalogue)
		activeFormats := negotiation.CatalogueFormats
		if recipe == "tile" {
			service = string(derivativepolicy.ServiceRichBackground)
		}
		if recipe == "lightbox" {
			service = string(derivativepolicy.ServiceRichBackground)
			activeFormats = negotiation.BrowsingFormats
		}
		for _, format := range activeFormats {
			add(recipe, string(format), priority, service)
		}
	}
	return allowed, nil
}

func backgroundVariantOrder() []string {
	return []string{
		automaticV2VariantKey("dense", "jxl"), automaticV2VariantKey("dense", "avif"), automaticV2VariantKey("dense", "jpeg"),
		automaticV2VariantKey("catalogue", "jxl"), automaticV2VariantKey("catalogue", "avif"), automaticV2VariantKey("catalogue", "jpeg"),
		automaticV2VariantKey("micro", "jxl"), automaticV2VariantKey("micro", "avif"), automaticV2VariantKey("micro", "jpeg"),
		automaticV2VariantKey("tile", "jxl"), automaticV2VariantKey("tile", "avif"), automaticV2VariantKey("tile", "jpeg"),
		automaticV2VariantKey("lightbox", "jxl"), automaticV2VariantKey("lightbox", "avif"), automaticV2VariantKey("lightbox", "jpeg"),
	}
}

func backgroundServiceClassGroups(variants []derivativeVariant) ([][]derivativeVariant, error) {
	firstPaint := make([]derivativeVariant, 0, len(variants))
	rich := make([]derivativeVariant, 0, len(variants))
	for _, variant := range variants {
		switch variant.ServiceLevel {
		case string(derivativepolicy.ServiceImmediateCatalogue):
			firstPaint = append(firstPaint, variant)
		case string(derivativepolicy.ServiceRichBackground):
			rich = append(rich, variant)
		default:
			return nil, ErrConfigurationConflict
		}
	}
	groups := make([][]derivativeVariant, 0, 2)
	if len(firstPaint) > 0 {
		groups = append(groups, firstPaint)
	}
	if len(rich) > 0 {
		groups = append(groups, rich)
	}
	return groups, nil
}

type BackgroundPregenerationActor struct{ UserID, SessionID, RequestID string }
type BackgroundPregenerationProfile struct {
	Generation          int64    `json:"generation"`
	Mode                string   `json:"mode"`
	Recipes             []string `json:"recipes"`
	Formats             []string `json:"formats"`
	RecentDays          int      `json:"recent_days"`
	RecentLimit         int      `json:"recent_limit"`
	LightboxRecentLimit int      `json:"lightbox_recent_limit"`
	MaxOutstanding      int      `json:"max_outstanding"`
	MaxSchedulePerPass  int      `json:"max_schedule_per_pass"`
}
type BackgroundPregenerationInput struct {
	ExpectedGeneration int64                          `json:"expected_generation"`
	Profile            BackgroundPregenerationProfile `json:"profile"`
}
type BackgroundPregenerationService interface {
	BackgroundPregenerationProfile(context.Context, BackgroundPregenerationActor, string) (BackgroundPregenerationProfile, error)
	ReplaceBackgroundPregenerationProfile(context.Context, BackgroundPregenerationActor, string, BackgroundPregenerationInput) (BackgroundPregenerationProfile, error)
}

func normalizeBackgroundProfile(profile BackgroundPregenerationProfile) (BackgroundPregenerationProfile, error) {
	profile.Mode = strings.ToLower(strings.TrimSpace(profile.Mode))
	if profile.Mode != "off" && profile.Mode != "selected" && profile.Mode != "all" && profile.Mode != "policy" && profile.Mode != "policy_refinement" || profile.RecentDays < 1 || profile.RecentDays > 365 || profile.RecentLimit < 1 || profile.RecentLimit > 5000 || profile.LightboxRecentLimit < 0 || profile.LightboxRecentLimit > profile.RecentLimit || profile.MaxOutstanding < 1 || profile.MaxOutstanding > 512 || profile.MaxSchedulePerPass < 1 || profile.MaxSchedulePerPass > 16 {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationInvalidInput
	}
	validRecipe := map[string]bool{"micro": true, "dense": true, "tile": true, "catalogue": true, "lightbox": true}
	validFormat := map[string]bool{"jxl": true, "avif": true, "jpeg": true}
	canonical := func(values []string, valid map[string]bool) ([]string, error) {
		seen := map[string]bool{}
		out := make([]string, 0, len(values))
		for _, value := range values {
			value = strings.ToLower(strings.TrimSpace(value))
			if !valid[value] || seen[value] {
				return nil, ErrBackgroundPregenerationInvalidInput
			}
			seen[value] = true
			out = append(out, value)
		}
		sort.Strings(out)
		return out, nil
	}
	var err error
	if profile.Recipes, err = canonical(profile.Recipes, validRecipe); err != nil {
		return BackgroundPregenerationProfile{}, err
	}
	if profile.Formats, err = canonical(profile.Formats, validFormat); err != nil {
		return BackgroundPregenerationProfile{}, err
	}
	if profile.Mode == "off" && (len(profile.Recipes) != 0 || len(profile.Formats) != 0) {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationInvalidInput
	}
	if (profile.Mode == "all" || profile.Mode == "policy" || profile.Mode == "policy_refinement") && (len(profile.Recipes) != 0 || len(profile.Formats) != 0) {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationInvalidInput
	}
	if profile.Mode == "selected" && (len(profile.Recipes) == 0 || len(profile.Formats) == 0) {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationInvalidInput
	}
	return profile, nil
}

// validateSelectedBackgroundProfile binds a selected profile to the exact
// executable v3 policy that will be used by the coordinator.  A recipe and a
// format are both meaningful only when the current policy contains at least
// one active variant at their intersection; accepting merely known strings
// would leave a profile that can never schedule work.
func (repository *Repository) validateSelectedBackgroundProfile(ctx context.Context, tx pgx.Tx, libraryID string, profile BackgroundPregenerationProfile) error {
	scope, policy, typed, err := loadAutomaticDerivativePolicy(ctx, tx, libraryID)
	if err != nil || !typed || scope.PolicyVersion != derivativepolicy.Version {
		if err != nil {
			return err
		}
		return ErrBackgroundPregenerationInvalidInput
	}
	allowed, err := backgroundAllowedV3Variants(policy, profile.Recipes, profile.Formats, true)
	if err != nil {
		return err
	}
	// Every selected recipe and format must contribute an active v3
	// catalogue/browsing output.  A cartesian product is not required: mixed
	// selected recipes may legitimately use the catalogue and browsing format.
	recipes := make(map[string]bool, len(profile.Recipes))
	formats := make(map[string]bool, len(profile.Formats))
	for key := range allowed {
		parts := strings.SplitN(key, "\x00", 2)
		recipes[parts[0]] = true
		formats[parts[1]] = true
	}
	if len(recipes) != len(profile.Recipes) || len(formats) != len(profile.Formats) {
		return ErrBackgroundPregenerationInvalidInput
	}
	return nil
}

func (repository *Repository) BackgroundPregenerationProfile(ctx context.Context, actor BackgroundPregenerationActor, libraryID string) (BackgroundPregenerationProfile, error) {
	if !uuidPattern.MatchString(strings.ToLower(actor.UserID)) || !uuidPattern.MatchString(strings.ToLower(actor.SessionID)) || !uuidPattern.MatchString(libraryID) {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationAccessDenied
	}
	var profile BackgroundPregenerationProfile
	err := repository.pool.QueryRow(ctx, `SELECT profile.generation,profile.mode,profile.recipes,profile.formats,profile.recent_days,profile.recent_limit,profile.lightbox_recent_limit,profile.max_outstanding,profile.max_schedule_per_pass FROM carlina.library_background_pregeneration_current head JOIN carlina.library_background_pregeneration_profiles profile ON profile.profile_id=head.profile_id JOIN carlina.library_memberships membership ON membership.library_id=head.library_id AND membership.user_id=$2::uuid JOIN carlina.sessions session ON session.session_id=$3::uuid AND session.user_id=membership.user_id JOIN carlina.users actor ON actor.user_id=session.user_id JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=head.library_id JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest AND policy.version=3 JOIN carlina.derivative_policy_v3_definitions definition ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest WHERE head.library_id=$1::uuid AND membership.state='active' AND membership.role IN ('owner','manager') AND session.revoked_at IS NULL AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND session.auth_revision=actor.auth_revision AND actor.state='active'`, libraryID, actor.UserID, actor.SessionID).Scan(&profile.Generation, &profile.Mode, &profile.Recipes, &profile.Formats, &profile.RecentDays, &profile.RecentLimit, &profile.LightboxRecentLimit, &profile.MaxOutstanding, &profile.MaxSchedulePerPass)
	if errors.Is(err, pgx.ErrNoRows) {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationAccessDenied
	}
	if err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("read background pregeneration profile: %w", err)
	}
	return profile, nil
}

func (repository *Repository) ReplaceBackgroundPregenerationProfile(ctx context.Context, actor BackgroundPregenerationActor, libraryID string, input BackgroundPregenerationInput) (BackgroundPregenerationProfile, error) {
	if input.ExpectedGeneration < 1 {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationInvalidInput
	}
	profile, err := normalizeBackgroundProfile(input.Profile)
	if err != nil {
		return BackgroundPregenerationProfile{}, err
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("begin background profile: %w", err)
	}
	defer rollback(tx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`, "media.derivative_background_pregeneration:"+libraryID, derivativeSchedulingSeed); err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("lock background profile wake identity: %w", err)
	}
	var currentID string
	var current int64
	err = tx.QueryRow(ctx, `SELECT head.profile_id::text,head.generation FROM carlina.library_background_pregeneration_current head JOIN carlina.library_memberships membership ON membership.library_id=head.library_id AND membership.user_id=$2::uuid JOIN carlina.sessions session ON session.session_id=$3::uuid AND session.user_id=membership.user_id JOIN carlina.users actor ON actor.user_id=session.user_id JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=head.library_id JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest AND policy.version=3 JOIN carlina.derivative_policy_v3_definitions definition ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest WHERE head.library_id=$1::uuid AND membership.state='active' AND membership.role IN ('owner','manager') AND session.revoked_at IS NULL AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND session.auth_revision=actor.auth_revision AND actor.state='active' FOR UPDATE OF head,membership,session,actor,binding,policy,definition`, libraryID, actor.UserID, actor.SessionID).Scan(&currentID, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationAccessDenied
	}
	if err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("lock background profile: %w", err)
	}
	if current != input.ExpectedGeneration {
		return BackgroundPregenerationProfile{}, ErrBackgroundPregenerationConflict
	}
	if profile.Mode == "selected" {
		if err = repository.validateSelectedBackgroundProfile(ctx, tx, libraryID, profile); err != nil {
			return BackgroundPregenerationProfile{}, err
		}
	}
	var auditID int64
	err = tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'derivative_background_pregeneration.changed','library',$3::uuid::text,'success',$4,jsonb_build_object('operation','replace','generation',$5::bigint)) RETURNING event_id`, actor.UserID, actor.SessionID, libraryID, actor.RequestID, current+1).Scan(&auditID)
	if err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("audit background profile: %w", err)
	}
	var profileID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,recipes,formats,recent_days,recent_limit,lightbox_recent_limit,max_outstanding,max_schedule_per_pass,predecessor_profile_id,actor_user_id,actor_session_id,audit_event_id,request_id) VALUES($1::uuid,$2,$3,$4::text[],$5::text[],$6,$7,$8,$9,$10,$11::uuid,$12::uuid,$13::uuid,$14,$15) RETURNING profile_id::text`, libraryID, current+1, profile.Mode, profile.Recipes, profile.Formats, profile.RecentDays, profile.RecentLimit, profile.LightboxRecentLimit, profile.MaxOutstanding, profile.MaxSchedulePerPass, currentID, actor.UserID, actor.SessionID, auditID, actor.RequestID).Scan(&profileID)
	if err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("append background profile: %w", err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_background_pregeneration_current SET profile_id=$2::uuid,generation=$3,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, libraryID, profileID, current+1); err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("advance background profile: %w", err)
	}
	if err = repository.WakeBackgroundPregeneration(ctx, tx, libraryID); err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("wake changed background profile: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return BackgroundPregenerationProfile{}, fmt.Errorf("commit background profile: %w", err)
	}
	profile.Generation = current + 1
	return profile, nil
}

type ReviewPregenerationTarget struct {
	AssetID    string `json:"asset_id"`
	RevisionID string `json:"revision_id"`
	Recipe     string `json:"recipe"`
	Format     string `json:"format"`
}
type ReviewPregenerationInput struct {
	Generation int64                       `json:"generation"`
	Targets    []ReviewPregenerationTarget `json:"targets"`
}
type ReviewPregenerationService interface {
	ReplaceReviewPregeneration(context.Context, string, string, ReviewPregenerationInput) error
	ClearReviewPregeneration(context.Context, string, string, int64) error
}

type reviewResolvedTarget struct {
	target   ReviewPregenerationTarget
	revision derivativeRevision
	scope    derivativePolicyScope
	variant  derivativeVariant
}

func canonicalReviewPregenerationTargets(targets []ReviewPregenerationTarget) ([]ReviewPregenerationTarget, error) {
	canonical := append([]ReviewPregenerationTarget(nil), targets...)
	sort.Slice(canonical, func(i, j int) bool {
		left, right := canonical[i], canonical[j]
		if left.RevisionID != right.RevisionID {
			return left.RevisionID < right.RevisionID
		}
		if left.AssetID != right.AssetID {
			return left.AssetID < right.AssetID
		}
		if left.Recipe != right.Recipe {
			return left.Recipe < right.Recipe
		}
		return left.Format < right.Format
	})
	for index, target := range canonical {
		if !uuidPattern.MatchString(target.AssetID) || !uuidPattern.MatchString(target.RevisionID) || target.Recipe != "lightbox" || !strings.Contains(" jxl avif jpeg ", " "+target.Format+" ") {
			return nil, ErrReviewPregenerationInvalidInput
		}
		if index > 0 {
			prior := canonical[index-1]
			if target.AssetID == prior.AssetID && target.RevisionID == prior.RevisionID && target.Recipe == prior.Recipe && target.Format == prior.Format {
				return nil, ErrReviewPregenerationInvalidInput
			}
		}
	}
	return canonical, nil
}

func (catalog *BrowserCatalog) ReplaceReviewPregeneration(ctx context.Context, userID, sessionID string, input ReviewPregenerationInput) error {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(sessionID) || input.Generation < 1 || len(input.Targets) > 3 {
		return ErrReviewPregenerationInvalidInput
	}
	targets, err := canonicalReviewPregenerationTargets(input.Targets)
	if err != nil {
		return err
	}
	tx, err := catalog.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err = validateReviewSession(ctx, tx, userID, sessionID); err != nil {
		return err
	}
	var prior int64
	priorErr := tx.QueryRow(ctx, `SELECT generation FROM carlina.review_pregeneration_windows WHERE session_id=$1::uuid FOR UPDATE`, sessionID).Scan(&prior)
	if priorErr != nil && !errors.Is(priorErr, pgx.ErrNoRows) {
		return fmt.Errorf("read Review pregeneration generation: %w", priorErr)
	}
	if input.Generation <= prior {
		return ErrReviewPregenerationConflict
	}
	oldCandidates, err := loadReviewPregenerationClaimCandidates(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	resolved := make([]reviewResolvedTarget, 0, len(targets))
	for _, target := range targets {
		candidate, resolveErr := catalog.resolveReviewTarget(ctx, tx, userID, target)
		if errors.Is(resolveErr, ErrDerivativeTargetStale) || errors.Is(resolveErr, ErrSourceAuthorityLost) {
			return ErrReviewPregenerationAccessDenied
		}
		if resolveErr != nil {
			return resolveErr
		}
		resolved = append(resolved, candidate)
	}
	locks := make([]reviewPregenerationCleanupCandidate, 0, len(oldCandidates)+len(resolved))
	locks = append(locks, oldCandidates...)
	for _, target := range resolved {
		locks = append(locks, reviewPregenerationCleanupCandidate{revisionID: target.revision.RevisionID, variantID: target.variant.ID})
	}
	sortReviewPregenerationLocks(locks)
	for index, lock := range locks {
		if index > 0 && lock.revisionID == locks[index-1].revisionID && lock.variantID == locks[index-1].variantID {
			continue
		}
		if err = lockDerivativeSchedulingIdentity(ctx, tx, lock.revisionID, lock.variantID); err != nil {
			return err
		}
	}
	var windowExpiry time.Time
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.review_pregeneration_windows(session_id,generation,expires_at,updated_at) VALUES($1::uuid,$2,clock_timestamp()+interval '10 minutes',clock_timestamp()) ON CONFLICT(session_id) DO UPDATE SET generation=EXCLUDED.generation,expires_at=EXCLUDED.expires_at,updated_at=EXCLUDED.updated_at RETURNING expires_at`, sessionID, input.Generation).Scan(&windowExpiry); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM carlina.review_pregeneration_claims WHERE session_id=$1::uuid`, sessionID); err != nil {
		return err
	}
	for _, target := range resolved {
		if err := catalog.scheduleResolvedReviewTarget(ctx, tx, userID, sessionID, input.Generation, windowExpiry, target); err != nil {
			if errors.Is(err, ErrDerivativeTargetStale) || errors.Is(err, ErrSourceAuthorityLost) {
				return ErrReviewPregenerationAccessDenied
			}
			return err
		}
	}
	for _, candidate := range oldCandidates {
		if err = catalog.reconcileReviewPregenerationDerivative(ctx, tx, candidate); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
func (catalog *BrowserCatalog) ClearReviewPregeneration(ctx context.Context, userID, sessionID string, generation int64) error {
	return catalog.ReplaceReviewPregeneration(ctx, userID, sessionID, ReviewPregenerationInput{Generation: generation})
}
func validateReviewSession(ctx context.Context, tx pgx.Tx, userID, sessionID string) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT TRUE FROM carlina.sessions session JOIN carlina.users actor ON actor.user_id=session.user_id WHERE session.session_id=$1::uuid AND session.user_id=$2::uuid AND session.revoked_at IS NULL AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND session.auth_revision=actor.auth_revision AND actor.state='active' FOR SHARE OF session,actor`, sessionID, userID).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReviewPregenerationAccessDenied
	}
	return err
}
func (catalog *BrowserCatalog) resolveReviewTarget(ctx context.Context, tx pgx.Tx, userID string, target ReviewPregenerationTarget) (reviewResolvedTarget, error) {
	var resolved reviewResolvedTarget
	err := tx.QueryRow(ctx, `SELECT revision.revision_id::text,revision.asset_id::text,revision.library_id::text,asset.focal_revision,binding.binding_id::text,binding.generation,binding.policy_id::text,policy.version,binding.policy_definition_digest,variant.variant_id::text,variant.priority,recipe.recipe_key,format.format_key,variant.generator_contract FROM carlina.asset_revisions revision JOIN carlina.assets asset ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id JOIN carlina.library_memberships membership ON membership.library_id=revision.library_id AND membership.user_id=$3::uuid AND membership.state='active' JOIN carlina.library_derivative_policy_executable_current binding ON binding.library_id=revision.library_id JOIN carlina.derivative_policies policy ON policy.policy_id=binding.policy_id AND policy.definition_digest=binding.policy_definition_digest AND policy.version=3 JOIN carlina.derivative_policy_v3_definitions definition ON definition.policy_id=policy.policy_id AND definition.definition_digest=policy.definition_digest JOIN carlina.derivative_variants variant ON variant.policy_id=policy.policy_id JOIN carlina.derivative_recipes recipe ON recipe.recipe_id=variant.recipe_id JOIN carlina.derivative_formats format ON format.format_id=variant.format_id WHERE revision.revision_id=$1::uuid AND revision.asset_id=$2::uuid AND revision.state='ready' AND asset.current_revision_id=revision.revision_id AND asset.state='active' AND recipe.recipe_key=$5 AND format.format_key=$4`, target.RevisionID, target.AssetID, userID, target.Format, target.Recipe).Scan(&resolved.revision.RevisionID, &resolved.revision.AssetID, &resolved.revision.LibraryID, &resolved.revision.FocalRevision, &resolved.scope.BindingID, &resolved.scope.Generation, &resolved.scope.PolicyID, &resolved.scope.PolicyVersion, &resolved.scope.DefinitionDigest, &resolved.variant.ID, &resolved.variant.Priority, &resolved.variant.RecipeKey, &resolved.variant.FormatKey, &resolved.variant.GeneratorContract)
	if errors.Is(err, pgx.ErrNoRows) {
		return reviewResolvedTarget{}, ErrReviewPregenerationAccessDenied
	}
	if err != nil {
		return reviewResolvedTarget{}, err
	}
	resolved.target = target
	return resolved, nil
}

func (catalog *BrowserCatalog) scheduleResolvedReviewTarget(ctx context.Context, tx pgx.Tx, userID, sessionID string, generation int64, windowExpiry time.Time, resolved reviewResolvedTarget) error {
	if err := requireExecutableDerivativePolicyScope(ctx, tx, resolved.revision.LibraryID, resolved.scope); err != nil {
		return err
	}
	var focalRevision int64
	err := tx.QueryRow(ctx, `
		SELECT asset.focal_revision
		FROM carlina.asset_revisions revision
		JOIN carlina.assets asset
		  ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		JOIN carlina.libraries library ON library.library_id=revision.library_id
		JOIN carlina.stores store ON store.store_id=library.derivative_store_id
		JOIN carlina.library_memberships membership
		  ON membership.library_id=revision.library_id AND membership.user_id=$4::uuid
		WHERE revision.revision_id=$1::uuid AND revision.asset_id=$2::uuid
		  AND revision.library_id=$3::uuid AND revision.state='ready'
		  AND asset.state='active' AND asset.current_revision_id=revision.revision_id
		  AND store.state='active' AND membership.state='active'
		FOR SHARE OF revision,asset,library,store,membership
	`, resolved.revision.RevisionID, resolved.revision.AssetID, resolved.revision.LibraryID, userID).Scan(&focalRevision)
	if errors.Is(err, pgx.ErrNoRows) || focalRevision != resolved.revision.FocalRevision {
		return ErrDerivativeTargetStale
	}
	if err != nil {
		return fmt.Errorf("revalidate Review pregeneration target: %w", err)
	}
	if err := requireCurrentAssetSourceAuthority(ctx, tx, resolved.revision.AssetID, resolved.revision.LibraryID); err != nil {
		return err
	}
	resolved.variant.Priority = derivativePregeneratePriority
	result, err := scheduleDerivativeAttemptResult(ctx, tx, catalog.jobs, resolved.revision, resolved.variant, resolved.scope, 0)
	if err != nil {
		return err
	}
	if result.Created && result.Direct && result.JobID != "" {
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.review_pregeneration_origins(derivative_id,job_id) VALUES($1::uuid,$2::uuid) ON CONFLICT(derivative_id) DO NOTHING`, result.DerivativeID, result.JobID); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.review_pregeneration_claims(session_id,derivative_id,window_generation,expires_at) VALUES($1::uuid,$2::uuid,$3,$4)`, sessionID, result.DerivativeID, generation, windowExpiry)
	return err
}

func loadReviewPregenerationClaimCandidates(ctx context.Context, tx pgx.Tx, sessionID string) ([]reviewPregenerationCleanupCandidate, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT derivative.derivative_id::text, derivative.revision_id::text,
			derivative.variant_id::text
		FROM carlina.review_pregeneration_claims claim
		JOIN carlina.derivatives derivative ON derivative.derivative_id=claim.derivative_id
		WHERE claim.session_id=$1::uuid
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load Review pregeneration claim candidates: %w", err)
	}
	defer rows.Close()
	var candidates []reviewPregenerationCleanupCandidate
	for rows.Next() {
		var candidate reviewPregenerationCleanupCandidate
		if err := rows.Scan(&candidate.derivativeID, &candidate.revisionID, &candidate.variantID); err != nil {
			return nil, fmt.Errorf("scan Review pregeneration claim candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Review pregeneration claim candidates: %w", err)
	}
	return candidates, nil
}

func sortReviewPregenerationLocks(candidates []reviewPregenerationCleanupCandidate) {
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].revisionID != candidates[j].revisionID {
			return candidates[i].revisionID < candidates[j].revisionID
		}
		if candidates[i].variantID != candidates[j].variantID {
			return candidates[i].variantID < candidates[j].variantID
		}
		return candidates[i].derivativeID < candidates[j].derivativeID
	})
}

// CleanupReviewPregeneration is deliberately safe to call from any bounded
// maintenance loop.  It cancels only queued, direct, review-only jobs.
func (catalog *BrowserCatalog) CleanupReviewPregeneration(ctx context.Context, limit int) error {
	if limit < 1 || limit > 256 {
		return ErrReviewPregenerationInvalidInput
	}
	tx, err := catalog.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	rows, err := tx.Query(ctx, `
		WITH candidates AS (
			SELECT claim.derivative_id::text, derivative.revision_id::text,
				derivative.variant_id::text
			FROM carlina.review_pregeneration_claims claim
			JOIN carlina.derivatives derivative ON derivative.derivative_id = claim.derivative_id
			JOIN carlina.sessions session ON session.session_id = claim.session_id
			JOIN carlina.users actor ON actor.user_id=session.user_id
			WHERE claim.expires_at <= clock_timestamp()
			   OR session.revoked_at IS NOT NULL
			   OR session.idle_expires_at <= clock_timestamp()
			   OR session.absolute_expires_at <= clock_timestamp()
			   OR session.auth_revision IS DISTINCT FROM actor.auth_revision
			   OR actor.state<>'active'
			   OR NOT EXISTS (
				 SELECT 1 FROM carlina.asset_revisions revision
				 JOIN carlina.library_memberships membership
				   ON membership.library_id=revision.library_id AND membership.user_id=session.user_id
				 WHERE revision.revision_id=derivative.revision_id AND membership.state='active'
			   )
			UNION
			SELECT origin.derivative_id::text, derivative.revision_id::text,
				derivative.variant_id::text
			FROM carlina.review_pregeneration_origins origin
			JOIN carlina.derivatives derivative ON derivative.derivative_id = origin.derivative_id
			WHERE origin.protected_at IS NULL
			  AND NOT EXISTS (
				SELECT 1
				FROM carlina.review_pregeneration_claims claim
				JOIN carlina.sessions session ON session.session_id = claim.session_id
				JOIN carlina.users actor ON actor.user_id=session.user_id
				WHERE claim.derivative_id = origin.derivative_id
				  AND claim.expires_at > clock_timestamp()
				  AND session.revoked_at IS NULL
				  AND session.idle_expires_at > clock_timestamp()
				  AND session.absolute_expires_at > clock_timestamp()
				  AND session.auth_revision=actor.auth_revision AND actor.state='active'
				  AND EXISTS (
					SELECT 1 FROM carlina.asset_revisions revision
					JOIN carlina.library_memberships membership
					  ON membership.library_id=revision.library_id AND membership.user_id=session.user_id
					WHERE revision.revision_id=derivative.revision_id AND membership.state='active'
				  )
			  )
		)
		SELECT derivative_id, revision_id, variant_id
		FROM candidates
		ORDER BY revision_id, variant_id, derivative_id
		LIMIT $1
	`, limit)
	if err != nil {
		return err
	}
	var candidates []reviewPregenerationCleanupCandidate
	for rows.Next() {
		var candidate reviewPregenerationCleanupCandidate
		if err = rows.Scan(&candidate.derivativeID, &candidate.revisionID, &candidate.variantID); err != nil {
			return err
		}
		candidates = append(candidates, candidate)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, candidate := range candidates {
		if err = catalog.reconcileReviewPregenerationDerivative(ctx, tx, candidate); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

type reviewPregenerationCleanupCandidate struct {
	derivativeID string
	revisionID   string
	variantID    string
}

// reconcileReviewPregenerationDerivative is the only cleanup path for a
// Review origin.  The scheduling identity lock is acquired before any
// origin/derivative/job row locks or final claim inspection.  Schedulers use
// the same lock, so a queued direct attempt cannot be cancelled after an
// ordinary scheduler has adopted it, and a worker that claims first is seen
// as running rather than being interrupted here.
func (catalog *BrowserCatalog) reconcileReviewPregenerationDerivative(ctx context.Context, tx pgx.Tx, candidate reviewPregenerationCleanupCandidate) error {
	if err := lockDerivativeSchedulingIdentity(ctx, tx, candidate.revisionID, candidate.variantID); err != nil {
		return err
	}

	var (
		revisionID, variantID string
		derivativeJobID       sql.NullString
		operationID           sql.NullString
		blobID                sql.NullString
		originJobID           sql.NullString
		protectedAt           sql.NullTime
		queue, kind, state    sql.NullString
	)
	err := tx.QueryRow(ctx, `
		SELECT derivative.revision_id::text, derivative.variant_id::text,
			derivative.job_id::text, derivative.operation_id::text,
			derivative.blob_id::text
		FROM carlina.derivatives derivative
		WHERE derivative.derivative_id = $1::uuid
		FOR UPDATE OF derivative
	`, candidate.derivativeID).Scan(
		&revisionID, &variantID, &derivativeJobID, &operationID, &blobID,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load Review pregeneration cleanup target: %w", err)
	}
	if revisionID != candidate.revisionID || variantID != candidate.variantID {
		return fmt.Errorf("review pregeneration cleanup target changed: %w", ErrConfigurationConflict)
	}
	// Remove only claims that are no longer live.  This happens after the
	// scheduling lock and target-row lock, so a concurrent desired-set writer
	// cannot make this cleanup race the scheduler's direct-job inspection.  It
	// intentionally precedes origin lookup: expired claims can refer to a
	// reused ordinary derivative that has no Review origin at all.
	if _, err = tx.Exec(ctx, `
		DELETE FROM carlina.review_pregeneration_claims claim
		WHERE claim.derivative_id = $1::uuid
		  AND (
			claim.expires_at <= clock_timestamp()
			OR EXISTS (
				SELECT 1 FROM carlina.sessions session
				JOIN carlina.users actor ON actor.user_id=session.user_id
				WHERE session.session_id = claim.session_id
				  AND (session.revoked_at IS NOT NULL
				    OR session.idle_expires_at <= clock_timestamp()
				    OR session.absolute_expires_at <= clock_timestamp()
				    OR session.auth_revision IS DISTINCT FROM actor.auth_revision
				    OR actor.state<>'active'
				    OR NOT EXISTS (
					  SELECT 1 FROM carlina.derivatives derivative
					  JOIN carlina.asset_revisions revision ON revision.revision_id=derivative.revision_id
					  JOIN carlina.library_memberships membership
					    ON membership.library_id=revision.library_id AND membership.user_id=session.user_id
					  WHERE derivative.derivative_id=$1::uuid AND membership.state='active'
					))
			)
		  )
	`, candidate.derivativeID); err != nil {
		return fmt.Errorf("remove expired Review pregeneration claims: %w", err)
	}

	var liveClaim bool
	if err = tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.review_pregeneration_claims claim
			JOIN carlina.sessions session ON session.session_id = claim.session_id
			JOIN carlina.users actor ON actor.user_id=session.user_id
			WHERE claim.derivative_id = $1::uuid
			  AND claim.expires_at > clock_timestamp()
			  AND session.revoked_at IS NULL
			  AND session.idle_expires_at > clock_timestamp()
			  AND session.absolute_expires_at > clock_timestamp()
			  AND session.auth_revision=actor.auth_revision AND actor.state='active'
			  AND EXISTS (
				SELECT 1 FROM carlina.derivatives derivative
				JOIN carlina.asset_revisions revision ON revision.revision_id=derivative.revision_id
				JOIN carlina.library_memberships membership
				  ON membership.library_id=revision.library_id AND membership.user_id=session.user_id
				WHERE derivative.derivative_id=$1::uuid AND membership.state='active'
			  )
		)
	`, candidate.derivativeID).Scan(&liveClaim); err != nil {
		return fmt.Errorf("check live Review pregeneration claims: %w", err)
	}
	if operationID.Valid || blobID.Valid || !derivativeJobID.Valid {
		return nil
	}
	err = tx.QueryRow(ctx, `
		SELECT origin.job_id::text, origin.protected_at
		FROM carlina.review_pregeneration_origins origin
		WHERE origin.derivative_id = $1::uuid
		FOR UPDATE OF origin
	`, candidate.derivativeID).Scan(&originJobID, &protectedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock Review pregeneration origin: %w", err)
	}
	err = tx.QueryRow(ctx, `
		SELECT job.queue, job.kind, job.state
		FROM carlina.jobs job
		WHERE job.job_id = $1::uuid
		FOR UPDATE OF job
	`, derivativeJobID.String).Scan(&queue, &kind, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock Review pregeneration job: %w", err)
	}
	if liveClaim || protectedAt.Valid || !originJobID.Valid || derivativeJobID.String != originJobID.String ||
		!queue.Valid || queue.String != "media" || !kind.Valid || kind.String != "media.derivative" ||
		!state.Valid || state.String != string(jobs.StateQueued) {
		return nil
	}
	if _, err = catalog.jobs.RequestCancellationTx(ctx, tx, derivativeJobID.String); err != nil {
		return fmt.Errorf("cancel orphaned Review pregeneration job: %w", err)
	}
	return nil
}

type derivativeAttemptResult struct {
	DerivativeID, JobID string
	Created, Direct     bool
}
