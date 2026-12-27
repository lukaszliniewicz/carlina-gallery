package source

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

type localScanStep struct {
	ScanID                   string
	SourceBindingID          string
	AuthorityRevision        int64
	SelectionPolicyID        string
	SelectionGeneration      int64
	SelectionDigest          string
	Selection                *CompiledSelection
	LibraryID                string
	RootID                   string
	LocalRootPath            string
	RootFingerprint          string
	RootDirectoryFingerprint string
	Directory                string
	PendingPaths             []string
	ProcessedPaths           []string
	Directories              int
	Objects                  int
	Ignored                  int
	LeaseToken               string
	ActorUserID              string
	ActorSessionID           string
	RequestID                string
	Scheduled                bool
	ScheduledJobID           string
	ScheduledWorker          string
	ScheduledLease           string
	Generation               int64
	Interval                 time.Duration
	CompletedScan            *Scan
}

// localSelectionPath converts a configured-root-relative inventory path to
// the immutable selected-descendant-relative path consumed by local selection
// policies. Inventory and delivery retain the configured-root-relative path;
// policy authors see their selected folder as '/'.
func localSelectionPath(selectedRoot, inventoryPath string) (string, error) {
	return localPathRelativeTo(selectedRoot, inventoryPath)
}

func (repository *Repository) bindingProvider(ctx context.Context, bindingID string) (kind, grantID string,
	grantRevision int64, err error,
) {
	if !uuidPattern.MatchString(bindingID) {
		return "", "", 0, ErrInvalidInput
	}
	err = repository.pool.QueryRow(ctx, `
		SELECT binding.kind, COALESCE(source_grant.source_grant_id::text, ''), COALESCE(source_grant.grant_revision, 0)
		FROM carlina.source_bindings AS binding
		LEFT JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		WHERE binding.source_binding_id = $1::uuid
	`, bindingID).Scan(&kind, &grantID, &grantRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, ErrNotFound
	}
	if err != nil {
		return "", "", 0, fmt.Errorf("load source binding provider: %w", err)
	}
	return kind, grantID, grantRevision, nil
}

func (repository *Repository) resolveDAVScheduledTarget(ctx context.Context, target ScheduledReconcile) (ScheduledReconcile, error) {
	if strings.TrimSpace(target.SourceBindingID) == "" || target.AuthorityRevision < 1 {
		return ScheduledReconcile{}, ErrInvalidInput
	}
	var grantID string
	var grantRevision int64
	err := repository.pool.QueryRow(ctx, `
		SELECT source_grant.source_grant_id::text, source_grant.grant_revision
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = binding.nextcloud_source_grant_id
		WHERE binding.source_binding_id = $1::uuid AND binding.kind = 'nextcloud_dav'
		  AND binding.authority_revision = $2 AND binding.state IN ('active', 'inaccessible')
	`, target.SourceBindingID, target.AuthorityRevision).Scan(&grantID, &grantRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScheduledReconcile{}, ErrNotFound
	}
	if err != nil {
		return ScheduledReconcile{}, fmt.Errorf("resolve generic DAV reconciliation target: %w", err)
	}
	return ScheduledReconcile{GrantID: grantID, GrantRevision: grantRevision, Generation: target.Generation,
		IntervalSeconds: target.IntervalSeconds}, nil
}

