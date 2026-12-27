package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

const cpuModelRevision = "sha256:3e9eb87df51fda673f6c59a3f9df4283dc208aba10eb0de1c05168eaeb9c7ba6"
const cpuSpaceIdentitySQL = `provider.kind='openclip' AND provider.provider_key='openclip-siglip2-local'
 AND NOT provider.requires_disclosure AND space.space_key='siglip2-b-webli' AND space.version=1
 AND space.model_id='timm/ViT-B-16-SigLIP2' AND space.model_revision='` + cpuModelRevision + `'
 AND space.dimension=768 AND space.native_dimension=768 AND space.adapter_contract='carlina-openclip-v1'
 AND space.input_recipe_key='catalogue' AND space.input_format_key='jpeg'`

// A check of an idle library compares all its photos with the last run, so it
// is rarer than the checks that wait for a batch or a build to finish. Many
// photos that search may not read make it slow. It then waits longer, so that
// checks take at most about a fiftieth of the time.
const (
	busyCheckInterval = 5 * time.Second
	idleCheckInterval = time.Minute
	checkPause        = 50

	changedPhotosLimit = 1000
)

type cpuMaintenanceIntent struct {
	CPUMaintenance
	ActorID                               string
	AllowManaged                          bool
	SourceIDs                             []string
	ProcessingScopeDigest                 string
	ChangedPhotos                         int64
	PendingSince, QuietSince, LastStartAt *time.Time
	NextCheckAt                           time.Time
}

func lockCPUMaintenanceLibraryTx(ctx context.Context, tx pgx.Tx, libraryID string) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
		return err
	}
	var id string
	if err := tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&id); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else {
		return err
	}
}

func readCPUMaintenanceTx(ctx context.Context, tx pgx.Tx, libraryID string, lock bool) (cpuMaintenanceIntent, error) {
	var m cpuMaintenanceIntent
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	err := tx.QueryRow(ctx, `SELECT library_id::text,generation,enabled,state,COALESCE(reason,''),COALESCE(space_id::text,''),COALESCE(current_run_id::text,''),actor_id::text,allow_managed,source_binding_ids::text[],changed_photos,pending_since,quiet_since,last_start_at,next_check_at,COALESCE(processing_scope_digest,'') FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid`+suffix, libraryID).Scan(&m.LibraryID, &m.Generation, &m.Enabled, &m.State, &m.Reason, &m.SpaceID, &m.CurrentRunID, &m.ActorID, &m.AllowManaged, &m.SourceIDs, &m.ChangedPhotos, &m.PendingSince, &m.QuietSince, &m.LastStartAt, &m.NextCheckAt, &m.ProcessingScopeDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return cpuMaintenanceIntent{CPUMaintenance: CPUMaintenance{LibraryID: libraryID, State: "off"}}, nil
	}
	if err == nil && m.Enabled && m.State == "batching" && m.PendingSince != nil && m.QuietSince != nil {
		due := maintenanceReadyAt(*m.PendingSince, *m.QuietSince, m.LastStartAt)
		m.NextUpdateAt = &due
	}
	return m, err
}

