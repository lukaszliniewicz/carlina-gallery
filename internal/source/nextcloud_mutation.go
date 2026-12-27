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
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const nextcloudMutationRemoteBudget = 40 * time.Second

// pinnedMutationCredentialLoader is intentionally narrower than the ordinary
// worker loader.  A mutation that has crossed request_started must be able to
// resolve the immutable credential it pinned even after a routine rotation;
// it must never silently fall back to the connector's newest credential.
type pinnedMutationCredentialLoader interface {
	LoadNextcloudCredentialForPinnedMutation(context.Context, string, string) (identity.ConnectorCredential, error)
}

// NextcloudMutationPublication is the concrete source-owned implementation of
// sourcemutation's private terminal-publication capability. It deliberately
// contains no URL, credential, generation, or serializable data.
type NextcloudMutationPublication = OriginPublication

// PreflightNextcloudMutation observes only the exact object which the durable
// target already pins. It runs before the processor persists request_started:
// a definite stale object, revoked D permission, or missing persisted Trashbin
// entry therefore remains safely rollbackable as not_sent.
func (coordinator *Coordinator) PreflightNextcloudMutation(ctx context.Context, request sourcemutation.NextcloudMutationRequest) error {
	remoteCtx, client, credential, _, release, err := coordinator.openNextcloudMutationClient(ctx, request)
	if err != nil {
		return err
	}
	defer release()
	return preflightNextcloudMutation(remoteCtx, client, credential, request)
}

func preflightNextcloudMutation(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) error {
	if request.Operation == sourcemutation.Trash {
		stat, statErr := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVObjectStatRequest{Path: request.Path})
		if statErr != nil || stat.FileID != request.FileID || stat.ETag != request.ETag || stat.Bytes != request.Bytes || stat.MediaType != request.MediaType || !sameModified(stat.ModifiedAt, request.ModifiedAt) || (request.Permissions != "" && stat.Permissions != request.Permissions) || !strings.Contains(strings.ToUpper(stat.Permissions), "D") {
			return sourcemutation.ErrRemoteTruthUncertain
		}
		return nil
	}
	if request.Operation == sourcemutation.Restore {
		if _, listErr := findExactTrashEntry(ctx, client, credential, request); listErr != nil {
			return sourcemutation.ErrRemoteTruthUncertain
		}
		return nil
	}
	return sourcemutation.ErrRemoteTruthUncertain
}

