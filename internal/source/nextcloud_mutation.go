package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const nextcloudMutationRemoteBudget = 40 * time.Second

// pinnedMutationCredentialLoader opens the password that a trash or restore was
// requested with, also after the account has got another one. Only when it is
// gone does it open the present one, and says so.
type pinnedMutationCredentialLoader interface {
	LoadNextcloudCredentialForPinnedMutation(context.Context, string, string) (identity.ConnectorCredential, error)
	ForgetRejectedNextcloudPassword(context.Context, identity.Publication, string) error
}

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
		if statErr != nil {
			return uncertain(statErr)
		}
		if !unchangedSince(request, stat) {
			return sourcemutation.ErrRemoteTruthUncertain
		}
		return nil
	}
	if request.Operation == sourcemutation.Restore {
		if _, listErr := findExactTrashEntry(ctx, client, credential, request); listErr != nil {
			return uncertain(listErr)
		}
		return nil
	}
	return sourcemutation.ErrRemoteTruthUncertain
}

// uncertain keeps the causes that decide what happens next. The error of a
// request can name a private address or path, so nothing else of it is passed on.
func uncertain(err error) error {
	for _, cause := range []error{nextcloudsettings.ErrSwitchedOff, nextcloud.ErrUnauthorized} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%w: %w", sourcemutation.ErrRemoteTruthUncertain, cause)
		}
	}
	return sourcemutation.ErrRemoteTruthUncertain
}

// unchangedSince reports whether a file is still exactly the one that somebody
// asked to trash, and may still be deleted.
func unchangedSince(request sourcemutation.NextcloudMutationRequest, stat nextcloud.DAVObjectStat) bool {
	return stat.FileID == request.FileID && stat.ETag == request.ETag && stat.Bytes == request.Bytes &&
		stat.MediaType == request.MediaType && sameModified(stat.ModifiedAt, request.ModifiedAt) &&
		(request.Permissions == "" || stat.Permissions == request.Permissions) &&
		strings.Contains(strings.ToUpper(stat.Permissions), "D")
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
// request_started command requiring truth reconciliation.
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
	evidence, err := sendNextcloudMutation(remoteCtx, client, credential, request)
	return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, err
}

