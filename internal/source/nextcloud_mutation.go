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
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

const nextcloudMutationRemoteBudget = 40 * time.Second

// pinnedMutationCredentialLoader opens the password that a trash or restore was
// requested with, also after the account has got another one. Only when it is
// gone does it open the present one, and says so.
type pinnedMutationCredentialLoader interface {
	LoadNextcloudCredentialForPinnedMutation(context.Context, string, string) (identity.ConnectorCredential, error)
	RecordRejectedNextcloudPassword(context.Context, identity.Publication, string) error
}

// preflightNextcloudMutation makes sure that the file is still the one that the
// person meant, and that the request can be undone: Nextcloud has to have a trash
// at this moment, or the item has to be in it. Nothing has been sent by then.
func preflightNextcloudMutation(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) error {
	switch request.Operation {
	case sourcemutation.Trash:
		stat, err := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, nextcloud.DAVObjectStatRequest{Path: request.Path})
		if err != nil {
			return uncertain(err)
		}
		if !unchangedSince(request, stat) {
			return uncertain(errors.New("the file has changed, or may not be deleted"))
		}
		// The last question before the DELETE, because the answer can change.
		keeps, err := client.KeepsDeletedFiles(ctx, credential.LoginName, credential.AppPassword)
		if err != nil {
			return uncertain(err)
		}
		if !keeps {
			return sourcemutation.ErrNoTrash
		}
		return nil
	case sourcemutation.Restore:
		if _, err := findExactTrashEntry(ctx, client, credential, request); err != nil {
			return uncertain(err)
		}
		return nil
	}
	return sourcemutation.ErrRemoteTruthUncertain
}

func uncertain(err error) error { return because(sourcemutation.ErrRemoteTruthUncertain, err) }

// because adds the reason to an outcome. The error of a request can name a private
// address or path, so only its text without them is passed on, and the causes that
// decide what happens next.
func because(outcome, err error) error {
	for _, cause := range []error{nextcloudsettings.ErrSwitchedOff, nextcloud.ErrUnauthorized} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%w: %w", outcome, cause)
		}
	}
	return fmt.Errorf("%w: %s", outcome, observability.Cause(err))
}

// unchangedSince reports whether a file is still exactly the one that somebody
// asked to trash, and may still be deleted. Its type is not compared: Nextcloud
// has one name for all RAW formats, and none for some others.
func unchangedSince(request sourcemutation.NextcloudMutationRequest, stat nextcloud.DAVObjectStat) bool {
	return stat.FileID == request.FileID && stat.ETag == request.ETag && stat.Bytes == request.Bytes &&
		sameModified(stat.ModifiedAt, request.ModifiedAt) &&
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
		return sourcemutation.NextcloudMutationExecution{Publication: publication}, coordinator.rememberRejection(ctx, credential, publication, err)
	}
	if err = markStarted(remoteCtx); err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	evidence, err := sendNextcloudMutation(remoteCtx, client, credential, request)
	return sourcemutation.NextcloudMutationExecution{Evidence: evidence, Publication: publication}, coordinator.rememberRejection(ctx, credential, publication, err)
}