func sameModified(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

// PreflightAndExecuteNextcloudMutation keeps the prepared client, credential
// and remote slot alive across the marker callback. Thus only a crash or DAV
// ambiguity, not a mundane second credential/slot acquisition, can leave a
// request_started command requiring truth reconciliation. Its result couples
// evidence to the exact origin fence which must authorize terminal persistence.
func (coordinator *Coordinator) PreflightAndExecuteNextcloudMutation(ctx context.Context, request sourcemutation.NextcloudMutationRequest, markStarted func(context.Context) error) (sourcemutation.NextcloudMutationExecution, error) {
	if markStarted == nil {
		return sourcemutation.NextcloudMutationExecution{}, sourcemutation.ErrRemoteTruthUncertain
	}
	remoteCtx, client, credential, publication, release, err := coordinator.openNextcloudMutationClient(ctx, request)
	if err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	defer release()
	if err = preflightNextcloudMutation(remoteCtx, client, credential, request); err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	if err = markStarted(remoteCtx); err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	if request.Operation == sourcemutation.Trash {
		evidence, executeErr := executeNextcloudTrash(remoteCtx, client, credential, request)
		return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, executeErr
	}
	if request.Operation == sourcemutation.Restore {
		evidence, executeErr := executeNextcloudRestore(remoteCtx, client, credential, request)
		return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, executeErr
	}
	return sourcemutation.NextcloudMutationExecution{}, sourcemutation.ErrRemoteTruthUncertain
}

// PlanRestoredMaterialization is source-owned even though the mutation
// processor owns the surrounding terminal transaction. The terminal writer
// first quarantines the restored object. This method applies the current root
// and immutable selection policy to that exact fresh DAV observation, then
// atomically publishes a current included object and ordinary fenced cache
// work. Revocation after a remote effect is a safe hidden no-op, never a
// reason to lose already-proved remote truth.
func (coordinator *Coordinator) PlanRestoredMaterialization(ctx context.Context, tx pgx.Tx, request sourcemutation.NextcloudMutationRequest, evidence sourcemutation.NextcloudMutationEvidence) error {
	if coordinator.repository == nil || evidence.NotApplied || evidence.ObservedETag == "" || evidence.ObservedBytes < 1 || evidence.ObservedMediaType == "" || request.ActorUserID == "" {
		return sourcemutation.ErrRemoteTruthUncertain
	}
	included, err := coordinator.qualifyRestoredObject(ctx, tx, request, evidence)
	if err != nil {
		return err
	}
	if !included {
		return nil
	}
	var sourceBindingID, sourceGrantID, connectorID, libraryID, policyID, selectionDigest string
	var selectionGeneration int64
	if err = tx.QueryRow(ctx, `
		SELECT binding.source_binding_id::text, binding.nextcloud_source_grant_id::text,
			source_grant.connector_account_id::text, binding.library_id::text,
			binding.active_policy_id::text, binding.selection_generation,
			policy.definition_digest
		FROM carlina.source_objects AS object
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id=object.source_binding_id
		 AND binding.library_id=object.library_id
		JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id=binding.nextcloud_source_grant_id
		 AND source_grant.connector_account_id=$3::uuid
		 AND source_grant.source_grant_id=$4::uuid
		 AND source_grant.state='active'
		JOIN carlina.source_assets AS source_asset
		  ON source_asset.source_object_id=object.source_object_id
		 AND source_asset.source_binding_id=binding.source_binding_id
		 AND source_asset.source_grant_id=source_grant.source_grant_id
		 AND source_asset.connector_account_id=source_grant.connector_account_id
		 AND source_asset.library_id=binding.library_id
		JOIN carlina.source_mutation_intents AS intent
		  ON intent.mutation_id=$5::uuid
		 AND intent.asset_id=source_asset.asset_id
		 AND intent.library_id=source_asset.library_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id=binding.active_policy_id
		 AND policy.source_binding_id=binding.source_binding_id
		WHERE object.source_object_id=$1::uuid
		  AND binding.source_binding_id=$2::uuid
		  AND binding.state='active'`, request.SourceObjectID, request.SourceBindingID, request.ConnectorID,
		request.SourceGrantID, request.MutationID).
		Scan(&sourceBindingID, &sourceGrantID, &connectorID, &libraryID, &policyID,
			&selectionGeneration, &selectionDigest); err != nil {
		return err
	}
	authority := nextcloudUploadAuthority{
		sourceBindingID:     sourceBindingID,
		grantID:             sourceGrantID,
		connectorID:         connectorID,
		libraryID:           libraryID,
		selectionPolicyID:   policyID,
		selectionGeneration: selectionGeneration,
		selectionDigest:     selectionDigest,
	}
	object := normalizedVerifiedNextcloudUploadObject{
		externalID:   nextcloudFileExternalID(evidence.RemoteFileID),
		identityKind: "fileid",
		path:         evidence.ObservedPath,
		name:         evidence.ObservedName,
		etag:         evidence.ObservedETag,
		bytes:        evidence.ObservedBytes,
		mediaType:    evidence.ObservedMediaType,
		modifiedAt:   evidence.ObservedModifiedAt,
		permissions:  evidence.ObservedPermissions,
	}
	_, _, _, err = coordinator.repository.requestTargetedMaterialization(ctx, tx, authority,
		identity.Session{User: identity.User{ID: request.ActorUserID}}, request.SourceObjectID, object)
	return err
}

// qualifyRestoredObject is a bounded targeted source requalification. It
// locks live source authority, evaluates the current immutable policy rather
// than trusting the command-time decision, and updates the current decision
// and source observation together. Outside-root, excluded, or revoked cases
// remain quarantined and are intentionally not materialized.
func (coordinator *Coordinator) qualifyRestoredObject(ctx context.Context, tx pgx.Tx, request sourcemutation.NextcloudMutationRequest, evidence sourcemutation.NextcloudMutationEvidence) (bool, error) {
	var rootPath, bindingID, policyID string
	err := tx.QueryRow(ctx, `
		SELECT source_grant.root_path,binding.source_binding_id::text,policy.policy_id::text
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_grants AS source_grant ON source_grant.source_grant_id=binding.nextcloud_source_grant_id AND source_grant.source_grant_id=$2::uuid AND source_grant.connector_account_id=$3::uuid
		JOIN carlina.source_selection_policies AS policy ON policy.policy_id=binding.active_policy_id AND policy.source_binding_id=binding.source_binding_id
		JOIN carlina.connector_accounts AS connector ON connector.connector_account_id=source_grant.connector_account_id
		JOIN carlina.users AS owner ON owner.user_id=connector.user_id
		JOIN carlina.library_memberships AS membership ON membership.library_id=binding.library_id AND membership.user_id=connector.user_id
		WHERE binding.source_binding_id=$1::uuid AND binding.kind='nextcloud_dav' AND binding.state='active'
		  AND source_grant.state='active' AND connector.provider='nextcloud' AND connector.state='active' AND connector.user_id=binding.created_by
		  AND owner.state='active' AND membership.state='active' AND membership.role IN ('owner','manager','contributor')
		  AND EXISTS(SELECT 1 FROM carlina.connector_credentials credential WHERE credential.connector_account_id=connector.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active')
		FOR UPDATE OF binding,source_grant,policy,connector,owner,membership`, request.SourceBindingID, request.SourceGrantID, request.ConnectorID).Scan(&rootPath, &bindingID, &policyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock restored source qualification authority: %w", err)
	}
	relativePath, err := RootRelativeSelectionPath(rootPath, evidence.ObservedPath)
	if err != nil {
		return false, nil
	}
	policy, err := loadSelectionPolicy(ctx, tx, bindingID, policyID)
	if err != nil {
		return false, err
	}
	selection, err := compileStoredSelection(policy)
	if err != nil {
		return false, err
	}
	decision, err := selection.Decide(relativePath)
	if err != nil {
		return false, err
	}
	var winningOrdinal any
	if decision.WinningRule != nil {
		winningOrdinal = decision.WinningRule.Ordinal
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_selection_decisions(source_object_id,policy_id,source_binding_id,normalized_path,action,winning_rule_ordinal,evaluated_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,clock_timestamp()) ON CONFLICT(source_object_id,policy_id) DO UPDATE SET source_binding_id=EXCLUDED.source_binding_id,normalized_path=EXCLUDED.normalized_path,action=EXCLUDED.action,winning_rule_ordinal=EXCLUDED.winning_rule_ordinal,evaluated_at=EXCLUDED.evaluated_at`, request.SourceObjectID, policyID, bindingID, relativePath, decision.Action, winningOrdinal); err != nil {
		return false, fmt.Errorf("persist restored source selection decision: %w", err)
	}
	if !decision.Included {
		return false, nil
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET external_id=$3,path=$4,name=$5,etag=$6,content_length=$7,media_type=$8,modified_at=$9,permissions=$10,state='active',missing_at=NULL,updated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid AND mutation_id=$11::uuid AND mutation_state='active'`, request.SourceObjectID, bindingID, nextcloudFileExternalID(evidence.RemoteFileID), evidence.ObservedPath, evidence.ObservedName, evidence.ObservedETag, evidence.ObservedBytes, evidence.ObservedMediaType, evidence.ObservedModifiedAt, evidence.ObservedPermissions, request.MutationID)
	if err != nil {
		return false, fmt.Errorf("publish restored source qualification: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, sourcemutation.ErrRemoteTruthUncertain
	}
	return true, nil
}

// ExecuteNextcloudMutation implements sourcemutation.NextcloudMutationAdapter.
// The returned private evidence must remain coupled to its exact-origin
// publication capability until sourcemutation's terminal writer revalidates it.
func (coordinator *Coordinator) ExecuteNextcloudMutation(ctx context.Context, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
	remoteCtx, client, credential, publication, release, err := coordinator.openNextcloudMutationClient(ctx, request)
	if err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	defer release()
	if request.Operation == sourcemutation.Trash {
		evidence, executeErr := executeNextcloudTrash(remoteCtx, client, credential, request)
		return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, executeErr
	}
	if request.Operation == sourcemutation.Restore {
		evidence, executeErr := executeNextcloudRestore(remoteCtx, client, credential, request)
		return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, executeErr
	}
	return sourcemutation.NextcloudMutationExecution{}, sourcemutation.ErrRemoteTruthUncertain
}

func (coordinator *Coordinator) openNextcloudMutationClient(ctx context.Context, request sourcemutation.NextcloudMutationRequest) (context.Context, davMutationClient, identity.ConnectorCredential, NextcloudMutationPublication, func(), error) {
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return nil, nil, identity.ConnectorCredential{}, NextcloudMutationPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	pinnedLoader, ok := coordinator.credentials.(pinnedMutationCredentialLoader)
	if !ok || request.CredentialID == "" {
		return nil, nil, identity.ConnectorCredential{}, NextcloudMutationPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	credential, err := pinnedLoader.LoadNextcloudCredentialForPinnedMutation(ctx, request.ConnectorID, request.CredentialID)
	if err != nil || credential.Account.ID != request.ConnectorID || credential.Account.Provider != "nextcloud" || credential.Account.State != "active" || credential.Account.ExternalSubject == "" {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudMutationPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudMutationPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	client, ok := binding.DAV().(davMutationClient)
	if !ok {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudMutationPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	remoteCtx, cancel := context.WithTimeout(ctx, nextcloudMutationRemoteBudget)
	if err = coordinator.acquireRemote(remoteCtx); err != nil {
		cancel()
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudMutationPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	// The returned context preserves caller cancellation while also bounding the
	// credential-bearing DAV call and its slot reservation.
	return remoteCtx, client, credential, NextcloudMutationPublication{binding: binding}, func() {
		coordinator.releaseRemote()
		cancel()
		clearBytes(credential.AppPassword)
	}, nil
}

func executeNextcloudTrash(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationEvidence, error) {
	// After a persisted request_started, the source path may already be gone.
	// Reconciliation therefore correlates the Trashbin first and never repeats
	// either the preflight stat or DELETE.
	if request.Reconcile {
		entry, err := findExactTrashEntry(ctx, client, credential, request)
		if err == nil {
			return sourcemutation.NextcloudMutationEvidence{RemoteFileID: entry.FileID, PrivateHref: entry.Href, ObservedPath: request.Path, ObservedName: request.Name, ObservedETag: request.ETag, ObservedBytes: request.Bytes, ObservedMediaType: request.MediaType, ObservedModifiedAt: request.ModifiedAt, ObservedPermissions: request.Permissions}, nil
		}
		// An exact source object is not causally sufficient to prove no DELETE:
		// the DELETE could have succeeded and another actor could have restored
		// the same file. DAV supplies no request identity, so retain the pending
		// mutation rather than publishing a false not_applied rollback.
		stat, statErr := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVObjectStatRequest{Path: request.Path})
		if statErr == nil && stat.FileID == request.FileID && stat.ETag == request.ETag && stat.Bytes == request.Bytes && stat.MediaType == request.MediaType && sameModified(stat.ModifiedAt, request.ModifiedAt) && stat.Permissions == request.Permissions && strings.Contains(strings.ToUpper(stat.Permissions), "D") {
			return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
		}
		return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
	}
	// request_started was committed after the exact preflight. This is the
	// first remote side effect; any lost response is reconciliation-only.
	if err := client.DeleteDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVDeleteRequest{Path: request.Path, ExpectedETag: request.ETag}); err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
	}
	entry, err := findExactTrashEntry(ctx, client, credential, request)
	if err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
	}
	return sourcemutation.NextcloudMutationEvidence{RemoteFileID: entry.FileID, PrivateHref: entry.Href, ObservedPath: request.Path, ObservedName: request.Name, ObservedETag: request.ETag, ObservedBytes: request.Bytes, ObservedMediaType: request.MediaType, ObservedModifiedAt: request.ModifiedAt, ObservedPermissions: request.Permissions}, nil
}

func executeNextcloudRestore(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationEvidence, error) {
	if request.Reconcile {
		if evidence, found := findRestoredObject(ctx, client, credential, request); found {
			return evidence, nil
		}
		// A still-present exact trash item is likewise not causally sufficient:
		// MOVE may have completed and a second actor may have trashed it again.
		// Repeating MOVE would be a new remote effect, so retain reconciliation.
		if _, listErr := findExactTrashEntry(ctx, client, credential, request); listErr == nil {
			return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
		}
		return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
	}
	// Preflight uniquely correlated this private href. Constructing the same
	// closed transport input avoids a second resolution step between marker and
	// MOVE; verification below remains mandatory.
	entry := nextcloud.DAVTrashEntry{Href: request.TrashHref, FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path}
	if err := client.RestoreDAVTrashObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, entry); err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
	}
	if evidence, found := findRestoredObject(ctx, client, credential, request); found {
		return evidence, nil
	}
	return sourcemutation.NextcloudMutationEvidence{}, sourcemutation.ErrRemoteTruthUncertain
}

