package source

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

const materializationAdvisorySeed int64 = 0x4361726c4d6174

// errSourceObjectNotMaterializable marks a conflict that concerns one photo
// only. An import counts the photo as skipped and carries on; every other
// conflict concerns the whole source and stops the import. A person who asks
// for the photo directly gets the ErrConflict it is always wrapped with.
var errSourceObjectNotMaterializable = errors.New("source object is not materializable")

type materializationTarget struct {
	MaterializationID string
	SourceObjectID    string
	GrantID           string
	GrantRevision     int64
	AssetID           string
	LibraryID         string
	BackendKey        string
	ConnectorID       string
	ConnectorUpdated  time.Time
	CanonicalUserID   string
	Path              string
	Name              string
	MediaType         string
	ETag              string
	Version           string
	Bytes             int64
	ModifiedAt        *time.Time
	Kind              string
	SourceBindingID   string
	RootID            string
	FolderPath        string
}

func (repository *Repository) requestMaterialization(ctx context.Context, session identity.Session, grantID,
	objectID, requestID string) (MaterializationResult, error) {
	if !uuidPattern.MatchString(grantID) || !uuidPattern.MatchString(objectID) {
		return MaterializationResult{}, ErrInvalidInput
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("begin source materialization request: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return MaterializationResult{}, err
	}
	result, err := repository.requestMaterializationTx(ctx, transaction, session, grantID, objectID, requestID)
	if err != nil {
		return MaterializationResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return MaterializationResult{}, fmt.Errorf("commit source materialization request: %w", err)
	}
	return result, nil
}

// requestMaterializationTx is the one source-object transition used by both
// the browser request and the bounded preparation frontier.  Its caller owns
// session validation and the transaction, but this helper preserves the
// per-object advisory lock and every authorization, source-version, selection,
// store, audit, and durable-job fence of the interactive path.
func (repository *Repository) requestMaterializationTx(ctx context.Context, transaction pgx.Tx,
	session identity.Session, grantID, objectID, requestID string,
) (MaterializationResult, error) {
	if !uuidPattern.MatchString(grantID) || !uuidPattern.MatchString(objectID) || !uuidPattern.MatchString(session.User.ID) {
		return MaterializationResult{}, ErrInvalidInput
	}
	// The preparation frontier already owns the binding before it reaches this
	// helper. Interactive requests must take that same binding-first path before
	// their per-object advisory lock; otherwise direct work can hold the object
	// lock while a preparation holds the binding and waits for it.
	libraryID, err := repository.authorizePreparationAccess(ctx, transaction, grantID, session.User.ID, true)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return MaterializationResult{}, ErrNotFound
		}
		return MaterializationResult{}, err
	}
	if err := repository.revalidatePreparationStoreForLibrary(ctx, transaction, libraryID); err != nil {
		return MaterializationResult{}, err
	}
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		objectID, materializationAdvisorySeed); err != nil {
		return MaterializationResult{}, fmt.Errorf("lock source materialization request: %w", err)
	}

	var kind, objectLibraryID, connectorID, bindingID, policyID, selectionDigest, sourceName string
	var etag, version, mediaType, previewBackend, previewKind, previewState string
	var bytes, selectionGeneration int64
	var sourceModifiedAt *time.Time
	// Membership is a read witness already held by the preparation guard. Keep
	// it shared to fence revocation without upgrading against publication.
	err = transaction.QueryRow(ctx, `
		SELECT binding.kind, o.library_id::text, COALESCE(o.connector_account_id::text, ''), COALESCE(o.etag, ''),
			o.version, COALESCE(o.content_length, -1), COALESCE(o.media_type, ''), o.name, o.modified_at,
			COALESCE(d.backend_key, ''), COALESCE(d.kind, ''), COALESCE(d.state, ''),
			binding.source_binding_id::text, policy.policy_id::text,
			binding.selection_generation, policy.definition_digest
		FROM carlina.source_objects AS o
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		LEFT JOIN carlina.source_grants AS g ON g.source_grant_id = o.source_grant_id
		LEFT JOIN carlina.connector_accounts AS c ON c.connector_account_id = o.connector_account_id
		JOIN carlina.library_memberships AS m
		  ON m.library_id = binding.library_id AND m.user_id = $3::uuid
		JOIN carlina.libraries AS l ON l.library_id = binding.library_id
		LEFT JOIN carlina.stores AS d ON d.store_id = l.preview_store_id
		WHERE binding.source_binding_id = $1::uuid AND o.source_object_id = $2::uuid
		  AND binding.state = 'active' AND m.state = 'active' AND m.role IN ('owner', 'manager', 'contributor')
		  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false
		  AND decision.action = 'include'
		  AND (
			(binding.kind = 'local_readonly' AND binding.runtime_available
				AND g.source_grant_id IS NULL AND c.connector_account_id IS NULL)
			OR (
				binding.kind = 'nextcloud_dav' AND binding.nextcloud_source_grant_id = g.source_grant_id
				AND binding.source_binding_id = g.source_grant_id AND g.state = 'active'
				AND c.user_id = $3::uuid AND c.state = 'active'
				AND EXISTS (
					SELECT 1 FROM carlina.connector_credentials AS credential
					WHERE credential.connector_account_id = c.connector_account_id
					  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
				)
			)
		  )
		FOR UPDATE OF o, binding, policy
		FOR SHARE OF m, l`, grantID, objectID, session.User.ID).Scan(
		&kind, &objectLibraryID, &connectorID, &etag, &version, &bytes, &mediaType, &sourceName, &sourceModifiedAt,
		&previewBackend, &previewKind, &previewState,
		&bindingID, &policyID, &selectionGeneration, &selectionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return MaterializationResult{}, ErrNotFound
	}
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("resolve source materialization request: %w", err)
	}
	if bytes < 1 || sourceName == "" || !validMaterializationETag(etag) || !materializableMediaType(mediaType) {
		return MaterializationResult{}, fmt.Errorf("%w: %w", ErrConflict, errSourceObjectNotMaterializable)
	}
	if previewKind != "local" || previewState != "active" || strings.TrimSpace(previewBackend) == "" {
		return MaterializationResult{}, ErrConflict
	}
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(policyID) ||
		selectionGeneration < 1 || len(selectionDigest) != 64 {
		return MaterializationResult{}, ErrConflict
	}
	if objectLibraryID != libraryID {
		return MaterializationResult{}, ErrConflict
	}
	var grantProvenance, connectorProvenance any = grantID, connectorID
	if kind == "local_readonly" {
		grantProvenance, connectorProvenance = nil, nil
	} else if kind != "nextcloud_dav" || !uuidPattern.MatchString(connectorID) {
		return MaterializationResult{}, ErrConflict
	} else {
		// The provider-neutral query uses nullable DAV joins for local rows, so
		// PostgreSQL cannot lock g/c directly in its row-lock clause. Recheck
		// and lock the exact DAV authority chain before creating any durable
		// materialization work. These shared read witnesses still block revocation
		// updates and remain compatible with publication's authority snapshot.
		var locked bool
		err = transaction.QueryRow(ctx, `
			SELECT TRUE
			FROM carlina.source_grants AS source_grant
			JOIN carlina.connector_accounts AS connector
			  ON connector.connector_account_id = source_grant.connector_account_id
			JOIN carlina.connector_credentials AS credential
			  ON credential.credential_id = (
				SELECT active_credential.credential_id
				FROM carlina.connector_credentials AS active_credential
				WHERE active_credential.connector_account_id = connector.connector_account_id
				  AND active_credential.secret_kind = 'app_password' AND active_credential.state = 'active'
				ORDER BY active_credential.credential_id
				LIMIT 1
			  )
			WHERE source_grant.source_grant_id = $1::uuid AND source_grant.state = 'active'
			  AND connector.connector_account_id = $2::uuid AND connector.user_id = $3::uuid
			  AND connector.state = 'active'
			FOR SHARE OF source_grant, connector, credential`, grantID, connectorID, session.User.ID).Scan(&locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return MaterializationResult{}, ErrNotFound
		}
		if err != nil {
			return MaterializationResult{}, fmt.Errorf("revalidate DAV source materialization authority: %w", err)
		}
		if !locked {
			return MaterializationResult{}, ErrNotFound
		}
	}

	assetID, err := ensureSourceAsset(ctx, transaction, objectID, bindingID, grantProvenance, connectorProvenance, libraryID)
	if err != nil {
		return MaterializationResult{}, err
	}
	if existing, found, replayable, err := queryMaterialization(ctx, transaction, objectID, version); err != nil {
		return MaterializationResult{}, err
	} else if found && !replayable {
		return MaterializationResult{}, fmt.Errorf("%w: %w: an earlier attempt cannot be used again", ErrConflict, errSourceObjectNotMaterializable)
	} else if found && existing.State != "failed" {
		if err := activateCachedMaterializationReplay(ctx, transaction, existing); err != nil {
			return MaterializationResult{}, err
		}
		if err := repository.retrySourceRevisionInput(ctx, transaction, existing); err != nil {
			return MaterializationResult{}, err
		}
		return MaterializationResult{Materialization: existing, Created: false}, nil
	} else if found {
		nextRevision := existing.RequestRevision + 1
		payload, err := json.Marshal(map[string]string{"materialization_id": existing.ID})
		if err != nil {
			return MaterializationResult{}, fmt.Errorf("encode retried source materialization job: %w", err)
		}
		job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
			Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
			IdempotencyKey: materializationJobKey(existing.ID, nextRevision), MaxAttempts: 5,
		})
		if err != nil {
			return MaterializationResult{}, fmt.Errorf("requeue source materialization: %w", err)
		}
		existing, err = scanMaterialization(transaction.QueryRow(ctx, `
			UPDATE carlina.source_materializations
			SET materialization_job_id = $2::uuid, request_revision = $3,
				requested_by = $4::uuid, state = 'requested', failure_code = NULL,
				completed_at = NULL, source_binding_id = $5::uuid,
				selection_policy_id = $6::uuid, selection_generation = $7,
				selection_digest = $8, updated_at = clock_timestamp()
			WHERE materialization_id = $1::uuid AND state IN ('failed', 'requested')
			RETURNING materialization_id::text, source_object_id::text, asset_id::text,
				library_id::text, materialization_job_id::text, request_revision,
				source_byte_length, source_media_type, state, cache_blob_id::text,
				revision_id::text, inspection_job_id::text, ''::text, failure_code,
				created_at, updated_at, completed_at
		`, existing.ID, job.Job.ID, nextRevision, session.User.ID,
			bindingID, policyID, selectionGeneration, selectionDigest))
		if err != nil {
			return MaterializationResult{}, fmt.Errorf("restart source materialization record: %w", err)
		}
		if err := insertAudit(ctx, transaction, session, libraryID, "source.materialization.requeued",
			"source_materialization", existing.ID, requestID,
			map[string]any{"source_object_id": objectID, "request_revision": nextRevision}); err != nil {
			return MaterializationResult{}, err
		}
		return MaterializationResult{Materialization: existing, Requeued: true}, nil
	}

	var materializationID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		return MaterializationResult{}, fmt.Errorf("allocate source materialization identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("encode source materialization job: %w", err)
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: materializationJobKey(materializationID, 1), MaxAttempts: 5,
	})
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("enqueue source materialization: %w", err)
	}
	var materialization Materialization
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_version
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7, $8, $9, $10, $11::timestamptz, $12)
		RETURNING materialization_id::text, source_object_id::text, asset_id::text,
			library_id::text, materialization_job_id::text, request_revision, source_byte_length,
			source_media_type, state, created_at, updated_at
	`, materializationID, objectID, assetID, libraryID, session.User.ID, job.Job.ID,
		etag, bytes, mediaType, sourceName, sourceModifiedAt, version).Scan(
		&materialization.ID, &materialization.SourceObjectID, &materialization.AssetID,
		&materialization.LibraryID, &materialization.JobID, &materialization.RequestRevision, &materialization.Bytes,
		&materialization.MediaType, &materialization.State, &materialization.CreatedAt,
		&materialization.UpdatedAt)
	if err != nil {
		return MaterializationResult{}, fmt.Errorf("record source materialization request: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, libraryID, "source.materialization.requested",
		"source_materialization", materialization.ID, requestID,
		map[string]any{"source_object_id": objectID, "byte_length": bytes, "media_type": mediaType}); err != nil {
		return MaterializationResult{}, err
	}
	return MaterializationResult{Materialization: materialization, Created: true}, nil
}

func (repository *Repository) listMaterializations(ctx context.Context, session identity.Session, grantID,
	objectID string, limit int) ([]Materialization, error) {
	if !uuidPattern.MatchString(grantID) || !uuidPattern.MatchString(objectID) || limit < 1 || limit > 100 {
		return nil, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin source materialization listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		SELECT sm.materialization_id::text, sm.source_object_id::text, sm.asset_id::text,
			sm.library_id::text, sm.materialization_job_id::text, sm.request_revision, sm.source_byte_length,
			sm.source_media_type, sm.state, sm.cache_blob_id::text, sm.revision_id::text,
			sm.inspection_job_id::text, COALESCE(inspection.state, ''), sm.failure_code, sm.created_at, sm.updated_at,
			sm.completed_at
		FROM carlina.source_materializations AS sm
		LEFT JOIN carlina.jobs AS inspection ON inspection.job_id = sm.inspection_job_id
		JOIN carlina.source_objects AS o ON o.source_object_id = sm.source_object_id
		JOIN carlina.source_grants AS g ON g.source_grant_id = o.source_grant_id
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.library_memberships AS m
		  ON m.library_id = g.library_id AND m.user_id = c.user_id
		WHERE g.source_grant_id = $1::uuid AND o.source_object_id = $2::uuid
		  AND c.user_id = $3::uuid AND g.state = 'active' AND binding.state = 'active' AND c.state = 'active'
		  AND m.state = 'active' AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false
		  AND decision.action = 'include'
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = c.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )
		ORDER BY sm.created_at DESC, sm.materialization_id DESC
		LIMIT $4`, grantID, objectID, session.User.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list source materializations: %w", err)
	}
	defer rows.Close()
	materializations := make([]Materialization, 0)
	for rows.Next() {
		materialization, err := scanMaterialization(rows)
		if err != nil {
			return nil, fmt.Errorf("scan source materialization: %w", err)
		}
		materializations = append(materializations, materialization)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source materializations: %w", err)
	}
	if len(materializations) == 0 {
		var exists bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM carlina.source_objects AS o
				JOIN carlina.source_grants AS g ON g.source_grant_id = o.source_grant_id
				JOIN carlina.source_bindings AS binding
				  ON binding.nextcloud_source_grant_id = g.source_grant_id
				 AND binding.source_binding_id = g.source_grant_id
				 AND binding.kind = 'nextcloud_dav'
				JOIN carlina.source_selection_policies AS policy
				  ON policy.policy_id = binding.active_policy_id
				 AND policy.source_binding_id = binding.source_binding_id
				JOIN carlina.source_selection_decisions AS decision
				  ON decision.source_object_id = o.source_object_id
				 AND decision.policy_id = policy.policy_id
				 AND decision.source_binding_id = binding.source_binding_id
				JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
				JOIN carlina.library_memberships AS m
				  ON m.library_id = g.library_id AND m.user_id = c.user_id
				WHERE g.source_grant_id = $1::uuid AND o.source_object_id = $2::uuid
				  AND c.user_id = $3::uuid AND g.state = 'active' AND binding.state = 'active' AND c.state = 'active'
				  AND m.state = 'active' AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false
				  AND decision.action = 'include'
				  AND EXISTS (
					SELECT 1 FROM carlina.connector_credentials AS credential
					WHERE credential.connector_account_id = c.connector_account_id
					  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
				  )
			)`, grantID, objectID, session.User.ID).Scan(&exists); err != nil {
			return nil, fmt.Errorf("validate empty source materialization listing: %w", err)
		} else if !exists {
			return nil, ErrNotFound
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit source materialization listing: %w", err)
	}
	return materializations, nil
}

func (repository *Repository) loadMaterializationTarget(ctx context.Context, lease jobs.Lease,
	materializationID string) (materializationTarget, error) {
	if !uuidPattern.MatchString(materializationID) || !uuidPattern.MatchString(lease.JobID) ||
		!uuidPattern.MatchString(lease.Token) || strings.TrimSpace(lease.WorkerID) == "" {
		return materializationTarget{}, ErrNotFound
	}
	var target materializationTarget
	err := repository.pool.QueryRow(ctx, `
		SELECT sm.materialization_id::text, o.source_object_id::text, g.source_grant_id::text, g.grant_revision,
			sm.asset_id::text, sm.library_id::text, d.backend_key,
			c.connector_account_id::text, c.updated_at, c.external_subject,
			o.path, o.name, o.media_type, o.etag, o.version, o.content_length, o.modified_at
		FROM carlina.source_materializations AS sm
		JOIN carlina.source_assets AS sa
		  ON sa.source_object_id = sm.source_object_id AND sa.asset_id = sm.asset_id
		 AND sa.library_id = sm.library_id
		JOIN carlina.source_objects AS o ON o.source_object_id = sm.source_object_id
		JOIN carlina.source_grants AS g ON g.source_grant_id = o.source_grant_id
		JOIN carlina.source_bindings AS binding
		  ON binding.nextcloud_source_grant_id = g.source_grant_id
		 AND binding.source_binding_id = g.source_grant_id
		 AND binding.kind = 'nextcloud_dav'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.connector_accounts AS c ON c.connector_account_id = g.connector_account_id
		JOIN carlina.users AS u ON u.user_id = c.user_id
		JOIN carlina.library_memberships AS m
		  ON m.library_id = g.library_id AND m.user_id = c.user_id
		JOIN carlina.libraries AS l ON l.library_id = g.library_id
		JOIN carlina.stores AS d ON d.store_id = l.preview_store_id
		JOIN carlina.jobs AS j ON j.job_id = sm.materialization_job_id
		WHERE sm.materialization_id = $1::uuid AND sm.materialization_job_id = $2::uuid
		  AND sm.state = 'requested' AND o.state = 'active' AND o.mutation_state = 'active' AND NOT o.is_collection
		  AND o.version = sm.source_version
		  AND g.state = 'active' AND c.state = 'active' AND u.state = 'active'
		  AND binding.state = 'active' AND decision.action = 'include'
		  AND sm.source_binding_id = binding.source_binding_id
		  AND sm.selection_policy_id = policy.policy_id
		  AND sm.selection_generation = binding.selection_generation
		  AND sm.selection_digest = policy.definition_digest
		  AND m.state = 'active' AND m.role IN ('owner', 'manager', 'contributor')
		  AND d.kind = 'local' AND d.state = 'active'
		  AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS credential
			WHERE credential.connector_account_id = c.connector_account_id
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
		  )
		  AND j.queue = 'source' AND j.kind = 'source.materialize' AND j.state = 'running'
		  AND j.lease_owner = $3 AND j.lease_token = $4::uuid
	`, materializationID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&target.MaterializationID, &target.SourceObjectID, &target.GrantID, &target.GrantRevision,
		&target.AssetID, &target.LibraryID, &target.BackendKey,
		&target.ConnectorID, &target.ConnectorUpdated, &target.CanonicalUserID,
		&target.Path, &target.Name, &target.MediaType, &target.ETag, &target.Version, &target.Bytes, &target.ModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return materializationTarget{}, ErrNotFound
	}
	if err != nil {
		return materializationTarget{}, fmt.Errorf("load source materialization target: %w", err)
	}
	return target, nil
}

func (repository *Repository) failMaterialization(ctx context.Context, lease jobs.Lease,
	failure jobs.Failure) (jobs.Job, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, fmt.Errorf("begin source materialization failure: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if failure.Code == "source.cancelled" {
		// Source cancellation is a domain transition, not a two-step worker
		// handoff. Mark the exact leased materialization job for cancellation in
		// this transaction, then let FailTx produce its normal cancelled terminal
		// state and record the matching source_materialization failure below.
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.jobs AS job
			SET cancel_requested_at = COALESCE(job.cancel_requested_at, clock_timestamp()),
				updated_at = clock_timestamp()
			WHERE job.job_id = $1::uuid AND job.queue = 'source' AND job.kind = 'source.materialize'
			  AND job.state = 'running' AND job.lease_owner = $2 AND job.lease_token = $3::uuid
			  AND job.lease_expires_at > clock_timestamp()
		`, lease.JobID, lease.WorkerID, lease.Token)
		if err != nil {
			return jobs.Job{}, fmt.Errorf("request source materialization cancellation: %w", err)
		}
		if command.RowsAffected() != 1 {
			return jobs.Job{}, jobs.ErrLeaseLost
		}
	}
	job, err := repository.jobs.FailTx(ctx, transaction, lease, failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.State == jobs.StateDead || job.State == jobs.StateCancelled {
		code := failure.Code
		if job.State == jobs.StateCancelled {
			code = "source.cancelled"
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.source_materializations
			SET state = 'failed', failure_code = $2, completed_at = clock_timestamp(),
				updated_at = clock_timestamp()
			WHERE materialization_job_id = $1::uuid AND state = 'requested'
		`, lease.JobID, code)
		if err != nil {
			return jobs.Job{}, fmt.Errorf("mark terminal source materialization failure: %w", err)
		}
		if command.RowsAffected() != 1 {
			return jobs.Job{}, fmt.Errorf("%w: terminal source materialization is missing", ErrConflict)
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return jobs.Job{}, fmt.Errorf("commit source materialization failure: %w", err)
	}
	return job, nil
}

func ensureSourceAsset(ctx context.Context, transaction pgx.Tx, objectID, bindingID string, grantID, connectorID any,
	libraryID string) (string, error) {
	var assetID string
	err := transaction.QueryRow(ctx, `
		SELECT asset_id::text FROM carlina.source_assets
		WHERE source_object_id = $1::uuid
		FOR UPDATE`, objectID).Scan(&assetID)
	if err == nil {
		return assetID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("read source asset mapping: %w", err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id)
		VALUES ($1::uuid)
		RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		return "", fmt.Errorf("create source catalog asset: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id, asset_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid)
	`, objectID, bindingID, grantID, connectorID, libraryID, assetID); err != nil {
		return "", fmt.Errorf("create source asset mapping: %w", err)
	}
	return assetID, nil
}

func queryMaterialization(ctx context.Context, transaction pgx.Tx, objectID, version string) (Materialization, bool, bool, error) {
	materialization, err := scanMaterialization(transaction.QueryRow(ctx, `
		SELECT materialization.materialization_id::text, materialization.source_object_id::text,
			materialization.asset_id::text, materialization.library_id::text,
			materialization.materialization_job_id::text, materialization.request_revision,
			materialization.source_byte_length, materialization.source_media_type,
			materialization.state, materialization.cache_blob_id::text, materialization.revision_id::text,
			materialization.inspection_job_id::text, COALESCE(inspection.state, ''), materialization.failure_code,
			materialization.created_at, materialization.updated_at, materialization.completed_at
		FROM carlina.source_materializations AS materialization
		LEFT JOIN carlina.jobs AS inspection ON inspection.job_id = materialization.inspection_job_id
		WHERE materialization.source_object_id = $1::uuid AND materialization.source_version = $2
	`, objectID, version))
	if errors.Is(err, pgx.ErrNoRows) {
		return Materialization{}, false, false, nil
	}
	if err != nil {
		return Materialization{}, false, false, fmt.Errorf("read source materialization replay: %w", err)
	}
	var replayable, abandoned bool
	if err := transaction.QueryRow(ctx, `
		SELECT materialization.state = 'requested'
			AND COALESCE(materialization_job.state NOT IN ('queued', 'running', 'waiting'), TRUE), CASE
			WHEN source_asset.asset_id IS NULL THEN FALSE
			WHEN materialization.state = 'failed' THEN TRUE
			-- A job that is being cancelled will not deliver the photo.
			WHEN materialization.state = 'requested' THEN materialization_job.cancel_requested_at IS NULL
			  OR materialization_job.state NOT IN ('queued', 'running', 'waiting')
			WHEN materialization.state = 'cached'
			 AND asset.state = 'active'
			 AND (revision.state = 'ready' OR
				 (cache_blob.purpose = 'source' AND revision.state = 'pending_metadata'))
			 AND revision.blob_id = cache_blob.blob_id
			 AND cache_blob.state = 'available' AND cache_blob.purpose IN ('cache','source') THEN TRUE
			ELSE FALSE END
		FROM carlina.source_materializations AS materialization
		LEFT JOIN carlina.source_assets AS source_asset
		  ON source_asset.source_object_id = materialization.source_object_id
		 AND source_asset.asset_id = materialization.asset_id
		 AND source_asset.library_id = materialization.library_id
		LEFT JOIN carlina.jobs AS materialization_job ON materialization_job.job_id = materialization.materialization_job_id
		LEFT JOIN carlina.assets AS asset ON asset.asset_id = materialization.asset_id AND asset.library_id = materialization.library_id
		LEFT JOIN carlina.asset_revisions AS revision ON revision.revision_id = materialization.revision_id AND revision.asset_id = materialization.asset_id AND revision.library_id = materialization.library_id
		LEFT JOIN carlina.blobs AS cache_blob ON cache_blob.blob_id = materialization.cache_blob_id AND cache_blob.library_id = materialization.library_id
		WHERE materialization.materialization_id = $1::uuid
	`, materialization.ID).Scan(&abandoned, &replayable); err != nil {
		return Materialization{}, false, false, fmt.Errorf("validate source materialization replay: %w", err)
	}
	if abandoned {
		// Its job ended without recording an outcome, so it has to run again.
		materialization.State = "failed"
	}
	return materialization, true, replayable, nil
}

// activateCachedMaterializationReplay shows a photo that was imported before
// and whose file has the same content again. Callers already hold the canonical
// binding/object fence.
func activateCachedMaterializationReplay(ctx context.Context, transaction pgx.Tx, materialization Materialization) error {
	if materialization.State != "cached" {
		return nil
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.assets
		SET current_revision_id=$2::uuid, updated_at=clock_timestamp()
		WHERE asset_id=$1::uuid AND library_id=$3::uuid AND state='active'
	`, materialization.AssetID, materialization.RevisionID, materialization.LibraryID)
	if err != nil {
		return fmt.Errorf("activate cached source materialization replay: %w", err)
	}
	if command.RowsAffected() != 1 {
		return fmt.Errorf("%w: %w: its asset is not active", ErrConflict, errSourceObjectNotMaterializable)
	}
	if err := locationauthority.Refresh(
		ctx, transaction, materialization.AssetID, materialization.LibraryID, materialization.RevisionID); err != nil {
		return err
	}
	if err := phototags.Refresh(ctx, transaction, []string{materialization.AssetID}); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_objects SET handled_version = version WHERE source_object_id = $1::uuid`,
		materialization.SourceObjectID); err != nil {
		return fmt.Errorf("mark source version as imported: %w", err)
	}
	return followRenames(ctx, transaction, []string{materialization.SourceObjectID})
}

// followRenames gives photos the present names of their files. Nothing else
// about a photo changes with its name.
func followRenames(ctx context.Context, transaction pgx.Tx, objectIDs []string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.asset_revisions AS revision
		SET source_filename = object.name
		FROM carlina.source_objects AS object
		JOIN carlina.source_assets AS source_asset ON source_asset.source_object_id = object.source_object_id
		JOIN carlina.assets AS asset ON asset.asset_id = source_asset.asset_id
		WHERE object.source_object_id = ANY($1::uuid[]) AND object.handled_version = object.version
		  AND revision.revision_id = asset.current_revision_id AND revision.source_filename <> object.name`,
		objectIDs); err != nil {
		return fmt.Errorf("rename photos: %w", err)
	}
	return nil
}

func scanMaterialization(row interface{ Scan(...any) error }) (Materialization, error) {
	var materialization Materialization
	var blobID, revisionID, inspectionJobID, failureCode sql.NullString
	var completedAt sql.NullTime
	err := row.Scan(
		&materialization.ID, &materialization.SourceObjectID, &materialization.AssetID,
		&materialization.LibraryID, &materialization.JobID, &materialization.RequestRevision, &materialization.Bytes,
		&materialization.MediaType, &materialization.State, &blobID, &revisionID,
		&inspectionJobID, &materialization.InspectionState, &failureCode, &materialization.CreatedAt,
		&materialization.UpdatedAt, &completedAt)
	if err != nil {
		return Materialization{}, err
	}
	if blobID.Valid {
		materialization.BlobID = blobID.String
	}
	if revisionID.Valid {
		materialization.RevisionID = revisionID.String
	}
	if inspectionJobID.Valid {
		materialization.InspectionJobID = inspectionJobID.String
	}
	if failureCode.Valid {
		materialization.FailureCode = failureCode.String
	}
	if completedAt.Valid {
		materialization.CompletedAt = &completedAt.Time
	}
	return materialization, nil
}

func materializationJobKey(materializationID string, revision int64) string {
	return fmt.Sprintf("source.materialize:%s:%d", materializationID, revision)
}

func validMaterializationETag(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) < 2 || len(value) > 1024 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for index := 1; index < len(value)-1; index++ {
		character := value[index]
		if character == '"' || character < 0x21 || character == 0x7f {
			return false
		}
	}
	return true
}

func materializableMediaType(value string) bool {
	return imageformat.IsCanonicalMediaType(value)
}