func (repository *Repository) GetCPUMaintenance(ctx context.Context, actorID, libraryID string) (CPUMaintenance, error) {
	if !uuidPattern.MatchString(actorID) || !uuidPattern.MatchString(libraryID) {
		return CPUMaintenance{}, ErrInvalidInput
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return CPUMaintenance{}, err
	}
	defer rollback(tx)
	if err := authorizeLibraryManagement(ctx, tx, actorID, libraryID); err != nil {
		return CPUMaintenance{}, err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.libraries WHERE library_id=$1::uuid)`, libraryID).Scan(&exists); err != nil {
		return CPUMaintenance{}, err
	}
	if !exists {
		return CPUMaintenance{}, ErrNotFound
	}
	m, err := readCPUMaintenanceTx(ctx, tx, libraryID, false)
	return m.CPUMaintenance, err
}

func (repository *Repository) SetCPUMaintenance(ctx context.Context, request SetCPUMaintenanceRequest) (CPUMaintenance, error) {
	if !uuidPattern.MatchString(request.ActorID) || !uuidPattern.MatchString(request.LibraryID) || request.ExpectedGeneration < 0 || len(request.RequestID) > 128 || (request.Enabled && !uuidPattern.MatchString(request.FromRunID)) {
		return CPUMaintenance{}, ErrInvalidInput
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return CPUMaintenance{}, err
	}
	defer rollback(tx)
	if err := lockCPUMaintenanceLibraryTx(ctx, tx, request.LibraryID); err != nil {
		return CPUMaintenance{}, err
	}
	if err := authorizeLibraryManagement(ctx, tx, request.ActorID, request.LibraryID); err != nil {
		return CPUMaintenance{}, err
	}
	if request.Enabled {
		var building bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE library_id=$1::uuid AND state='building')`, request.LibraryID).Scan(&building); err != nil {
			return CPUMaintenance{}, err
		}
		if building {
			return CPUMaintenance{}, ErrConflict
		}
		if _, err := lockNewEmbeddingScopeTx(ctx, tx, request.LibraryID); err != nil {
			return CPUMaintenance{}, err
		}
	}
	m, err := readCPUMaintenanceTx(ctx, tx, request.LibraryID, true)
	if err != nil {
		return CPUMaintenance{}, err
	}
	if m.Generation != request.ExpectedGeneration {
		return CPUMaintenance{}, ErrConflict
	}
	if !request.Enabled {
		if m.Generation == 0 {
			_, err = tx.Exec(ctx, `INSERT INTO carlina.embedding_cpu_maintenance(library_id,generation,enabled,actor_id,state,reason) VALUES($1::uuid,1,false,$2::uuid,'paused','user_paused')`, request.LibraryID, request.ActorID)
		} else {
			err = pauseCPUMaintenanceTx(ctx, tx, request.LibraryID, "user_paused", "")
			// Explicit CAS writes advance even when already paused.
			if !m.Enabled && err == nil {
				_, err = tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET generation=generation+1,reason='user_paused',updated_at=clock_timestamp() WHERE library_id=$1::uuid`, request.LibraryID)
			}
		}
		if err != nil {
			return CPUMaintenance{}, err
		}
	} else {
		var spaceID, providerState, spaceState string
		var allowManaged, canonical bool
		err = tx.QueryRow(ctx, `SELECT run.space_id::text,run.allow_managed,(`+cpuSpaceIdentitySQL+`),provider.state,space.state
 FROM carlina.library_embedding_bindings binding JOIN carlina.embedding_runs run ON run.run_id=binding.run_id
 JOIN carlina.embedding_spaces space ON space.space_id=run.space_id JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id
 WHERE binding.library_id=$1::uuid AND run.run_id=$2::uuid AND run.state IN ('ready','ready_partial')`, request.LibraryID, request.FromRunID).Scan(&spaceID, &allowManaged, &canonical, &providerState, &spaceState)
		if errors.Is(err, pgx.ErrNoRows) {
			return CPUMaintenance{}, ErrConflict
		}
		if err != nil {
			return CPUMaintenance{}, err
		}
		if !canonical || providerState == "disabled" || spaceState == "retired" {
			return CPUMaintenance{}, ErrConflict
		}
		if providerState != "active" || spaceState != "active" {
			return CPUMaintenance{}, ErrEmbeddingUnavailable
		}
		rows, err := tx.Query(ctx, `SELECT source_binding_id::text FROM carlina.embedding_run_source_scopes WHERE run_id=$1::uuid ORDER BY source_binding_id LIMIT 257`, request.FromRunID)
		if err != nil {
			return CPUMaintenance{}, err
		}
		ids := make([]string, 0)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return CPUMaintenance{}, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return CPUMaintenance{}, err
		}
		if len(ids) > 256 {
			return CPUMaintenance{}, ErrConflict
		}
		sourceScopes, err := captureEmbeddingSourcesTx(ctx, tx, CreateRunRequest{LibraryID: request.LibraryID, CreatedBy: request.ActorID, SpaceID: spaceID, AllowManaged: allowManaged, SourceBindingIDs: ids}, false)
		if err != nil {
			return CPUMaintenance{}, err
		}
		processingDigest, err := cpuProcessingScopeDigest(sourceScopes)
		if err != nil {
			return CPUMaintenance{}, err
		}
		// Provider authority follows all enrolled source locks.
		var stillCanonical bool
		if err := tx.QueryRow(ctx, `SELECT (`+cpuSpaceIdentitySQL+`) AND provider.state='active' AND space.state='active' FROM carlina.embedding_spaces space JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id WHERE space.space_id=$1::uuid FOR SHARE OF provider,space`, spaceID).Scan(&stillCanonical); err != nil {
			return CPUMaintenance{}, err
		}
		if !stillCanonical {
			return CPUMaintenance{}, ErrConflict
		}
		if m.Enabled {
			if err := pauseCPUMaintenanceTx(ctx, tx, request.LibraryID, "user_paused", ""); err != nil {
				return CPUMaintenance{}, err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO carlina.embedding_cpu_maintenance(library_id,generation,enabled,actor_id,space_id,allow_managed,source_binding_ids,state,pending_since,quiet_since,next_check_at,processing_scope_digest)
 VALUES($1::uuid,$2,true,$3::uuid,$4::uuid,$5,$6::uuid[],'batching',clock_timestamp(),clock_timestamp(),clock_timestamp(),$7::character(64))
 ON CONFLICT(library_id) DO UPDATE SET generation=$2,enabled=true,actor_id=$3::uuid,space_id=$4::uuid,allow_managed=$5,source_binding_ids=$6::uuid[],state='batching',reason=NULL,current_run_id=NULL,changed_photos=0,pending_since=EXCLUDED.pending_since,quiet_since=EXCLUDED.quiet_since,next_check_at=EXCLUDED.next_check_at,processing_scope_digest=EXCLUDED.processing_scope_digest,updated_at=clock_timestamp()`, request.LibraryID, m.Generation+1, request.ActorID, spaceID, allowManaged, ids, processingDigest)
		if err != nil {
			return CPUMaintenance{}, err
		}
	}
	result, err := readCPUMaintenanceTx(ctx, tx, request.LibraryID, false)
	if err != nil {
		return CPUMaintenance{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CPUMaintenance{}, err
	}
	return result.CPUMaintenance, nil
}

// pauseCPUMaintenanceTx is called only after installation/library and intent
// locks. Explicit commands roll the pause back if their own guards fail.
func pauseCPUMaintenanceTx(ctx context.Context, tx pgx.Tx, libraryID, reason, onlyRunID string) error {
	m, err := readCPUMaintenanceTx(ctx, tx, libraryID, true)
	if err != nil {
		return err
	}
	if !m.Enabled || (onlyRunID != "" && m.CurrentRunID != onlyRunID) {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET enabled=false,generation=generation+1,state='paused',reason=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, libraryID, reason); err != nil {
		return err
	}
	if m.CurrentRunID == "" {
		return nil
	}
	run, err := lockManagedRun(ctx, tx, m.CurrentRunID)
	if err != nil {
		return err
	}
	// Consume the one-shot flag even for a ready run. A recovery SELECT with
	// an older intent snapshot must recheck this changed run tuple after waiting.
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_runs SET activate_when_ready=false,updated_at=clock_timestamp() WHERE run_id=$1::uuid AND maintenance_generation IS NOT NULL AND activate_when_ready`, run.ID); err != nil {
		return err
	}
	if run.State != RunBuilding {
		return nil
	}
	return cancelMaintenanceRunTx(ctx, tx, run)
}

func cancelMaintenanceRunTx(ctx context.Context, tx pgx.Tx, run managedRun) error {
	cancelled, err := cancelRunWork(ctx, tx, run.ID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.embedding_runs SET state='cancelled',generation_token=gen_random_uuid(),activate_when_ready=false,skipped_items=skipped_items+$2,finished_at=COALESCE(finished_at,clock_timestamp()),updated_at=clock_timestamp() WHERE run_id=$1::uuid AND state='building'`, run.ID, cancelled)
	return err
}

