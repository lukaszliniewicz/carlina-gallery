package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// listLocalObjects deliberately has a separate authorization query from the
// DAV inventory. A local reader has no connector or app password: any current
// library member may read selected objects, while the DAV branch retains its
// owner, connector and credential predicates.
func (repository *Repository) listLocalObjects(ctx context.Context, session identity.Session, bindingID string,
	limit int,
) ([]Object, error) {
	if !uuidPattern.MatchString(bindingID) || limit < 1 || limit > 500 {
		return nil, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin local source object listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return nil, err
	}
	rows, err := transaction.Query(ctx, `
		SELECT o.source_object_id::text, ''::text, o.source_binding_id::text, o.library_id::text,
			o.external_id, o.identity_kind, o.path, o.name, o.is_collection,
			COALESCE(o.media_type, ''), COALESCE(o.etag, ''), o.content_length, o.modified_at,
			COALESCE(o.permissions, ''), COALESCE(o.owner_id, ''), COALESCE(o.mount_type, ''),
			o.encrypted, o.state, o.first_seen_at, o.updated_at,
			(
				SELECT jsonb_strip_nulls(jsonb_build_object(
					'id', sm.materialization_id::text,
					'source_object_id', sm.source_object_id::text,
					'asset_id', sm.asset_id::text,
					'library_id', sm.library_id::text,
					'job_id', sm.materialization_job_id::text,
					'request_revision', sm.request_revision,
					'bytes', sm.source_byte_length,
					'media_type', sm.source_media_type,
					'state', sm.state,
					'blob_id', sm.cache_blob_id::text,
					'revision_id', sm.revision_id::text,
					'inspection_job_id', sm.inspection_job_id::text,
					'inspection_state', (
						SELECT inspection.state FROM carlina.jobs AS inspection
						WHERE inspection.job_id = sm.inspection_job_id
					),
					'failure_code', sm.failure_code,
					'created_at', sm.created_at,
					'updated_at', sm.updated_at,
					'completed_at', sm.completed_at
				))
				FROM carlina.source_materializations AS sm
				WHERE sm.source_object_id = o.source_object_id
				  AND sm.source_binding_id = binding.source_binding_id
				  AND sm.selection_policy_id = policy.policy_id
				  AND sm.selection_generation = binding.selection_generation
				  AND sm.selection_digest = policy.definition_digest
				ORDER BY sm.created_at DESC, sm.materialization_id DESC
				LIMIT 1
			) AS materialization
		FROM carlina.source_objects AS o
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id AND binding.kind = 'local_readonly'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $2::uuid
		JOIN carlina.users AS creator ON creator.user_id = binding.created_by
		JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
		WHERE binding.source_binding_id = $1::uuid AND binding.state = 'active' AND binding.runtime_available
		  AND membership.state = 'active' AND decision.action = 'include'
		  AND creator.state = 'active' AND creator_membership.state = 'active'
		  AND creator_membership.role IN ('owner', 'manager', 'contributor')
		  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false
		ORDER BY o.path, o.source_object_id
		LIMIT $3`, bindingID, session.User.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list local source objects: %w", err)
	}
	defer rows.Close()
	objects := make([]Object, 0)
	for rows.Next() {
		var object Object
		var materializationDocument []byte
		if err := rows.Scan(&object.ID, &object.GrantID, &object.SourceBindingID, &object.LibraryID,
			&object.ExternalID, &object.IdentityKind, &object.Path, &object.Name, &object.IsCollection,
			&object.MediaType, &object.ETag, &object.ContentLength, &object.ModifiedAt, &object.Permissions,
			&object.OwnerID, &object.MountType, &object.Encrypted, &object.State, &object.FirstSeenAt,
			&object.UpdatedAt, &materializationDocument); err != nil {
			return nil, fmt.Errorf("scan local source object: %w", err)
		}
		if len(materializationDocument) > 0 {
			var materialization Materialization
			if err := json.Unmarshal(materializationDocument, &materialization); err != nil {
				return nil, fmt.Errorf("decode local source object materialization: %w", err)
			}
			object.Materialization = &materialization
		}
		objects = append(objects, object)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate local source objects: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit local source object listing: %w", err)
	}
	return objects, nil
}

type localOriginalTarget struct {
	ObjectID        string
	SourceBindingID string
	RootID          string
	RootFingerprint string
	ExternalID      string
	Path            string
	Name            string
	MediaType       string
	ETag            string
	Bytes           int64
	ModifiedAt      *time.Time
}