// PlanRestoredMaterialization is source-owned even though the mutation
// processor owns the surrounding terminal transaction. The terminal writer
// first quarantines the restored object. This method applies the current root
// and immutable selection policy to that exact fresh DAV observation, then
// imports the photo again if its file is not the one that the gallery shows.
// Revocation after a remote effect is a safe hidden no-op, never a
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
	_, err = coordinator.repository.requestImport(ctx, tx, request.SourceObjectID, priorityWaited)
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
		JOIN carlina.library_memberships AS membership ON membership.library_id=binding.library_id AND membership.user_id=connector.user_id
		WHERE binding.source_binding_id=$1::uuid AND binding.kind='nextcloud_dav' AND binding.state='active'
		  AND source_grant.state='active' AND connector.provider='nextcloud' AND connector.state='active' AND connector.user_id=binding.created_by
		  AND membership.state='active' AND membership.role IN ('owner','manager','contributor')
		  AND EXISTS(SELECT 1 FROM carlina.connector_credentials credential WHERE credential.connector_account_id=connector.connector_account_id AND credential.secret_kind='app_password' AND credential.state='active')
		FOR UPDATE OF binding,source_grant,policy,connector,membership`, request.SourceBindingID, request.SourceGrantID, request.ConnectorID).Scan(&rootPath, &bindingID, &policyID)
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
	rows, err := tx.Query(ctx, `UPDATE carlina.source_objects SET state='missing',missing_at=clock_timestamp(),updated_at=clock_timestamp() WHERE source_binding_id=$1::uuid AND path=$2 AND state='active' AND mutation_state='active' AND source_object_id<>$3::uuid RETURNING source_object_id::text`, bindingID, evidence.ObservedPath, request.SourceObjectID)
	var displaced []string
	if err == nil {
		displaced, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if err != nil {
		return false, fmt.Errorf("clear the place of a restored file: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET external_id=$3,path=$4,name=$5,etag=$6,content_length=$7,media_type=$8,modified_at=$9,permissions=$10,state='active',missing_at=NULL,updated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid AND mutation_id=$11::uuid AND mutation_state='active'`, request.SourceObjectID, bindingID, nextcloudFileExternalID(evidence.RemoteFileID), evidence.ObservedPath, evidence.ObservedName, evidence.ObservedETag, evidence.ObservedBytes, evidence.ObservedMediaType, evidence.ObservedModifiedAt, evidence.ObservedPermissions, request.MutationID)
	if err != nil {
		return false, fmt.Errorf("publish restored source qualification: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return false, sourcemutation.ErrRemoteTruthUncertain
	}
	return true, photos.RefreshFiles(ctx, tx, append(displaced, request.SourceObjectID))
}

// LookForNextcloudMutation finds out what became of a request that may have been
// sent. It never sends one itself.
func (coordinator *Coordinator) LookForNextcloudMutation(ctx context.Context, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
	remoteCtx, client, credential, publication, release, err := coordinator.openNextcloudMutationClient(ctx, request)
	if err != nil {
		return sourcemutation.NextcloudMutationExecution{}, err
	}
	defer release()
	execution, err := whereIsNextcloudMutation(remoteCtx, client, credential, request)
	execution.Publication = publication
	return execution, coordinator.rememberRejection(ctx, credential, publication, err)
}

// rememberRejection returns the error of a request, and makes sure that nobody
// asks with the same password again if Nextcloud has rejected it.
func (coordinator *Coordinator) rememberRejection(ctx context.Context, credential identity.ConnectorCredential,
	publication NextcloudPublication, err error,
) error {
	if !errors.Is(err, nextcloud.ErrUnauthorized) {
		return err
	}
	if recordErr := coordinator.credentials.(pinnedMutationCredentialLoader).RecordRejectedNextcloudPassword(ctx, publication, credential.ID); recordErr != nil {
		return uncertain(errors.Join(err, recordErr))
	}
	return err
}