// findRestoredObject accepts only exact requalification. A collision may cause
// Nextcloud to rename within the original parent; root remains the documented
// fallback. Neither probe broadens into a recursive search.
func findRestoredObject(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationEvidence, bool) {
	stat, err := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVObjectStatRequest{Path: request.Path})
	if err == nil && stat.FileID == request.FileID && stat.Bytes == request.Bytes && stat.MediaType != "" && stat.Permissions != "" {
		return restoredEvidence(request, stat), true
	}
	parent := path.Dir(request.Path)
	directories := []string{parent}
	if parent != "/" {
		directories = append(directories, "/")
	}
	for _, directory := range directories {
		entries, listErr := client.ListDAVDirectory(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, directory)
		if listErr != nil {
			continue
		}
		for _, entry := range entries {
			if entry.FileID == request.FileID && !entry.IsCollection && entry.ContentLength != nil && *entry.ContentLength == request.Bytes {
				fresh, freshErr := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVObjectStatRequest{Path: entry.Path})
				if freshErr == nil && fresh.FileID == request.FileID && fresh.Bytes == request.Bytes && fresh.MediaType != "" && fresh.Permissions != "" {
					return restoredEvidence(request, fresh), true
				}
			}
		}
	}
	return sourcemutation.NextcloudMutationEvidence{}, false
}

