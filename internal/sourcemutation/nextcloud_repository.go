package sourcemutation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

// nextcloudTarget is deliberately package-private. It contains private DAV
// facts only for the source-owned worker adapter and must never become an API
// or audit projection.
type nextcloudTarget struct {
	MutationID, AssetID, LibraryID, RevisionID                string
	SourceBindingID, SourceGrantID, ConnectorID, CredentialID string
	SourceObjectID, FileID, Path, Name, ETag, MediaType       string
	Bytes, ExecutionGeneration, ObjectGeneration              int64
	ModifiedAt                                                *time.Time
	Permissions                                               string
}

// applyNextcloudOnce publishes an immutable DAV command and immediately fences
// both its object head and binding authority. No request reaches DAV here.
func (r *Repository) applyNextcloudOnce(ctx context.Context, tx pgx.Tx, actor Actor, in Input, commandDigest string, a asset) (Status, error) {
	if !a.writable {
		return Status{}, ErrAccessDenied
	}
	replay, err := findReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
	if err != nil {
		return Status{}, err
	}
	if replay.found {
		if replay.digest != commandDigest {
			return Status{}, ErrReplayConflict
		}
		s, err := readStatus(ctx, tx, a)
		if err != nil {
			return Status{}, err
		}
		s.Replayed = true
		return s, nil
	}
	if a.generation != in.ExpectedGeneration || a.revisionID != in.ExpectedRevisionID {
		return Status{}, ErrGeneration
	}
	if (in.Operation == Trash && a.state != Active) || (in.Operation == Restore && a.state != Trashed) {
		return Status{}, ErrGeneration
	}
	var t nextcloudTarget
	var objectGeneration, authorityRevision, grantRevision, attachmentGeneration, selectionGeneration int64
	var priorMutationID *string
	err = tx.QueryRow(ctx, `
		SELECT sa.source_binding_id::text,sa.source_grant_id::text,sa.connector_account_id::text,credential.credential_id::text,
		       so.source_object_id::text,substring(so.external_id FROM 8),so.path,so.name,so.etag,so.media_type,so.content_length,so.modified_at,so.permissions,
		       so.mutation_generation,COALESCE(last_target.restore_from_mutation_id,so.mutation_id)::text,sb.authority_revision,sg.grant_revision,a.source_attachment_generation,
		       sb.active_policy_id::text,sb.selection_generation,sp.definition_digest
		FROM carlina.assets a
		JOIN carlina.source_assets sa ON sa.asset_id=a.asset_id AND sa.library_id=a.library_id
		JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id
		-- After a restore that failed, this is the trash that it started from.
		LEFT JOIN carlina.nextcloud_mutation_targets last_target ON last_target.mutation_id=so.mutation_id
		JOIN carlina.source_materializations sm ON sm.source_object_id=so.source_object_id AND sm.source_binding_id=sa.source_binding_id AND sm.asset_id=sa.asset_id AND sm.library_id=sa.library_id
		JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav'
		JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id
		JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id
		JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id
		JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id
		JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
		JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=a.library_id AND owner_membership.user_id=ca.user_id
		JOIN carlina.users actor_user ON actor_user.user_id=$4::uuid
		JOIN carlina.library_memberships actor_membership ON actor_membership.library_id=a.library_id AND actor_membership.user_id=actor_user.user_id
		JOIN carlina.connector_credentials credential ON credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password'
		WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid AND a.current_revision_id=$3::uuid
		  AND sa.source_binding_id=sb.source_binding_id AND sa.source_grant_id=sg.source_grant_id AND sa.connector_account_id=ca.connector_account_id
		  AND so.identity_kind='fileid' AND left(so.external_id,7)='fileid:' AND length(so.external_id)>7
		  AND so.state='active' AND NOT so.is_collection
		  AND so.mutation_state=CASE WHEN $5='trash' THEN 'active' ELSE 'trashed' END
		  AND ($5='trash' OR EXISTS (
			SELECT 1 FROM carlina.source_mutation_intents prior
			JOIN carlina.nextcloud_mutation_remote_states prior_state ON prior_state.mutation_id=prior.mutation_id AND prior_state.state='verified'
			JOIN carlina.nextcloud_mutation_remote_evidence prior_evidence ON prior_evidence.mutation_id=prior.mutation_id AND prior_evidence.evidence_kind='trashbin_verified'
			WHERE prior.mutation_id=COALESCE(last_target.restore_from_mutation_id,so.mutation_id) AND prior.operation='trash' AND prior.target_kind='nextcloud_dav'
		  ))
		  AND so.etag IS NOT NULL AND so.content_length IS NOT NULL AND so.media_type IS NOT NULL
		  AND sm.state='cached' AND sm.revision_id=a.current_revision_id AND sm.source_etag=so.etag AND sm.source_byte_length=so.content_length AND sm.source_media_type=so.media_type
		  AND sm.source_name=so.name AND sm.source_modified_at IS NOT DISTINCT FROM so.modified_at
		  AND sb.state='active' AND sb.runtime_available AND sg.state='active' AND sg.grant_revision=sb.authority_revision
		  AND sd.action='include' AND ca.user_id=$4::uuid AND ca.state='active' AND ca.server_url=`+nextcloudsettings.SavedAddressSQL+`
		  AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor')
		  AND actor_user.state='active' AND actor_membership.state='active' AND actor_membership.role IN ('owner','manager','contributor')
		  AND credential.state='active' AND position('D' in upper(coalesce(so.permissions,'')))>0
		  AND coalesce(ca.capabilities #>> '{files,undelete}','false')='true'
		FOR UPDATE OF a,sa,so,sb,sg,sp,sd,ca,owner_membership,actor_membership,credential
		FOR SHARE OF owner_user,actor_user
	`, a.assetID, a.libraryID, a.revisionID, actor.UserID, string(in.Operation)).Scan(
		&t.SourceBindingID, &t.SourceGrantID, &t.ConnectorID, &t.CredentialID, &t.SourceObjectID, &t.FileID, &t.Path, &t.Name, &t.ETag, &t.MediaType, &t.Bytes, &t.ModifiedAt, &t.Permissions,
		&objectGeneration, &priorMutationID, &authorityRevision, &grantRevision, &attachmentGeneration, new(string), &selectionGeneration, new(string),
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrUnsupported
	}
	if err != nil {
		return Status{}, fmt.Errorf("lock nextcloud source mutation authority: %w", err)
	}
	if attachmentGeneration < 1 || authorityRevision != grantRevision {
		return Status{}, ErrGeneration
	}

	// Re-read the private selection fields after locking in a small stable row;
	// keeping the large authorization query free of public aliases avoids future
	// accidental leakage into browser-facing structs.
	var policyID, selectionDigest string
	if err = tx.QueryRow(ctx, `SELECT active_policy_id::text,(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=active_policy_id) FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, t.SourceBindingID).Scan(&policyID, &selectionDigest); err != nil {
		return Status{}, err
	}

	t.AssetID, t.LibraryID, t.RevisionID = a.assetID, a.libraryID, a.revisionID
	t.ExecutionGeneration = a.generation + 1
	if in.Operation == Trash {
		// The active source object retains the last terminal mutation identity.
		// Only a restore may bind that prior verified trash as its provenance;
		// carrying a completed restore into a later trash would publish a false
		// restore edge and is rejected by the deferred database validator.
		priorMutationID = nil
	}
	mutationID, err := r.insertNextcloudIntent(ctx, tx, actor, in, commandDigest, a)
	if err != nil {
		return Status{}, err
	}
	t.MutationID = mutationID
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_targets(mutation_id,library_id,source_binding_id,source_grant_id,connector_account_id,credential_id,source_object_id,restore_from_mutation_id,source_attachment_generation,binding_authority_revision,grant_revision,selection_policy_id,selection_generation,selection_digest,file_id,source_path,source_name,source_etag,source_byte_length,source_media_type,source_modified_at,source_permissions) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::uuid,$7::uuid,$8::uuid,$9,$10,$11,$12::uuid,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)`, mutationID, a.libraryID, t.SourceBindingID, t.SourceGrantID, t.ConnectorID, t.CredentialID, t.SourceObjectID, priorMutationID, attachmentGeneration, authorityRevision+1, grantRevision+1, policyID, selectionGeneration, selectionDigest, t.FileID, t.Path, t.Name, t.ETag, t.Bytes, t.MediaType, t.ModifiedAt, t.Permissions); err != nil {
		return Status{}, fmt.Errorf("pin nextcloud mutation target: %w", err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_remote_states(mutation_id) VALUES($1::uuid)`, mutationID); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_credential_holds(mutation_id,credential_id) VALUES($1::uuid,$2::uuid)`, mutationID, t.CredentialID); err != nil {
		return Status{}, err
	}
	grantUpdate, err := tx.Exec(ctx, `UPDATE carlina.source_grants SET grant_revision=grant_revision+1,updated_at=clock_timestamp() WHERE source_grant_id=$1::uuid AND grant_revision=$2 AND state='active'`, t.SourceGrantID, grantRevision)
	if err != nil {
		return Status{}, err
	}
	if grantUpdate.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	bindingUpdate, err := tx.Exec(ctx, `UPDATE carlina.source_bindings SET authority_revision=authority_revision+1,updated_at=clock_timestamp() WHERE source_binding_id=$1::uuid AND authority_revision=$2 AND state='active'`, t.SourceBindingID, authorityRevision)
	if err != nil {
		return Status{}, err
	}
	if bindingUpdate.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	pending := TrashPending
	objectPending := "trash_pending"
	if in.Operation == Restore {
		pending = RestorePending
		objectPending = "restore_pending"
	}
	objectUpdate, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET mutation_generation=$3,mutation_state=$4,mutation_id=$5::uuid,updated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid AND mutation_generation=$6`, t.SourceObjectID, t.SourceBindingID, objectGeneration+1, objectPending, mutationID, objectGeneration)
	if err != nil {
		return Status{}, err
	}
	if objectUpdate.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	if _, err = r.jobs.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: "source", Kind: "source.mutation", Payload: mutationPayload(mutationID, a.generation+1), Priority: 900, IdempotencyKey: "source.mutation." + mutationID, MaxAttempts: 5}); err != nil {
		return Status{}, err
	}
	if err = insertEvent(ctx, tx, mutationID, a, in.Operation, "requested", a.state, pending, ""); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, actor, a.libraryID, mutationID, in.Operation, "requested", a.generation+1); err != nil {
		return Status{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE carlina.assets SET state=$4,lifecycle_generation=$3,lifecycle_mutation_id=$5::uuid,trashed_at=CASE WHEN $4='active' THEN NULL ELSE COALESCE(trashed_at,clock_timestamp()) END,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND library_id=$2::uuid AND lifecycle_generation=$6 AND state=$7`, a.assetID, a.libraryID, a.generation+1, string(pending), mutationID, a.generation, string(a.state))
	if err != nil {
		return Status{}, err
	}
	if result.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	if err = advanceTrashProjection(ctx, tx, a.libraryID); err != nil {
		return Status{}, err
	}
	a.generation++
	a.state = pending
	s, err := readStatus(ctx, tx, a)
	if err != nil {
		return Status{}, err
	}
	return s, nil
}

func (r *Repository) insertNextcloudIntent(ctx context.Context, tx pgx.Tx, actor Actor, in Input, d string, a asset) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO carlina.source_mutation_intents(asset_id,library_id,observed_revision_id,execution_generation,operation,target_kind,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,'nextcloud_dav',$6::uuid,$7::uuid,$8,$9,$10) RETURNING mutation_id::text`, a.assetID, a.libraryID, a.revisionID, a.generation+1, string(in.Operation), actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, d).Scan(&id)
	return id, err
}