func (coordinator *Coordinator) openNextcloudMutationClient(ctx context.Context, request sourcemutation.NextcloudMutationRequest) (context.Context, davMutationClient, identity.ConnectorCredential, NextcloudPublication, func(), error) {
	pinnedLoader, ok := coordinator.credentials.(pinnedMutationCredentialLoader)
	if !ok || request.CredentialID == "" {
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, sourcemutation.ErrRemoteTruthUncertain
	}
	credential, err := pinnedLoader.LoadNextcloudCredentialForPinnedMutation(ctx, request.ConnectorID, request.CredentialID)
	if err != nil {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, uncertain(err)
	}
	if credential.Account.ID != request.ConnectorID || credential.Account.Provider != "nextcloud" || credential.Account.State != "active" || credential.Account.ExternalSubject == "" {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, uncertain(errors.New("the account needs to be connected again"))
	}
	// A new password may look for the effect of an old request, but it must not
	// send a request that somebody made before the account was connected again.
	if credential.Replaced && !request.Reconcile {
		clearBytes(credential.AppPassword)
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, uncertain(errors.New("the account has been connected again since"))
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
		return nil, nil, identity.ConnectorCredential{}, NextcloudPublication{}, func() {}, uncertain(fmt.Errorf("wait for a turn: %w", err))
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
	makeFolderAgain(ctx, client, credential, path.Dir(request.Path))
	if err := client.RestoreDAVTrashObject(ctx, user, login, password, entry); err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, refusal(err)
	}
	stat, err := findRestoredObject(ctx, client, credential, request)
	if err != nil {
		return sourcemutation.NextcloudMutationEvidence{}, uncertain(err)
	}
	return restoredEvidence(request, stat), nil
}

// makeFolderAgain is for a photo whose folder is gone or has another name by now. Without
// it, Nextcloud would put the photo at the top of the account, where the gallery does not
// look. If the folder cannot be made, that still happens.
func makeFolderAgain(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, folder string) {
	changing, able := client.(davChangingClient)
	if !able || folder == "/" {
		return
	}
	user, login, password := credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword
	if _, err := changing.StatDAVEntry(ctx, user, login, password, folder); !errors.Is(err, nextcloud.ErrDAVNotFound) {
		return
	}
	makeFolderAgain(ctx, client, credential, path.Dir(folder))
	_ = changing.MakeDAVDirectory(ctx, user, login, password, folder)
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
	case errors.Is(err, nextcloud.ErrUnauthorized), errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, nextcloud.ErrDAVPrecondition),
		errors.Is(err, nextcloud.ErrDAVInsufficientStorage), status == http.StatusBadRequest,
		status == http.StatusMethodNotAllowed, status == http.StatusConflict, status == http.StatusUnsupportedMediaType:
		return because(sourcemutation.ErrRefused, err)
	case status == http.StatusLocked, status == http.StatusTooManyRequests:
		return because(sourcemutation.ErrBusy, err)
	default:
		return uncertain(err)
	}
}

// whereIsNextcloudMutation says where the file of an earlier request is now. It
// looks first where the file was and then where the request would have put it.
// If the request takes effect in between, the second look finds the file.
func whereIsNextcloudMutation(ctx context.Context, client davMutationClient, credential identity.ConnectorCredential, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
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
		return sourcemutation.NextcloudMutationExecution{Evidence: restoredEvidence(request, stat)}, nil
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
				stat, err := client.StatDAVObject(ctx, user, login, password, nextcloud.DAVObjectStatRequest{Path: entry.Path})
				if err == nil && stat.FileID != request.FileID {
					err = errors.New("the restored file has moved on since it was listed")
				}
				return stat, err
			}
		}
	}
	return nextcloud.DAVObjectStat{}, notFound
}

func restoredEvidence(request sourcemutation.NextcloudMutationRequest, stat nextcloud.DAVObjectStat) sourcemutation.NextcloudMutationEvidence {
	return sourcemutation.NextcloudMutationEvidence{RemoteFileID: stat.FileID, PrivateHref: stat.Path, ObservedPath: stat.Path, ObservedName: path.Base(stat.Path), ObservedETag: stat.ETag, ObservedBytes: stat.Bytes, ObservedMediaType: request.MediaType, ObservedModifiedAt: stat.ModifiedAt, ObservedPermissions: stat.Permissions}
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
	unsure := false
	for index := range entries {
		entry := entries[index]
		if entry.Unreadable {
			// It can be the file. Whoever says then that it is gone may be wrong.
			unsure = unsure || entry.FileID == "" || entry.FileID == request.FileID
			continue
		}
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
	if found == nil && unsure {
		return nextcloud.DAVTrashEntry{}, errors.New("an item in the trash of Nextcloud cannot be read")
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