// The derivative-policy prelock already holds installation/library/binding.
func lockCPUMaintenanceRunTx(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	var generation *int64
	var libraryID string
	if err := tx.QueryRow(ctx, `SELECT library_id::text,maintenance_generation FROM carlina.embedding_runs WHERE run_id=$1::uuid`, runID).Scan(&libraryID, &generation); err != nil {
		return false, err
	}
	if generation == nil {
		return true, nil
	}
	var current bool
	err := tx.QueryRow(ctx, `SELECT enabled AND generation=$2 AND current_run_id=$3::uuid FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid FOR SHARE`, libraryID, *generation, runID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return current, err
}

// noticeChange asks for another run. Further changes move only the quiet time,
// so a long import is indexed while it is still going on.
func (m *cpuMaintenanceIntent) noticeChange(now time.Time) {
	if m.PendingSince == nil {
		m.PendingSince = &now
	}
	m.QuietSince = &now
}

// countChangedPhotosTx counts the photos that a new run would add to run runID
// or leave out. A photo that the run tried and could not index is not a change,
// so it cannot start a run again and again, unless its picture or its source
// is another one since. After a change of the preview policy every photo counts.
//
// The first part compares two tables. Whether a photo may be read takes about
// ten, so LIMIT 1 makes PostgreSQL ask that for one found photo at a time; it
// would otherwise work it out for the whole library. Above changedPhotosLimit
// the exact number does not matter.
func countChangedPhotosTx(ctx context.Context, tx pgx.Tx, libraryID, runID string, scope embeddingPolicyScope) (int64, error) {
	var count int64
	err := tx.QueryRow(ctx, `WITH unknown AS MATERIALIZED (
 SELECT photo.asset_id FROM carlina.assets photo WHERE photo.library_id=$2::uuid AND photo.state='active'
 AND NOT EXISTS(SELECT 1 FROM carlina.embedding_run_items item JOIN carlina.embedding_runs run ON run.run_id=item.run_id
  WHERE item.run_id=$1::uuid AND item.asset_id=photo.asset_id AND item.revision_id=photo.current_revision_id
  AND item.source_attachment_generation=photo.source_attachment_generation
  AND run.derivative_policy_binding_id=$3::uuid AND run.derivative_policy_binding_generation=$4))
 SELECT (SELECT count(*) FROM (SELECT FROM unknown CROSS JOIN LATERAL (
  SELECT `+embeddingRunTargetsSQL+` AND asset.asset_id=unknown.asset_id LIMIT 1) target LIMIT $5) targets)
 + (SELECT count(*) FROM carlina.assets photo JOIN carlina.embedding_run_items item ON item.asset_id=photo.asset_id
  WHERE photo.library_id=$2::uuid AND photo.state<>'active' AND item.run_id=$1::uuid)`,
		runID, libraryID, scope.BindingID, scope.Generation, changedPhotosLimit).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count photos changed since the last search index: %w", err)
	}
	return count, nil
}