func (repository *Repository) resolveLocalOriginal(ctx context.Context, session identity.Session, bindingID,
	objectID string,
) (localOriginalTarget, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(objectID) {
		return localOriginalTarget{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return localOriginalTarget{}, fmt.Errorf("begin local source original resolution: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return localOriginalTarget{}, err
	}
	var target localOriginalTarget
	err = transaction.QueryRow(ctx, `
		SELECT o.source_object_id::text, binding.source_binding_id::text,
			binding.root_reference, binding.root_fingerprint, o.external_id, o.path, o.name,
			COALESCE(o.media_type, ''), COALESCE(o.etag, ''), COALESCE(o.content_length, -1), o.modified_at
		FROM carlina.source_objects AS o
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id AND binding.kind = 'local_readonly'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $3::uuid
		JOIN carlina.users AS creator ON creator.user_id = binding.created_by
		JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
		WHERE binding.source_binding_id = $1::uuid AND o.source_object_id = $2::uuid
		  AND binding.state = 'active' AND binding.runtime_available AND membership.state = 'active'
		  AND creator.state = 'active' AND creator_membership.state = 'active'
		  AND creator_membership.role IN ('owner', 'manager', 'contributor')
		  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false AND decision.action = 'include'`,
		bindingID, objectID, session.User.ID).Scan(
		&target.ObjectID, &target.SourceBindingID, &target.RootID, &target.RootFingerprint,
		&target.ExternalID, &target.Path, &target.Name, &target.MediaType, &target.ETag, &target.Bytes,
		&target.ModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return localOriginalTarget{}, ErrNotFound
	}
	if err != nil {
		return localOriginalTarget{}, fmt.Errorf("resolve local source original: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return localOriginalTarget{}, fmt.Errorf("commit local source original resolution: %w", err)
	}
	return target, nil
}

func (repository *Repository) listLocalMaterializations(ctx context.Context, session identity.Session, bindingID,
	objectID string, limit int,
) ([]Materialization, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(objectID) || limit < 1 || limit > 100 {
		return nil, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin local source materialization listing: %w", err)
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
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id AND binding.kind = 'local_readonly'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $3::uuid
		JOIN carlina.users AS creator ON creator.user_id = binding.created_by
		JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
		WHERE binding.source_binding_id = $1::uuid AND o.source_object_id = $2::uuid
		  AND sm.source_binding_id = binding.source_binding_id
		  AND binding.state = 'active' AND binding.runtime_available AND membership.state = 'active'
		  AND creator.state = 'active' AND creator_membership.state = 'active'
		  AND creator_membership.role IN ('owner', 'manager', 'contributor')
		  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false AND decision.action = 'include'
		ORDER BY sm.created_at DESC, sm.materialization_id DESC
		LIMIT $4`, bindingID, objectID, session.User.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list local source materializations: %w", err)
	}
	defer rows.Close()
	materializations := make([]Materialization, 0)
	for rows.Next() {
		materialization, err := scanMaterialization(rows)
		if err != nil {
			return nil, fmt.Errorf("scan local source materialization: %w", err)
		}
		materializations = append(materializations, materialization)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate local source materializations: %w", err)
	}
	if len(materializations) == 0 {
		var exists bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM carlina.source_objects AS o
				JOIN carlina.source_bindings AS binding
				  ON binding.source_binding_id = o.source_binding_id AND binding.kind = 'local_readonly'
				JOIN carlina.source_selection_policies AS policy
				  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
				JOIN carlina.source_selection_decisions AS decision
				  ON decision.source_object_id = o.source_object_id AND decision.policy_id = policy.policy_id
				 AND decision.source_binding_id = binding.source_binding_id
				JOIN carlina.library_memberships AS membership
				  ON membership.library_id = binding.library_id AND membership.user_id = $3::uuid
				JOIN carlina.users AS creator ON creator.user_id = binding.created_by
				JOIN carlina.library_memberships AS creator_membership
				  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
				WHERE binding.source_binding_id = $1::uuid AND o.source_object_id = $2::uuid
				  AND binding.state = 'active' AND binding.runtime_available AND membership.state = 'active'
				  AND creator.state = 'active' AND creator_membership.state = 'active'
				  AND creator_membership.role IN ('owner', 'manager', 'contributor')
				  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false AND decision.action = 'include'
			)`, bindingID, objectID, session.User.ID).Scan(&exists); err != nil {
			return nil, fmt.Errorf("validate empty local source materialization listing: %w", err)
		} else if !exists {
			return nil, ErrNotFound
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit local source materialization listing: %w", err)
	}
	return materializations, nil
}

func (repository *Repository) materializationProvider(ctx context.Context, materializationID string) (string, error) {
	if !uuidPattern.MatchString(materializationID) {
		return "", ErrInvalidInput
	}
	var kind string
	err := repository.pool.QueryRow(ctx, `
		SELECT binding.kind
		FROM carlina.source_materializations AS materialization
		JOIN carlina.source_objects AS object ON object.source_object_id = materialization.source_object_id
		JOIN carlina.source_bindings AS binding ON binding.source_binding_id = object.source_binding_id
		WHERE materialization.materialization_id = $1::uuid`, materializationID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load source materialization provider: %w", err)
	}
	return kind, nil
}

func (repository *Repository) loadLocalMaterializationTarget(ctx context.Context, lease jobs.Lease,
	materializationID string,
) (materializationTarget, error) {
	if !uuidPattern.MatchString(materializationID) || !uuidPattern.MatchString(lease.JobID) ||
		!uuidPattern.MatchString(lease.Token) || strings.TrimSpace(lease.WorkerID) == "" {
		return materializationTarget{}, ErrNotFound
	}
	var target materializationTarget
	err := repository.pool.QueryRow(ctx, `
		SELECT sm.materialization_id::text, o.source_object_id::text, ''::text,
			sm.asset_id::text, sm.library_id::text, d.backend_key,
			''::text, clock_timestamp(), ''::text,
			o.path, sm.source_name, sm.source_media_type, sm.source_etag, sm.source_byte_length, sm.source_modified_at,
			binding.kind, binding.source_binding_id::text, binding.root_reference, binding.root_fingerprint,
			o.external_id
		FROM carlina.source_materializations AS sm
		JOIN carlina.source_assets AS sa
		  ON sa.source_object_id = sm.source_object_id AND sa.asset_id = sm.asset_id
		 AND sa.library_id = sm.library_id
		JOIN carlina.source_objects AS o ON o.source_object_id = sm.source_object_id
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id AND binding.kind = 'local_readonly'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.users AS creator ON creator.user_id = binding.created_by
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = binding.created_by
		JOIN carlina.libraries AS library ON library.library_id = binding.library_id
		JOIN carlina.stores AS d ON d.store_id = library.derivative_store_id
		JOIN carlina.jobs AS job ON job.job_id = sm.materialization_job_id
		WHERE sm.materialization_id = $1::uuid AND sm.materialization_job_id = $2::uuid
		  AND sm.state = 'requested' AND o.state = 'active' AND o.mutation_state = 'active' AND NOT o.is_collection
		  AND o.etag = sm.source_etag AND o.content_length = sm.source_byte_length
		  AND o.media_type = sm.source_media_type AND o.name = sm.source_name
		  AND o.modified_at IS NOT DISTINCT FROM sm.source_modified_at
		  AND binding.state = 'active' AND binding.runtime_available
		  AND decision.action = 'include' AND sm.source_binding_id = binding.source_binding_id
		  AND sa.source_binding_id = binding.source_binding_id
		  AND sm.selection_policy_id = policy.policy_id
		  AND sm.selection_generation = binding.selection_generation
		  AND sm.selection_digest = policy.definition_digest
		  AND creator.state = 'active' AND membership.state = 'active'
		  AND membership.role IN ('owner', 'manager', 'contributor')
		  AND d.kind = 'local' AND d.state = 'active'
		  AND job.queue = 'source' AND job.kind = 'source.materialize' AND job.state = 'running'
		  AND job.lease_owner = $3 AND job.lease_token = $4::uuid
		  AND job.lease_expires_at > clock_timestamp() AND job.cancel_requested_at IS NULL`,
		materializationID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&target.MaterializationID, &target.SourceObjectID, &target.GrantID,
		&target.AssetID, &target.LibraryID, &target.BackendKey,
		&target.ConnectorID, &target.ConnectorUpdated, &target.CanonicalUserID,
		&target.Path, &target.Name, &target.MediaType, &target.ETag, &target.Bytes, &target.ModifiedAt,
		&target.Kind, &target.SourceBindingID, &target.RootID, &target.RootFingerprint, &target.ExternalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return materializationTarget{}, ErrNotFound
	}
	if err != nil {
		return materializationTarget{}, fmt.Errorf("load local source materialization target: %w", err)
	}
	return target, nil
}
