package source

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// SourceInputAdmission reserves aggregate temporary-input capacity for the
// exact producer lease before source bytes are read. The acquisition pipeline
// may call Admit again while preparing the same lease; implementations must
// make that admission idempotent for the producer.
type SourceInputAdmission interface {
	Admit(context.Context, jobs.Lease, string, int64) error
}

// SourceInputOriginal is an authorized stream for reacquiring one immutable
// externally-owned revision. ExpectedSHA256 comes from that immutable revision;
// the caller must verify the complete stream before committing staged bytes.
// Selection fields snapshot the current policy for the caller's publication
// fence and deliberately do not reuse the materialization's historical policy.
type SourceInputOriginal struct {
	MaterializationOriginal
	RevisionID          string
	ExpectedSHA256      string
	SelectionPolicyID   string
	SelectionGeneration int64
	SelectionDigest     string
}

type sourceInputTarget struct {
	materializationTarget
	RevisionID          string
	ExpectedSHA256      string
	SelectionPolicyID   string
	SelectionGeneration int64
	SelectionDigest     string
}

// OpenSourceInput reopens the exact current source observation for a fenced
// source.input worker job. The returned Body belongs to the caller and must be
// closed on every path. It is not part of the HTTP-facing source.Service API.
func (coordinator *Coordinator) OpenSourceInput(ctx context.Context, lease jobs.Lease,
	revisionID string,
) (SourceInputOriginal, error) {
	target, err := coordinator.repository.loadSourceInputTarget(ctx, lease, revisionID)
	if err != nil {
		return SourceInputOriginal{}, err
	}
	if coordinator.sourceInputAdmission != nil {
		if err := coordinator.sourceInputAdmission.Admit(ctx, lease, target.BackendKey, target.Bytes); err != nil {
			return SourceInputOriginal{}, err
		}
	}

	var original MaterializationOriginal
	switch target.Kind {
	case "nextcloud_dav":
		original, err = coordinator.openDAVMaterializationTarget(ctx, target.materializationTarget)
	case "local_readonly":
		original, err = coordinator.openLocalMaterializationTarget(ctx, target.materializationTarget)
	default:
		return SourceInputOriginal{}, ErrNotFound
	}
	if err != nil {
		return SourceInputOriginal{}, err
	}
	return SourceInputOriginal{
		MaterializationOriginal: original,
		RevisionID:              target.RevisionID,
		ExpectedSHA256:          target.ExpectedSHA256,
		SelectionPolicyID:       target.SelectionPolicyID,
		SelectionGeneration:     target.SelectionGeneration,
		SelectionDigest:         target.SelectionDigest,
	}, nil
}