func maintenanceReadyAt(pending, quiet time.Time, lastStart *time.Time) time.Time {
	due := quiet.Add(30 * time.Second)
	if maximum := pending.Add(5 * time.Minute); maximum.Before(due) {
		due = maximum
	}
	if lastStart != nil {
		if minimum := lastStart.Add(5 * time.Minute); minimum.After(due) {
			due = minimum
		}
	}
	return due
}

func (repository *Repository) ReconcileCPUMaintenance(ctx context.Context, limit int) (int, error) {
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 100 {
		return 0, ErrInvalidInput
	}
	if err := repository.cleanupEmbeddingHistory(ctx, limit); err != nil {
		return 0, err
	}
	rows, err := repository.pool.Query(ctx, `SELECT library_id::text FROM carlina.embedding_cpu_maintenance WHERE enabled AND next_check_at<=clock_timestamp() ORDER BY next_check_at,library_id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, id := range ids {
		checked, err := repository.reconcileCPULibrary(ctx, id)
		if err != nil {
			return count, fmt.Errorf("reconcile CPU maintenance: %w", err)
		}
		if checked {
			count++
		}
	}
	return count, nil
}

func (repository *Repository) reconcileCPULibrary(ctx context.Context, libraryID string) (bool, error) {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	if err := lockCPUMaintenanceLibraryTx(ctx, tx, libraryID); err != nil {
		return false, err
	}
	// Lock the executable binding before intent, but unavailable/stale policies
	// must still allow safe bookkeeping and cancellation.
	scope, scopeErr := lockNewEmbeddingScopeTx(ctx, tx, libraryID)
	if scopeErr != nil && !errors.Is(scopeErr, ErrConflict) && !errors.Is(scopeErr, ErrRunFenced) {
		return false, scopeErr
	}
	m, err := readCPUMaintenanceTx(ctx, tx, libraryID, true)
	if err != nil {
		return false, err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return false, err
	}
	if !m.Enabled || m.NextCheckAt.After(now) {
		return false, nil
	}
	finish := func() (bool, error) {
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
		return true, nil
	}
	pause := func(reason string) (bool, error) {
		if err := pauseCPUMaintenanceTx(ctx, tx, libraryID, reason, ""); err != nil {
			return false, err
		}
		return finish()
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET next_check_at=$2,updated_at=$3 WHERE library_id=$1::uuid`, libraryID, now.Add(busyCheckInterval), now); err != nil {
		return false, err
	}
	if err := authorizeLibraryManagement(ctx, tx, m.ActorID, libraryID); errors.Is(err, ErrForbidden) {
		return pause("authorization_lost")
	} else if err != nil {
		return false, err
	}
	var activeSpace string
	err = tx.QueryRow(ctx, `SELECT space_id::text FROM carlina.library_embedding_bindings WHERE library_id=$1::uuid`, libraryID).Scan(&activeSpace)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && activeSpace != m.SpaceID {
		return pause("index_changed")
	}
	if err != nil {
		return false, err
	}
	request := CreateRunRequest{LibraryID: libraryID, SpaceID: m.SpaceID, CreatedBy: m.ActorID, AllowManaged: m.AllowManaged, SourceBindingIDs: m.SourceIDs, ActivateWhenReady: true, RequestID: "cpu-maintenance"}
	sourceScopes, err := captureEmbeddingSourcesTx(ctx, tx, request, false)
	if errors.Is(err, ErrForbidden) || errors.Is(err, ErrConflict) {
		return pause("source_changed")
	} else if err != nil {
		return false, err
	}
	processingDigest, err := cpuProcessingScopeDigest(sourceScopes)
	if err != nil {
		return false, err
	}
	if processingDigest != m.ProcessingScopeDigest {
		m.noticeChange(now)
		if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET pending_since=$2,quiet_since=$3,processing_scope_digest=$4::character(64) WHERE library_id=$1::uuid`, libraryID, m.PendingSince, m.QuietSince, processingDigest); err != nil {
			return false, err
		}
	}
	var canonical bool
	var providerState, spaceState string
	err = tx.QueryRow(ctx, `SELECT (`+cpuSpaceIdentitySQL+`),provider.state,space.state FROM carlina.embedding_spaces space JOIN carlina.embedding_provider_profiles provider ON provider.provider_id=space.provider_id WHERE space.space_id=$1::uuid FOR SHARE OF provider,space`, m.SpaceID).Scan(&canonical, &providerState, &spaceState)
	if errors.Is(err, pgx.ErrNoRows) {
		return pause("index_changed")
	}
	if err != nil {
		return false, err
	}
	if !canonical || providerState == "disabled" || spaceState == "retired" {
		return pause("index_changed")
	}
	if m.CurrentRunID != "" {
		var state RunState
		if err := tx.QueryRow(ctx, `SELECT state FROM carlina.embedding_runs WHERE run_id=$1::uuid`, m.CurrentRunID).Scan(&state); err != nil {
			return false, err
		}
		if state == RunFailed {
			return pause("build_failed")
		}
		if state == RunCancelled {
			return pause("build_cancelled")
		}
	}
	if scopeErr != nil || providerState != "active" || spaceState != "active" {
		_, err = tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET state='waiting',reason='provider_unavailable' WHERE library_id=$1::uuid`, libraryID)
		if err != nil {
			return false, err
		}
		return finish()
	}
	var building bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE library_id=$1::uuid AND state='building')`, libraryID).Scan(&building); err != nil {
		return false, err
	}
	// A run lists its photos when it starts. What changed after that is counted
	// once it has finished.
	var checkTook time.Duration
	if !building && m.CurrentRunID != "" {
		started := time.Now()
		changed, err := countChangedPhotosTx(ctx, tx, libraryID, m.CurrentRunID, scope)
		if err != nil {
			return false, err
		}
		if changed != m.ChangedPhotos {
			if changed > 0 {
				m.noticeChange(now)
			}
			m.ChangedPhotos = changed
		}
		checkTook = time.Since(started)
	}
	state := "watching"
	nextCheck := now.Add(max(idleCheckInterval, checkPause*checkTook))
	if building {
		state = "building"
	} else if m.PendingSince != nil {
		state = "batching"
	}
	if state != "watching" {
		nextCheck = now.Add(max(busyCheckInterval, checkPause*checkTook))
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET state=$2,reason=NULL,changed_photos=$3,pending_since=$4,quiet_since=$5,next_check_at=$6 WHERE library_id=$1::uuid`, libraryID, state, m.ChangedPhotos, m.PendingSince, m.QuietSince, nextCheck); err != nil {
		return false, err
	}
	// Finish owned retirement backlog before admitting another automatic build.
	// A just-completed third ready run may await this enabled reconciliation;
	// paused intents remain inert and re-enable cannot skip the backlog.
	if err := repository.retireCPUMaintenanceHistoryTx(ctx, tx, m); err != nil {
		return false, err
	}
	var retiring bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.embedding_runs WHERE library_id=$1::uuid AND maintenance_generation IS NOT NULL AND state='purging')`, libraryID).Scan(&retiring); err != nil {
		return false, err
	}
	if !building && !retiring && m.PendingSince != nil && !now.Before(maintenanceReadyAt(*m.PendingSince, *m.QuietSince, m.LastStartAt)) {
		runID, err := repository.createRunTx(ctx, tx, request, &m.Generation)
		if errors.Is(err, ErrEmbeddingUnavailable) {
			return finish()
		}
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE carlina.embedding_cpu_maintenance SET current_run_id=$2::uuid,changed_photos=0,pending_since=NULL,quiet_since=NULL,last_start_at=$3,state='building',reason=NULL WHERE library_id=$1::uuid`, libraryID, runID, now); err != nil {
			return false, err
		}
	}
	return finish()
}