func (repository *Repository) acquireLocalStep(ctx context.Context, session identity.Session,
	bindingID, requestID string,
) (localScanStep, error) {
	if !uuidPattern.MatchString(bindingID) {
		return localScanStep{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return localScanStep{}, fmt.Errorf("begin local source scan: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return localScanStep{}, err
	}
	step, err := repository.loadLocalScanAuthority(ctx, transaction, bindingID, session.User.ID, false, ScheduledReconcile{}, jobs.Lease{})
	if err != nil {
		return localScanStep{}, err
	}
	step.ActorUserID, step.ActorSessionID, step.RequestID = session.User.ID, session.ID, requestID
	if err := repository.requireNoActivePreparation(ctx, transaction, step.SourceBindingID); err != nil {
		return localScanStep{}, err
	}
	return repository.acquireLocalLease(ctx, transaction, step, "")
}

func (repository *Repository) acquireScheduledLocalStep(ctx context.Context, lease jobs.Lease,
	target ScheduledReconcile,
) (localScanStep, error) {
	if !validScheduledReconcile(lease, target) || strings.TrimSpace(target.SourceBindingID) == "" ||
		target.AuthorityRevision < 1 || strings.TrimSpace(target.GrantID) != "" {
		return localScanStep{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return localScanStep{}, fmt.Errorf("begin scheduled local source scan: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	step, err := repository.loadLocalScanAuthority(ctx, transaction, target.SourceBindingID, "", true, target, lease)
	if err != nil {
		return localScanStep{}, err
	}
	step.Scheduled, step.ScheduledJobID, step.ScheduledWorker, step.ScheduledLease = true, lease.JobID, lease.WorkerID, lease.Token
	step.Generation, step.Interval = target.Generation, time.Duration(target.IntervalSeconds)*time.Second

	var completed Scan
	var completedAt *time.Time
	err = transaction.QueryRow(ctx, `
		SELECT scan_id::text, state, cardinality(pending_paths), directories_processed,
			objects_seen, ignored_seen, created_at, updated_at, completed_at, failure_code
		FROM carlina.source_scans
		WHERE source_binding_id = $1::uuid AND reconcile_job_id = $2::uuid
		FOR UPDATE
	`, step.SourceBindingID, lease.JobID).Scan(&completed.ID, &completed.State, &completed.PendingDirectories,
		&completed.DirectoriesProcessed, &completed.ObjectsSeen, &completed.IgnoredSeen,
		&completed.CreatedAt, &completed.UpdatedAt, &completedAt, &completed.FailureCode)
	if err == nil {
		completed.SourceBindingID = step.SourceBindingID
		completed.CompletedAt = completedAt
		if completed.State == "completed" {
			step.CompletedScan = &completed
			if err := transaction.Commit(ctx); err != nil {
				return localScanStep{}, fmt.Errorf("commit completed scheduled local source scan: %w", err)
			}
			return step, nil
		}
		if completed.State != "running" {
			return localScanStep{}, ErrConflict
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return localScanStep{}, fmt.Errorf("load scheduled local source scan: %w", err)
	}
	if err := repository.requireNoActivePreparation(ctx, transaction, step.SourceBindingID); err != nil {
		return localScanStep{}, err
	}
	return repository.acquireLocalLease(ctx, transaction, step, lease.JobID)
}

func (repository *Repository) loadLocalScanAuthority(ctx context.Context, transaction pgx.Tx,
	bindingID, actorUserID string, scheduled bool, target ScheduledReconcile, lease jobs.Lease,
) (localScanStep, error) {
	var step localScanStep
	var role string
	if scheduled {
		err := transaction.QueryRow(ctx, `
			SELECT binding.source_binding_id::text, binding.authority_revision,
				binding.library_id::text, binding.root_reference, binding.local_root_path, binding.root_fingerprint,
				binding.local_root_directory_fingerprint,
				binding.selection_generation, policy.policy_id::text, policy.definition_digest,
				binding.created_by::text, membership.role
			FROM carlina.source_bindings AS binding
			JOIN carlina.source_selection_policies AS policy
			  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
			JOIN carlina.users AS creator ON creator.user_id = binding.created_by
			JOIN carlina.library_memberships AS membership
			  ON membership.library_id = binding.library_id AND membership.user_id = binding.created_by
			JOIN carlina.jobs AS job ON job.job_id = binding.reconcile_job_id
			WHERE binding.source_binding_id = $1::uuid AND binding.kind = 'local_readonly'
			  AND binding.runtime_available
			  AND binding.authority_revision = $2 AND binding.reconcile_generation = $3
			  AND binding.reconcile_job_id = $4::uuid AND binding.state = 'active'
			  AND creator.state = 'active' AND membership.state = 'active'
			  AND job.queue = 'source' AND job.kind = 'source.reconcile' AND job.state = 'running'
			  AND job.lease_owner = $5 AND job.lease_token = $6::uuid
			  AND job.lease_expires_at > clock_timestamp() AND job.cancel_requested_at IS NULL
			FOR UPDATE OF binding, policy, creator, membership, job
		`, bindingID, target.AuthorityRevision, target.Generation, lease.JobID, lease.WorkerID, lease.Token).Scan(
			&step.SourceBindingID, &step.AuthorityRevision, &step.LibraryID, &step.RootID, &step.LocalRootPath, &step.RootFingerprint,
			&step.RootDirectoryFingerprint,
			&step.SelectionGeneration, &step.SelectionPolicyID, &step.SelectionDigest, &step.ActorUserID, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			return localScanStep{}, ErrNotFound
		}
		if err != nil {
			return localScanStep{}, fmt.Errorf("authorize scheduled local source scan: %w", err)
		}
	} else {
		err := transaction.QueryRow(ctx, `
			SELECT binding.source_binding_id::text, binding.authority_revision,
				binding.library_id::text, binding.root_reference, binding.local_root_path, binding.root_fingerprint,
				binding.local_root_directory_fingerprint,
				binding.selection_generation, policy.policy_id::text, policy.definition_digest,
				membership.role
			FROM carlina.source_bindings AS binding
			JOIN carlina.source_selection_policies AS policy
			  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
			JOIN carlina.library_memberships AS membership
			  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
			JOIN carlina.users AS creator ON creator.user_id = binding.created_by
			JOIN carlina.library_memberships AS creator_membership
			  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
			WHERE binding.source_binding_id = $1::uuid AND binding.kind = 'local_readonly'
			  AND binding.state = 'active' AND binding.runtime_available AND membership.state = 'active'
			  AND creator.state = 'active' AND creator_membership.state = 'active'
			  AND creator_membership.role IN ('owner', 'manager', 'contributor')
			FOR UPDATE OF binding, policy, membership, creator, creator_membership
		`, bindingID, actorUserID).Scan(&step.SourceBindingID, &step.AuthorityRevision, &step.LibraryID,
			&step.RootID, &step.LocalRootPath, &step.RootFingerprint, &step.RootDirectoryFingerprint, &step.SelectionGeneration, &step.SelectionPolicyID,
			&step.SelectionDigest, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			return localScanStep{}, ErrForbidden
		}
		if err != nil {
			return localScanStep{}, fmt.Errorf("authorize local source scan: %w", err)
		}
		step.ActorUserID = actorUserID
	}
	if !roleMayContribute(role) || len(step.RootFingerprint) != 64 || !qualifiedLocalDirectoryFingerprint(step.RootDirectoryFingerprint) {
		return localScanStep{}, ErrForbidden
	}
	if canonicalPath, err := NormalizeLocalSourcePath(step.LocalRootPath); err != nil || canonicalPath != step.LocalRootPath {
		return localScanStep{}, ErrConflict
	}
	policy, err := loadSelectionPolicy(ctx, transaction, step.SourceBindingID, step.SelectionPolicyID)
	if err != nil {
		return localScanStep{}, err
	}
	step.Selection, err = compileStoredSelection(policy)
	if err != nil || step.Selection.Digest() != step.SelectionDigest {
		return localScanStep{}, ErrConflict
	}
	return step, nil
}

func (repository *Repository) acquireLocalLease(ctx context.Context, transaction pgx.Tx, step localScanStep,
	scheduledJobID string,
) (localScanStep, error) {
	now := repository.now().UTC()
	var leaseToken *string
	var leaseExpires *time.Time
	err := transaction.QueryRow(ctx, `
		SELECT scan_id::text, pending_paths, processed_paths, directories_processed, objects_seen, ignored_seen,
			lease_token::text, lease_expires_at
		FROM carlina.source_scans
		WHERE source_binding_id = $1::uuid AND state = 'running'
		FOR UPDATE
	`, step.SourceBindingID).Scan(&step.ScanID, &step.PendingPaths, &step.ProcessedPaths, &step.Directories,
		&step.Objects, &step.Ignored, &leaseToken, &leaseExpires)
	if errors.Is(err, pgx.ErrNoRows) {
		step.PendingPaths, step.ProcessedPaths = []string{step.LocalRootPath}, []string{}
		err = transaction.QueryRow(ctx, `
			INSERT INTO carlina.source_scans (
				source_binding_id, authority_revision, pending_paths, processed_paths, started_by, reconcile_job_id
			) VALUES ($1::uuid, $2, $3::text[], ARRAY[]::text[], $4::uuid, NULLIF($5, '')::uuid)
			RETURNING scan_id::text
		`, step.SourceBindingID, step.AuthorityRevision, step.PendingPaths, step.ActorUserID, scheduledJobID).Scan(&step.ScanID)
		if err != nil {
			return localScanStep{}, fmt.Errorf("start local source scan: %w", err)
		}
	} else if err != nil {
		return localScanStep{}, fmt.Errorf("resume local source scan: %w", err)
	} else if leaseToken != nil && leaseExpires != nil && leaseExpires.After(now) {
		return localScanStep{}, ErrBusy
	}
	if len(step.PendingPaths) == 0 {
		return localScanStep{}, ErrConflict
	}
	step.Directory = step.PendingPaths[0]
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&step.LeaseToken); err != nil {
		return localScanStep{}, fmt.Errorf("allocate local source scan lease: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET lease_token = $2::uuid, lease_expires_at = $3, updated_at = $4,
			reconcile_job_id = COALESCE(NULLIF($5, '')::uuid, reconcile_job_id)
		WHERE scan_id = $1::uuid AND state = 'running'
	`, step.ScanID, step.LeaseToken, now.Add(scanLeaseDuration), now, scheduledJobID)
	if err != nil {
		return localScanStep{}, fmt.Errorf("lease local source scan: %w", err)
	}
	if command.RowsAffected() != 1 {
		return localScanStep{}, ErrBusy
	}
	if err := transaction.Commit(ctx); err != nil {
		return localScanStep{}, fmt.Errorf("commit local source scan lease: %w", err)
	}
	return step, nil
}

func (repository *Repository) applyLocalStep(ctx context.Context, step localScanStep, entries []discoveredObject,
) (Scan, error) {
	if step.Selection == nil || len(entries) > maximumLocalEntries {
		return Scan{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Scan{}, fmt.Errorf("begin local source reconciliation: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if !step.Scheduled {
		if err := repository.validateSession(ctx, transaction, identity.Session{
			ID: step.ActorSessionID, User: identity.User{ID: step.ActorUserID},
		}); err != nil {
			return Scan{}, err
		}
	}
	var pending, processed []string
	var directories, objectsSeen, ignoredSeen int
	err = transaction.QueryRow(ctx, `
		SELECT scan.pending_paths, scan.processed_paths, scan.directories_processed, scan.objects_seen, scan.ignored_seen
		FROM carlina.source_scans AS scan
		JOIN carlina.source_bindings AS binding ON binding.source_binding_id = scan.source_binding_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.users AS actor ON actor.user_id = $8::uuid
		JOIN carlina.library_memberships AS actor_membership
		  ON actor_membership.library_id = binding.library_id AND actor_membership.user_id = actor.user_id
		JOIN carlina.users AS creator ON creator.user_id = binding.created_by
		JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
		WHERE scan.scan_id = $1::uuid AND scan.source_binding_id = $2::uuid AND scan.lease_token = $3::uuid
		  AND scan.authority_revision = $4 AND binding.authority_revision = $4
		  AND scan.state = 'running' AND binding.state = 'active' AND binding.runtime_available
		  AND binding.kind = 'local_readonly'
		  AND scan.selection_policy_id = $5::uuid AND scan.selection_generation = $6 AND scan.selection_digest = $7
		  AND policy.policy_id = $5::uuid AND binding.selection_generation = $6 AND policy.definition_digest = $7
		  AND creator.state = 'active' AND creator_membership.state = 'active'
		  AND creator_membership.role IN ('owner', 'manager', 'contributor')
		  AND actor.state = 'active' AND actor_membership.state = 'active'
		  AND actor_membership.role IN ('owner', 'manager', 'contributor')
		FOR UPDATE OF scan, binding, policy, creator, creator_membership, actor, actor_membership
	`, step.ScanID, step.SourceBindingID, step.LeaseToken, step.AuthorityRevision, step.SelectionPolicyID,
		step.SelectionGeneration, step.SelectionDigest, step.ActorUserID).Scan(&pending, &processed, &directories, &objectsSeen, &ignoredSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return Scan{}, ErrConflict
	}
	if err != nil {
		return Scan{}, fmt.Errorf("lock local source scan: %w", err)
	}
	if len(pending) == 0 || pending[0] != step.Directory {
		return Scan{}, ErrConflict
	}
	externalPaths := make(map[string]string, len(entries))
	externalIDs := make([]string, 0, len(entries))
	discoveredPaths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if err := validateLocalPath(entry.Path); err != nil || path.Dir(entry.Path) != step.Directory ||
			strings.TrimSpace(entry.ExternalID) == "" {
			return Scan{}, ErrLocalUnsafe
		}
		if !entry.IsCollection {
			if entry.ContentLength == nil || *entry.ContentLength < 0 ||
				(!entry.TooLarge && !validLocalOpaqueETag(entry.ETag)) {
				return Scan{}, ErrLocalUnsafe
			}
		}
		if previous, duplicate := externalPaths[entry.ExternalID]; duplicate && previous != entry.Path {
			return Scan{}, ErrLocalUnsafe
		}
		externalPaths[entry.ExternalID] = entry.Path
		externalIDs = append(externalIDs, entry.ExternalID)
		discoveredPaths = append(discoveredPaths, entry.Path)
	}
	if len(externalIDs) > 0 {
		rows, err := transaction.Query(ctx, `
			SELECT external_id, path
			FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND seen_scan_id = $2::uuid
			  AND external_id = ANY($3::text[])
			FOR KEY SHARE`, step.SourceBindingID, step.ScanID, externalIDs)
		if err != nil {
			return Scan{}, fmt.Errorf("lock local source scan identities: %w", err)
		}
		for rows.Next() {
			var externalID, existingPath string
			if err := rows.Scan(&externalID, &existingPath); err != nil {
				return Scan{}, fmt.Errorf("scan local source scan identity: %w", err)
			}
			if discoveredPath, ok := externalPaths[externalID]; !ok || discoveredPath != existingPath {
				return Scan{}, ErrLocalUnsafe
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Scan{}, fmt.Errorf("iterate local source scan identities: %w", err)
		}
		rows.Close()
	}
	// A replacement may keep a canonical path while receiving a new stable
	// descriptor identity. Hide the old active identity before the upsert so the
	// partial active-(binding,path) uniqueness never rejects the new snapshot,
	// and so a partial scan cannot keep serving the old cache at that path.
	now := repository.now().UTC()
	if len(discoveredPaths) > 0 {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_objects AS existing
			SET state = 'missing', missing_at = $4, updated_at = $4
			WHERE existing.source_binding_id = $1::uuid AND existing.state = 'active' AND existing.mutation_state = 'active'
			  AND existing.path = ANY($2::text[])
			  AND NOT EXISTS (
				SELECT 1
				FROM unnest($2::text[], $3::text[]) AS discovered(path, external_id)
				WHERE discovered.path = existing.path AND discovered.external_id = existing.external_id
			  )
		`, step.SourceBindingID, discoveredPaths, externalIDs, now); err != nil {
			return Scan{}, fmt.Errorf("pre-hide replaced local source paths: %w", err)
		}
	}
	seenPaths := make(map[string]struct{}, len(pending)+len(processed)+len(entries))
	for _, item := range pending {
		seenPaths[item] = struct{}{}
	}
	for _, item := range processed {
		seenPaths[item] = struct{}{}
	}
	// Preserve an allocated empty slice so pgx encodes scan completion as an
	// empty text[] rather than SQL NULL.
	nextPending := append([]string{}, pending[1:]...)
	batch := &pgx.Batch{}
	tooLarge := 0
	for _, entry := range entries {
		selectionPath, err := localSelectionPath(step.LocalRootPath, entry.Path)
		if err != nil {
			return Scan{}, err
		}
		decision, err := step.Selection.Decide(selectionPath)
		if err != nil {
			return Scan{}, err
		}
		var contentLength any
		if !entry.IsCollection {
			contentLength = *entry.ContentLength
		}
		if entry.ModifiedAt == nil {
			return Scan{}, ErrLocalUnsafe
		}
		modified := entry.ModifiedAt.UTC()
		if entry.TooLarge {
			// A new file stays out until a scan with a higher limit. An unchanged
			// file that is already listed stays as it is, so that lowering the
			// limit does not hide an imported photo.
			tooLarge++
			batch.Queue(`
				WITH kept AS (
					UPDATE carlina.source_objects SET seen_scan_id = $3::uuid, updated_at = clock_timestamp()
					WHERE source_binding_id = $1::uuid AND external_id = $2 AND path = $4
					  AND content_length = $5 AND modified_at = $6
					RETURNING source_object_id
				)
				INSERT INTO carlina.source_selection_decisions (
					source_object_id, policy_id, source_binding_id, normalized_path, action, winning_rule_ordinal, evaluated_at
				)
				SELECT source_object_id, $7::uuid, $1::uuid, $8, $9, $10, clock_timestamp() FROM kept
				ON CONFLICT (source_object_id, policy_id) DO UPDATE SET source_binding_id = EXCLUDED.source_binding_id,
					normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
					winning_rule_ordinal = EXCLUDED.winning_rule_ordinal, evaluated_at = EXCLUDED.evaluated_at
			`, step.SourceBindingID, entry.ExternalID, step.ScanID, entry.Path, contentLength, modified,
				step.SelectionPolicyID, selectionPath, decision.Action, winningOrdinal(decision))
			continue
		}
		batch.Queue(`
			INSERT INTO carlina.source_objects (
				source_binding_id, library_id, external_id, identity_kind, path, name, is_collection,
				media_type, etag, content_length, modified_at, state, seen_scan_id, first_seen_at, updated_at, missing_at
			) VALUES ($1::uuid, $2::uuid, $3, 'local_statx', $4, $5, $6, NULLIF($7, ''), $8, $9, $10,
				'missing', $11::uuid, clock_timestamp(), clock_timestamp(), clock_timestamp())
			ON CONFLICT (source_binding_id, external_id) DO UPDATE SET
				identity_kind = EXCLUDED.identity_kind, path = EXCLUDED.path, name = EXCLUDED.name,
				is_collection = EXCLUDED.is_collection, media_type = EXCLUDED.media_type, etag = EXCLUDED.etag,
				content_length = EXCLUDED.content_length, modified_at = EXCLUDED.modified_at,
				state = CASE WHEN carlina.source_objects.state = 'active'
					AND carlina.source_objects.path = EXCLUDED.path THEN 'active' ELSE 'missing' END,
				seen_scan_id = EXCLUDED.seen_scan_id, updated_at = clock_timestamp(),
				missing_at = CASE WHEN carlina.source_objects.state = 'active'
					AND carlina.source_objects.path = EXCLUDED.path THEN NULL
					ELSE COALESCE(carlina.source_objects.missing_at, EXCLUDED.missing_at) END
			RETURNING source_object_id::text
		`, step.SourceBindingID, step.LibraryID, entry.ExternalID, entry.Path, entry.Name, entry.IsCollection,
			entry.MediaType, entry.ETag, contentLength, modified, step.ScanID)
		batch.Queue(`
			INSERT INTO carlina.source_selection_decisions (
				source_object_id, policy_id, source_binding_id, normalized_path, action, winning_rule_ordinal, evaluated_at
			) VALUES ((SELECT source_object_id FROM carlina.source_objects
				WHERE source_binding_id = $1::uuid AND external_id = $2), $3::uuid, $1::uuid, $4, $5, $6, clock_timestamp())
			ON CONFLICT (source_object_id, policy_id) DO UPDATE SET source_binding_id = EXCLUDED.source_binding_id,
				normalized_path = EXCLUDED.normalized_path, action = EXCLUDED.action,
				winning_rule_ordinal = EXCLUDED.winning_rule_ordinal, evaluated_at = EXCLUDED.evaluated_at
		`, step.SourceBindingID, entry.ExternalID, step.SelectionPolicyID, selectionPath, decision.Action, winningOrdinal(decision))
		if _, known := seenPaths[entry.Path]; entry.IsCollection && !known {
			nextPending = append(nextPending, entry.Path)
			seenPaths[entry.Path] = struct{}{}
		}
	}
	results := transaction.SendBatch(ctx, batch)
	for _, entry := range entries {
		if entry.TooLarge {
			if _, err := results.Exec(); err != nil {
				_ = results.Close()
				return Scan{}, fmt.Errorf("keep local source object over the size limit: %w", err)
			}
			continue
		}
		rows, err := results.Query()
		if err != nil || !rows.Next() {
			if err == nil {
				err = rows.Err()
				if err == nil {
					err = ErrConflict
				}
			}
			rows.Close()
			_ = results.Close()
			return Scan{}, fmt.Errorf("upsert local source object: %w", err)
		}
		rows.Close()
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return Scan{}, fmt.Errorf("persist local source selection decision: %w", err)
		}
	}
	if err := results.Close(); err != nil {
		return Scan{}, fmt.Errorf("finish local source object batch: %w", err)
	}
	processed = append(processed, step.Directory)
	directories++
	objectsSeen += len(entries) - tooLarge
	ignoredSeen += tooLarge
	if len(nextPending) > maximumScanPaths || len(processed) > maximumScanPaths {
		return Scan{}, ErrTooLarge
	}
	state := "running"
	var completedAt any
	if len(nextPending) == 0 {
		state, completedAt = "completed", now
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_objects SET state = 'missing', missing_at = $3, updated_at = $3
			WHERE source_binding_id = $1::uuid AND seen_scan_id <> $2::uuid AND state = 'active'
		`, step.SourceBindingID, step.ScanID, now); err != nil {
			return Scan{}, fmt.Errorf("mark missing local source objects: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_objects SET state = 'active', missing_at = NULL, updated_at = $3
			WHERE source_binding_id = $1::uuid AND seen_scan_id = $2::uuid AND state = 'missing'
		`, step.SourceBindingID, step.ScanID, now); err != nil {
			return Scan{}, fmt.Errorf("reactivate completed local source objects: %w", err)
		}
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET pending_paths = $2::text[], processed_paths = $3::text[], directories_processed = $4,
			objects_seen = $5, ignored_seen = $6, state = $7, completed_at = $8,
			lease_token = NULL, lease_expires_at = NULL, updated_at = $9
		WHERE scan_id = $1::uuid AND lease_token = $10::uuid
	`, step.ScanID, nextPending, processed, directories, objectsSeen, ignoredSeen, state, completedAt, now, step.LeaseToken)
	if err != nil {
		return Scan{}, fmt.Errorf("advance local source scan: %w", err)
	}
	if command.RowsAffected() != 1 {
		return Scan{}, ErrConflict
	}
	if state == "completed" {
		if _, err := repository.startPreparationTx(ctx, transaction, step.ScanID, preparationSnapshot{
			BindingID: step.SourceBindingID, LibraryID: step.LibraryID, Kind: "local_readonly",
			PolicyID: step.SelectionPolicyID, SelectionGeneration: step.SelectionGeneration,
			SelectionDigest: step.SelectionDigest, AuthorityRevision: step.AuthorityRevision,
		}, identity.Session{ID: step.ActorSessionID, User: identity.User{ID: step.ActorUserID}}, step.RequestID); err != nil {
			return Scan{}, fmt.Errorf("start automatic local source preparation: %w", err)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return Scan{}, fmt.Errorf("commit local source reconciliation: %w", err)
	}
	return Scan{ID: step.ScanID, SourceBindingID: step.SourceBindingID, State: state,
		PendingDirectories: len(nextPending), DirectoriesProcessed: directories, ObjectsSeen: objectsSeen,
		IgnoredSeen: ignoredSeen, UpdatedAt: now, CompletedAt: completedAtTime(completedAt)}, nil
}

// failLocalScan atomically turns a terminal runtime root/listing fault into a
// binding authority fence. A descriptor safety failure is not a retryable
// upstream outage: no local bytes, scheduled scan, or cache publication may
// remain visible until a later process-start runtime sync proves the same root
// fingerprint is configured again.
func (repository *Repository) failLocalScan(ctx context.Context, step localScanStep, code string) error {
	if !uuidPattern.MatchString(step.ScanID) || !uuidPattern.MatchString(step.SourceBindingID) ||
		!uuidPattern.MatchString(step.LeaseToken) || !failureCodePattern.MatchString(code) {
		return ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin local source scan failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	now := repository.now().UTC()
	var reconcileJobID *string
	err = transaction.QueryRow(ctx, `
		SELECT reconcile_job_id::text
		FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid AND kind = 'local_readonly'
		  AND state = 'active' AND runtime_available AND authority_revision = $2
		FOR UPDATE`, step.SourceBindingID, step.AuthorityRevision).Scan(&reconcileJobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("lock local source runtime fault authority: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET state = 'failed', failure_code = $4, completed_at = $5, updated_at = $5,
			lease_token = NULL, lease_expires_at = NULL
		WHERE scan_id = $1::uuid AND source_binding_id = $2::uuid AND lease_token = $3::uuid
		  AND authority_revision = $6 AND state = 'running'`,
		step.ScanID, step.SourceBindingID, step.LeaseToken, code, now, step.AuthorityRevision)
	if err != nil {
		return fmt.Errorf("fail local source scan: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConflict
	}
	command, err = transaction.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET runtime_available = FALSE, authority_revision = authority_revision + 1,
			reconcile_generation = reconcile_generation + 1, reconcile_job_id = NULL,
			next_reconcile_at = $2, updated_at = $2
		WHERE source_binding_id = $1::uuid AND kind = 'local_readonly'
		  AND state = 'active' AND runtime_available AND authority_revision = $3`,
		step.SourceBindingID, now, step.AuthorityRevision)
	if err != nil {
		return fmt.Errorf("fence unavailable local source binding: %w", err)
	}
	if command.RowsAffected() != 1 {
		return ErrConflict
	}
	if reconcileJobID != nil && *reconcileJobID != "" {
		if err := cancelSourceJob(ctx, transaction, *reconcileJobID, now); err != nil {
			return fmt.Errorf("cancel unavailable local source reconciliation: %w", err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_scans
		SET state = 'cancelled', failure_code = NULL, completed_at = $2, updated_at = $2,
			lease_token = NULL, lease_expires_at = NULL
		WHERE source_binding_id = $1::uuid AND state = 'running'`, step.SourceBindingID, now); err != nil {
		return fmt.Errorf("cancel unavailable local source scans: %w", err)
	}
	if err := cancelSourceMaterializationJobs(ctx, transaction, step.SourceBindingID, now); err != nil {
		return fmt.Errorf("cancel unavailable local source materializations: %w", err)
	}
	if err := cancelSourcePreparationJobs(ctx, transaction, step.SourceBindingID, now); err != nil {
		return fmt.Errorf("cancel unavailable local source preparations: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit local source scan failure: %w", err)
	}
	return nil
}

// Queued and dependency-waiting jobs are cancelled immediately because the
// jobs table permits cancellation requests only for running work. Running jobs
// retain their lease and observe the cooperative cancellation request.
func cancelSourceJob(ctx context.Context, transaction pgx.Tx, jobID string, now time.Time) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'cancelled', cancel_requested_at = $2, finished_at = $2, updated_at = $2
		WHERE job_id = $1::uuid AND state IN ('queued', 'waiting')
	`, jobID, now); err != nil {
		return err
	}
	_, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET cancel_requested_at = COALESCE(cancel_requested_at, $2), updated_at = $2
		WHERE job_id = $1::uuid AND state = 'running'
	`, jobID, now)
	return err
}

func cancelSourceMaterializationJobs(ctx context.Context, transaction pgx.Tx, bindingID string, now time.Time) error {
	if _, err := transaction.Exec(ctx, `
		WITH cancelled AS (
			UPDATE carlina.jobs AS job
			SET state = 'cancelled', cancel_requested_at = $2,
				finished_at = $2, updated_at = $2
			FROM carlina.source_materializations AS materialization
			WHERE materialization.source_binding_id = $1::uuid
			  AND materialization.state = 'requested'
			  AND job.job_id = materialization.materialization_job_id
			  AND job.state IN ('queued', 'waiting')
			RETURNING job.job_id
		)
		UPDATE carlina.source_materializations AS materialization
		SET state = 'failed', failure_code = 'source.cancelled',
			completed_at = $2, updated_at = $2
		FROM cancelled
		WHERE materialization.materialization_job_id = cancelled.job_id
		  AND materialization.state = 'requested'
	`, bindingID, now); err != nil {
		return err
	}
	_, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET cancel_requested_at = COALESCE(job.cancel_requested_at, $2), updated_at = $2
		FROM carlina.source_materializations AS materialization
		WHERE materialization.source_binding_id = $1::uuid
		  AND materialization.state = 'requested'
		  AND job.job_id = materialization.materialization_job_id
		  AND job.state = 'running'
	`, bindingID, now)
	return err
}

// A preparation has one active continuation job rather than a row per object.
// Cancelling it at the same authority/selection boundary as materializations
// prevents an older scan snapshot from creating new requests after revocation
// or policy activation. Running work observes the cooperative job request;
// the aggregate is terminal immediately and the worker cannot advance it.
func cancelSourcePreparationJobs(ctx context.Context, transaction pgx.Tx, bindingID string, now time.Time) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET state = 'cancelled', cancel_requested_at = $2, finished_at = $2, updated_at = $2
		FROM carlina.source_preparations AS preparation
		WHERE preparation.source_binding_id = $1::uuid AND preparation.state IN ('queued', 'running')
		  AND job.job_id = preparation.prepare_job_id AND job.queue = 'source' AND job.kind = 'source.prepare'
		  AND job.state IN ('queued', 'waiting')`, bindingID, now); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET cancel_requested_at = COALESCE(job.cancel_requested_at, $2), updated_at = $2
		FROM carlina.source_preparations AS preparation
		WHERE preparation.source_binding_id = $1::uuid AND preparation.state IN ('queued', 'running')
		  AND job.job_id = preparation.prepare_job_id AND job.queue = 'source' AND job.kind = 'source.prepare'
		  AND job.state = 'running'`, bindingID, now); err != nil {
		return err
	}
	_, err := transaction.Exec(ctx, `
		UPDATE carlina.source_preparations
		SET state = 'cancelled', completed_at = $2, updated_at = $2
		WHERE source_binding_id = $1::uuid AND state IN ('queued', 'running')`, bindingID, now)
	return err
}

func winningOrdinal(decision SelectionDecision) any {
	if decision.WinningRule == nil {
		return nil
	}
	return decision.WinningRule.Ordinal
}

func completedAtTime(value any) *time.Time {
	when, ok := value.(time.Time)
	if !ok {
		return nil
	}
	return &when
}