func (repository *Repository) loadSourceInputTarget(ctx context.Context, lease jobs.Lease,
	revisionID string,
) (sourceInputTarget, error) {
	if !uuidPattern.MatchString(revisionID) || !uuidPattern.MatchString(lease.JobID) ||
		!uuidPattern.MatchString(lease.Token) || strings.TrimSpace(lease.WorkerID) == "" {
		return sourceInputTarget{}, ErrNotFound
	}
	var target sourceInputTarget
	err := repository.pool.QueryRow(ctx, `
		SELECT sm.materialization_id::text, object.source_object_id::text,
			COALESCE(source_grant.source_grant_id::text, ''), asset.asset_id::text,
			asset.library_id::text, derivative_store.backend_key,
			COALESCE(connector.connector_account_id::text, ''),
			COALESCE(connector.updated_at, 'epoch'::timestamptz),
			COALESCE(connector.external_subject, ''), object.path,
		revision.source_filename, revision.media_type, COALESCE(object.etag, ''),
			COALESCE(object.content_length, -1), revision.source_modified_at,
			binding.kind, binding.source_binding_id::text,
			COALESCE(binding.root_reference, ''), COALESCE(binding.root_fingerprint, ''),
			COALESCE(object.external_id, ''), revision.revision_id::text,
		revision.sha256, policy.policy_id::text, binding.selection_generation,
		policy.definition_digest
		FROM carlina.source_revision_inputs AS input
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = input.revision_id
		 AND revision.library_id = input.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id = revision.asset_id
		 AND asset.library_id = revision.library_id
		 AND asset.current_revision_id = revision.revision_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.source_materializations AS sm
		  ON sm.materialization_id = input.materialization_id
		 AND sm.revision_id = revision.revision_id
		 AND sm.library_id = revision.library_id
		JOIN carlina.source_assets AS source_asset
		  ON source_asset.asset_id = asset.asset_id
		 AND source_asset.library_id = asset.library_id
		 AND source_asset.source_object_id = sm.source_object_id
		JOIN carlina.source_objects AS object
		  ON object.source_object_id = source_asset.source_object_id
		 AND object.library_id = source_asset.library_id
		 AND object.source_binding_id = source_asset.source_binding_id
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_asset.source_binding_id
		 AND binding.library_id = source_asset.library_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = object.source_object_id
		 AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.libraries AS library
		  ON library.library_id = asset.library_id
		JOIN carlina.stores AS derivative_store
		  ON derivative_store.store_id = library.derivative_store_id
		JOIN carlina.jobs AS job
		  ON job.job_id = input.acquisition_job_id
		LEFT JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = object.source_grant_id
		 AND source_grant.connector_account_id = object.connector_account_id
		 AND source_grant.library_id = object.library_id
		LEFT JOIN carlina.connector_accounts AS connector
		  ON connector.connector_account_id = object.connector_account_id
		LEFT JOIN carlina.users AS source_owner
		  ON source_owner.user_id = COALESCE(connector.user_id, binding.created_by)
		LEFT JOIN carlina.library_memberships AS source_owner_membership
		  ON source_owner_membership.library_id = binding.library_id
		 AND source_owner_membership.user_id = COALESCE(connector.user_id, binding.created_by)
		LEFT JOIN carlina.connector_credentials AS source_credential
		  ON source_credential.connector_account_id = connector.connector_account_id
		 AND source_credential.secret_kind = 'app_password'
		WHERE input.revision_id = $1::uuid
		  AND input.library_id = asset.library_id
		  AND input.materialization_id = sm.materialization_id
		  AND input.acquisition_job_id = $2::uuid
		  AND input.acquisition_generation > 0
		  AND job.queue = 'source' AND job.kind = 'source.input'
		  AND job.state = 'running' AND job.lease_owner = $3
		  AND job.lease_token = $4::uuid
		  AND job.lease_expires_at > clock_timestamp()
		  AND job.cancel_requested_at IS NULL
		  AND asset.state = 'active'
		  AND revision.state IN ('pending_metadata', 'ready')
		  AND current_revision_blob.state = 'available'
		  AND current_revision_blob.purpose = 'source'
		  AND current_revision_blob.byte_length = revision.byte_length
		  AND current_revision_blob.media_type = revision.media_type
		  AND current_revision_blob.sha256 = revision.sha256
		  AND derivative_store.kind = 'local' AND derivative_store.state = 'active'
		  AND sm.state = 'cached' AND sm.revision_id = revision.revision_id
		  AND sm.source_etag = object.etag
		  AND sm.source_byte_length = object.content_length
		  AND sm.source_media_type = object.media_type
		  AND sm.source_name = object.name
		  AND sm.source_modified_at IS NOT DISTINCT FROM object.modified_at
		  AND revision.source_filename = object.name
		  AND revision.source_modified_at IS NOT DISTINCT FROM object.modified_at
		  AND revision.byte_length = object.content_length
		  AND revision.media_type = object.media_type
		  AND binding.state = 'active' AND decision.action = 'include'
		  AND binding.kind IN ('nextcloud_dav', 'local_readonly')
		  AND (
			(binding.kind = 'nextcloud_dav'
			 AND binding.nextcloud_source_grant_id = source_grant.source_grant_id
			 AND binding.source_binding_id = source_grant.source_grant_id
			 AND source_grant.state = 'active'
			 AND connector.provider = 'nextcloud' AND connector.state = 'active'
			 AND source_owner.state = 'active'
			 AND source_owner_membership.state = 'active'
			 AND source_credential.state = 'active')
			OR
			(binding.kind = 'local_readonly' AND binding.runtime_available
			 AND source_owner.state = 'active'
			 AND source_owner_membership.state = 'active'
			 AND source_owner_membership.role IN ('owner', 'manager', 'contributor'))
		  )
		  AND `+access.CurrentAssetSourceVisibilitySQL,
		revisionID, lease.JobID, lease.WorkerID, lease.Token).Scan(
		&target.MaterializationID, &target.SourceObjectID, &target.GrantID,
		&target.AssetID, &target.LibraryID, &target.BackendKey,
		&target.ConnectorID, &target.ConnectorUpdated, &target.CanonicalUserID,
		&target.Path, &target.Name, &target.MediaType, &target.ETag, &target.Bytes,
		&target.ModifiedAt, &target.Kind, &target.SourceBindingID,
		&target.RootID, &target.RootFingerprint, &target.ExternalID,
		&target.RevisionID, &target.ExpectedSHA256, &target.SelectionPolicyID,
		&target.SelectionGeneration, &target.SelectionDigest)
	if errors.Is(err, pgx.ErrNoRows) {
		return sourceInputTarget{}, ErrNotFound
	}
	if err != nil {
		return sourceInputTarget{}, fmt.Errorf("load source input acquisition target: %w", err)
	}
	return target, nil
}