func (repository *Repository) retireCPUMaintenanceHistoryTx(ctx context.Context, tx pgx.Tx, m cpuMaintenanceIntent) error {
	rows, err := tx.Query(ctx, `WITH ready AS(
 SELECT run.run_id,row_number() OVER(ORDER BY (binding.run_id IS NOT NULL) DESC,run.generation DESC) ordinal
 FROM carlina.embedding_runs run LEFT JOIN carlina.library_embedding_bindings binding ON binding.run_id=run.run_id
 WHERE run.library_id=$1::uuid AND run.maintenance_generation IS NOT NULL AND run.state IN('ready','ready_partial'))
 SELECT run.run_id::text FROM carlina.embedding_runs run LEFT JOIN ready ON ready.run_id=run.run_id
 WHERE run.library_id=$1::uuid AND run.maintenance_generation IS NOT NULL
 AND ((run.state IN('ready','ready_partial') AND ready.ordinal>2) OR run.state IN('failed','cancelled'))
 AND run.run_id IS DISTINCT FROM NULLIF($2,'')::uuid
 AND NOT EXISTS(SELECT 1 FROM carlina.library_embedding_bindings binding WHERE binding.run_id=run.run_id)
 ORDER BY run.generation LIMIT 10`, m.LibraryID, m.CurrentRunID)
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := repository.purgeRunTx(ctx, tx, m.ActorID, id, "cpu-maintenance-retention", true); err != nil {
			return err
		}
	}
	return nil
}

// Manual lifecycle cancellation must also work after a policy is deactivated.
func lockCPULifecycleTx(ctx context.Context, tx pgx.Tx, runID string) error {
	var libraryID string
	if err := tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.embedding_runs WHERE run_id=$1::uuid`, runID).Scan(&libraryID); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if err := lockCPUMaintenanceLibraryTx(ctx, tx, libraryID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM carlina.embedding_cpu_maintenance WHERE library_id=$1::uuid FOR UPDATE`, libraryID)
	return err
}

// Only the four safe immutable processing-witness fields enter this digest.
// Stable struct JSON and source-ID order make idle comparisons deterministic.
func cpuProcessingScopeDigest(scopes []embeddingSourceScope) (string, error) {
	snapshots := make([]source.ProcessingSelectionSnapshot, 0, len(scopes))
	for _, scope := range scopes {
		snapshots = append(snapshots, scope.Processing)
	}
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].SourceBindingID < snapshots[j].SourceBindingID })
	encoded, err := json.Marshal(snapshots)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}