// PlanRestoredMaterialization is source-owned even though the mutation
// processor owns the surrounding terminal transaction. The terminal writer
// first quarantines the restored object. This method applies the current root
// and immutable selection policy to that exact fresh DAV observation, then
// atomically publishes a current included object and ordinary fenced cache
// work. Revocation after a remote effect is a safe hidden no-op, never a
// reason to lose already-proved remote truth.
func (coordinator *Coordinator) PlanRestoredMaterialization(ctx context.Context, tx pgx.Tx, request sourcemutation.NextcloudMutationRequest, evidence sourcemutation.NextcloudMutationEvidence) error {
	if coordinator.repository == nil || evidence.NotApplied || evidence.ObservedETag == "" || evidence.ObservedMediaType == "" || request.ActorUserID == "" {
		return sourcemutation.ErrRemoteTruthUncertain
	}
	included, err := coordinator.qualifyRestoredObject(ctx, tx, request, evidence)
	if err != nil {
		return err
	}
	// Somebody can have emptied the file or made something else of it since. Then
	// it is back, and there is no photo to fetch.
	if !included || evidence.ObservedBytes < 1 || !materializableMediaType(evidence.ObservedMediaType) {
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
		FOR UPDATE OF binding,source_grant,policy,connector,membership
		FOR SHARE OF owner`, request.SourceBindingID, request.SourceGrantID, request.ConnectorID).Scan(&rootPath, &bindingID, &policyID)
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
	// Whatever the last scan saw in this place is gone, or the file would not be there.
	if _, err = tx.Exec(ctx, `UPDATE carlina.source_objects SET state='missing',missing_at=clock_timestamp(),updated_at=clock_timestamp() WHERE source_binding_id=$1::uuid AND path=$2 AND state='active' AND mutation_state='active' AND source_object_id<>$3::uuid`, bindingID, evidence.ObservedPath, request.SourceObjectID); err != nil {
		return false, fmt.Errorf("clear the place of a restored file: %w", err)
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
func (coordinator *Coordinator) ExecuteNextcloudMutation(ctx context.Context, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
	remoteCtx, client, credential, publication, release, err := coordinator.openNextcloudMutationClient(ctx, request)
	if err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	defer release()
	if !request.Reconcile {
		evidence, err := sendNextcloudMutation(remoteCtx, client, credential, request)
		return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, err
	}
	execution, err := lookForNextcloudMutation(remoteCtx, client, credential, request)
	execution.Publication = publication
	if errors.Is(err, nextcloud.ErrUnauthorized) && !credential.Replaced {
		if forgetErr := coordinator.credentials.(pinnedMutationCredentialLoader).ForgetRejectedNextcloudPassword(ctx, publication, request.CredentialID); forgetErr != nil {
			return execution, uncertain(forgetErr)
		}
	}
	return execution, err
}

func (coordinator *Coordinator) openNextcloudMutationClient(ctx context.Context, request sourcemutation.NextcloudMutationRequest) (context.Context, davMutationClient, identity.ConnectorCredential, NextcloudPublication, func(), error) {
	pinnedLoader, ok := coordinator.credentials.(pinnedMutationCredentialLoader)
	if !ok || request.CredentialID == "" {
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	credential, err := pinnedLoader.LoadNextcloudCredentialForPinnedMutation(ctx, request.ConnectorID, request.CredentialID)
	if err != nil || credential.Account.ID != request.ConnectorID || credential.Account.Provider != "nextcloud" || credential.Account.State != "active" || credential.Account.ExternalSubject == "" {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	// A new password may look for the effect of an old request, but it must not
	// send a request that somebody made before the account was connected again.
	if credential.Replaced && !request.Reconcile {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, uncertain(err)
	}
	client, ok := binding.DAV().(davMutationClient)
	if !ok {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	remoteCtx, cancel := context.WithTimeout(ctx, nextcloudMutationRemoteBudget)
	if err = coordinator.acquireRemote(remoteCtx); err != nil {
		cancel()
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	// The returned context preserves caller cancellation while also bounding the
	// credential-bearing DAV call and its slot reservation.
	return remoteCtx, client, credential, NextcloudPublication{binding: binding}, func() {
		coordinator.releaseRemote()
		cancel()
		clearBytes(credential.AppPassword)
	}, nil
}

// sendNextcloudMutation sends the one DELETE or MOVE of an operation and then
// looks for its effect.
func sendNextcloudMutation(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationEvidence, error) {
	user, login, password := credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword
	if request.Operation == sourcemutation.Trash {
		if err := client.DeleteDAVObject(ctx, user, login, password, nextcloud.DAVDeleteRequest{Path: request.Path, ExpectedETag: request.ETag}); err != nil {
			return sourcemutation.NextcloudMutationEvidence{}, refusal(err)
		}
		entry, err := findExactTrashEntry(ctx, client, credential, request)
		if err != nil {
			return sourcemutation.NextcloudMutationEvidence{}, uncertain(err)
		}
		return unchangedEvidence(request, entry.Href), nil
	}
	// The preflight has just found this item. Constructing the same closed input
	// avoids a second resolution step between the marker and MOVE.
	entry := nextcloud.DAVTrashEntry{Href: request.TrashHref, FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path}
	if err := client.RestoreDAVTrashObject(ctx, user, login, password, entry); err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, refusal(err)
	}
	stat, err := findRestoredObject(ctx, client, credential, request)
	if err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, uncertain(err)
	}
	return restoredEvidence(stat), nil
}

// refusal sorts the error of a DELETE or MOVE. Only some answers say for certain
// that nothing has happened.
func refusal(err error) error {
	var remote *nextcloud.DAVRemoteError
	status := 0
	if errors.As(err, &remote) {
		status = remote.StatusCode
	}
	switch {
	case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, nextcloud.ErrDAVPrecondition),
		errors.Is(err, nextcloud.ErrDAVInsufficientStorage), status == http.StatusBadRequest,
		status == http.StatusMethodNotAllowed, status == http.StatusConflict, status == http.StatusUnsupportedMediaType:
		return sourcemutation.ErrRefused
	case status == http.StatusLocked, status == http.StatusTooManyRequests:
		return sourcemutation.ErrBusy
	default:
		return uncertain(err)
	}
}

// lookForNextcloudMutation says where the file of an earlier request is now. It
// looks first where the file was and then where the request would have put it.
// If the request takes effect in between, the second look finds the file.
func lookForNextcloudMutation(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
	if request.Operation == sourcemutation.Trash {
		stat, statErr := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVObjectStatRequest{Path: request.Path})
		entry, err := findExactTrashEntry(ctx, client, credential, request)
		switch {
		case err == nil:
			return sourcemutation.NextcloudMutationExecution{Evidence: unchangedEvidence(request, entry.Href)}, nil
		case !errors.Is(err, errNoTrashEntry):
			return sourcemutation.NextcloudMutationExecution{}, uncertain(err)
		case statErr == nil && unchangedSince(request, stat):
			return notApplied(request, request.Path), nil
		case statErr == nil:
			return sourcemutation.NextcloudMutationExecution{InPlace: stat.FileID == request.FileID}, sourcemutation.ErrNoRemoteTrace
		case errors.Is(statErr, nextcloud.ErrDAVNotFound):
			return sourcemutation.NextcloudMutationExecution{}, sourcemutation.ErrNoRemoteTrace
		default:
			return sourcemutation.NextcloudMutationExecution{}, uncertain(statErr)
		}
	}
	_, trashErr := findExactTrashEntry(ctx, client, credential, request)
	stat, err := findRestoredObject(ctx, client, credential, request)
	switch {
	case err == nil:
		return sourcemutation.NextcloudMutationExecution{Evidence: restoredEvidence(stat)}, nil
	case !errors.Is(err, errNotRestored):
		return sourcemutation.NextcloudMutationExecution{}, uncertain(err)
	case trashErr == nil:
		return notApplied(request, request.TrashHref), nil
	case errors.Is(trashErr, errNoTrashEntry):
		return sourcemutation.NextcloudMutationExecution{}, sourcemutation.ErrNoRemoteTrace
	default:
		return sourcemutation.NextcloudMutationExecution{}, uncertain(trashErr)
	}
}

// findRestoredObject finds the file by its ID, because it can have been edited
// since. Nextcloud puts it back in its old place, under another name in the same
// folder if that is taken, or in the root if the folder is gone. A file that
// somebody has moved on since is left to the next scan. The error is
// errNotRestored only if Nextcloud has answered every question.
func findRestoredObject(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (nextcloud.DAVObjectStat, error) {
	user, login, password := credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword
	notFound := errNotRestored
	stat, err := client.StatDAVObject(ctx, user, login, password, nextcloud.DAVObjectStatRequest{Path: request.Path})
	if err == nil && stat.FileID == request.FileID {
		return stat, nil
	}
	if err != nil && !errors.Is(err, nextcloud.ErrDAVNotFound) {
		notFound = err
	}
	directories := []string{path.Dir(request.Path)}
	if directories[0] != "/" {
		directories = append(directories, "/")
	}
	for _, directory := range directories {
		entries, err := client.ListDAVDirectory(ctx, user, login, password, directory)
		if err != nil && !errors.Is(err, nextcloud.ErrDAVNotFound) {
			notFound = err
		}
		for _, entry := range entries {
			if entry.FileID == request.FileID && !entry.IsCollection {
				return client.StatDAVObject(ctx, user, login, password, nextcloud.DAVObjectStatRequest{Path: entry.Path})
			}
		}
	}
	return nextcloud.DAVObjectStat{}, notFound
}

func restoredEvidence(stat nextcloud.DAVObjectStat) sourcemutation.NextcloudMutationEvidence {
	return sourcemutation.NextcloudMutationEvidence{RemoteFileID: stat.FileID, PrivateHref: stat.Path, ObservedPath: stat.Path, ObservedName: path.Base(stat.Path), ObservedETag: stat.ETag, ObservedBytes: stat.Bytes, ObservedMediaType: stat.MediaType, ObservedModifiedAt: stat.ModifiedAt, ObservedPermissions: stat.Permissions}
}

// unchangedEvidence is a file that was found at href as the request knew it.
func unchangedEvidence(request sourcemutation.NextcloudMutationRequest, href string) sourcemutation.NextcloudMutationEvidence {
	return sourcemutation.NextcloudMutationEvidence{RemoteFileID: request.FileID, PrivateHref: href, ObservedPath: request.Path, ObservedName: request.Name, ObservedETag: request.ETag, ObservedBytes: request.Bytes, ObservedMediaType: request.MediaType, ObservedModifiedAt: request.ModifiedAt, ObservedPermissions: request.Permissions}
}

func notApplied(request sourcemutation.NextcloudMutationRequest, href string) sourcemutation.NextcloudMutationExecution {
	evidence := unchangedEvidence(request, href)
	evidence.NotApplied = true
	return sourcemutation.NextcloudMutationExecution{Evidence: evidence}
}

var (
	errNoTrashEntry = errors.New("nextcloud trash correlation unavailable")
	errNotRestored  = errors.New("nextcloud has not restored the file")
)

func findExactTrashEntry(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (nextcloud.DAVTrashEntry, error) {
	entries, err := client.ListDAVTrash(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword)
	if errors.Is(err, nextcloud.ErrDAVNotFound) {
		return nextcloud.DAVTrashEntry{}, errNoTrashEntry // The trash app is off, and Nextcloud deletes for good.
	}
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
		return nextcloud.DAVTrashEntry{}, errNoTrashEntry
	}
	return *found, nil
}
func sameOriginalLocation(got, want string) bool {
	return strings.TrimPrefix(strings.TrimSpace(got), "/") == strings.TrimPrefix(strings.TrimSpace(want), "/")
}

var _ sourcemutation.NextcloudMutationAdapter = (*Coordinator)(nil)