func restoredEvidence(request sourcemutation.NextcloudMutationRequest, stat nextcloud.DAVObjectStat) sourcemutation.NextcloudMutationEvidence {
	return sourcemutation.NextcloudMutationEvidence{RemoteFileID: stat.FileID, PrivateHref: stat.Path, ObservedPath: stat.Path, ObservedName: path.Base(stat.Path), ObservedETag: stat.ETag, ObservedBytes: stat.Bytes, ObservedMediaType: stat.MediaType, ObservedModifiedAt: stat.ModifiedAt, ObservedPermissions: stat.Permissions}
}

func findExactTrashEntry(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (nextcloud.DAVTrashEntry, error) {
	entries, err := client.ListDAVTrash(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword)
	if err != nil {
		return nextcloud.DAVTrashEntry{}, err
	}
	var found *nextcloud.DAVTrashEntry
	for index := range entries {
		entry := entries[index]
		if request.TrashHref != "" && entry.Href != request.TrashHref {
			continue
		}
		if entry.FileID != request.FileID || entry.Filename != request.Name || !sameOriginalLocation(entry.OriginalLocation, request.Path) {
			continue
		}
		if found != nil {
			return nextcloud.DAVTrashEntry{}, fmt.Errorf("ambiguous nextcloud trash correlation")
		}
		found = &entry
	}
	if found == nil {
		return nextcloud.DAVTrashEntry{}, fmt.Errorf("nextcloud trash correlation unavailable")
	}
	return *found, nil
}
func sameOriginalLocation(got, want string) bool {
	return strings.TrimPrefix(strings.TrimSpace(got), "/") == strings.TrimPrefix(strings.TrimSpace(want), "/")
}

var _ sourcemutation.NextcloudMutationAdapter = (*Coordinator)(nil)
var _ = errors.Is
