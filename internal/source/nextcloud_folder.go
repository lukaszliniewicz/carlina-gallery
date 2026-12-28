package source

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

const nextcloudFolderRemoteBudget = 40 * time.Second

type knownFolderFile struct {
	Path       string
	Bytes      int64
	ModifiedAt *time.Time
}

type davEntryStatter interface {
	StatDAVEntry(context.Context, string, string, []byte, string) (nextcloud.DAVEntry, error)
}

// SetNextcloudFolder says which folder of the person's own connected Nextcloud
// account shows the same files as this folder on the server. It checks that both
// are the same before it saves anything.
func (coordinator *Coordinator) SetNextcloudFolder(ctx context.Context, session identity.Session, bindingID, connectorAccountID, folderPath,
	requestID string,
) (Binding, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(connectorAccountID) {
		return Binding{}, ErrInvalidInput
	}
	canonical, err := nextcloud.NormalizeDAVPath(folderPath)
	if err != nil || len(canonical) > 2048 {
		return Binding{}, fmt.Errorf("%w: the Nextcloud folder path is invalid", ErrInvalidInput)
	}
	var localRoot string
	var files []knownFolderFile
	if err := coordinator.repository.withFolder(ctx, session, bindingID, func(transaction pgx.Tx, _ string) error {
		var mayChange bool
		if err := transaction.QueryRow(ctx, `
			SELECT may_change, COALESCE(local_root_path, '/') FROM carlina.source_bindings
			WHERE source_binding_id = $1::uuid`, bindingID).Scan(&mayChange, &localRoot); err != nil {
			return fmt.Errorf("read whether a folder may change: %w", err)
		}
		if !mayChange {
			return &announce.Problem{Reason: NextcloudFolderMayNotChange}
		}
		var allowed bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.connector_accounts AS account
				JOIN carlina.connector_credentials AS credential ON credential.connector_account_id = account.connector_account_id
				WHERE account.connector_account_id = $1::uuid AND account.user_id = $2::uuid
				  AND account.provider = 'nextcloud' AND account.state = 'active'
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			)`, connectorAccountID, session.User.ID).Scan(&allowed); err != nil {
			return fmt.Errorf("check the person's Nextcloud account: %w", err)
		}
		if !allowed {
			return ErrForbidden
		}
		rows, _ := transaction.Query(ctx, `
			SELECT path, content_length, modified_at FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active'
			  AND absent_since IS NULL AND content_length IS NOT NULL
			ORDER BY path LIMIT 5`, bindingID)
		collected, readErr := pgx.CollectRows(rows, pgx.RowToStructByPos[knownFolderFile])
		if readErr != nil {
			return fmt.Errorf("read files that the gallery knows in a folder: %w", readErr)
		}
		files = collected
		return nil
	}); err != nil {
		return Binding{}, err
	}
	if len(files) == 0 {
		return Binding{}, &announce.Problem{Reason: NextcloudFolderNothingToCompare}
	}
	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, connectorAccountID)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return Binding{}, ErrForbidden
		}
		return Binding{}, fmt.Errorf("load the Nextcloud account of the person: %w", err)
	}
	if !validBrowseCredential(credential, connectorAccountID) {
		return Binding{}, ErrForbidden
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		if errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
			return Binding{}, &announce.Problem{Reason: announce.SwitchedOff, Cause: err}
		}
		return Binding{}, &announce.Problem{Reason: announce.Unreachable}
	}
	client, ok := binding.DAV().(davEntryStatter)
	if !ok {
		return Binding{}, &announce.Problem{Reason: announce.Unreachable, Cause: errors.New("Nextcloud connection cannot check files")}
	}
	if err := coordinator.verifyNextcloudFolder(ctx, client, credential, canonical, localRoot, files); err != nil {
		return Binding{}, err
	}
	if err := pgx.BeginFunc(ctx, coordinator.repository.pool, func(transaction pgx.Tx) error {
		if err := coordinator.repository.validateSession(ctx, transaction, session); err != nil {
			return err
		}
		kind, libraryID, administers, err := lockBinding(ctx, transaction, session.User.ID, bindingID)
		if err != nil {
			return err
		}
		if !administers {
			return ErrForbidden
		}
		if kind != "local_readonly" {
			return ErrInvalidInput
		}
		var mayChange bool
		if err := transaction.QueryRow(ctx, `
			SELECT may_change FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, bindingID).Scan(&mayChange); err != nil {
			return fmt.Errorf("read whether a folder may change: %w", err)
		}
		if !mayChange {
			return &announce.Problem{Reason: NextcloudFolderMayNotChange}
		}
		var one int
		if err := transaction.QueryRow(ctx, `
			SELECT 1 FROM carlina.connector_accounts AS account
			JOIN carlina.connector_credentials AS credential ON credential.connector_account_id = account.connector_account_id
			WHERE account.connector_account_id = $1::uuid AND account.user_id = $2::uuid
			  AND account.provider = 'nextcloud' AND account.state = 'active'
			  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
			FOR SHARE OF account, credential`, connectorAccountID, session.User.ID).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
			return ErrForbidden
		} else if err != nil {
			return fmt.Errorf("lock the person's Nextcloud account: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.change_listeners AS listener (source_binding_id, connector_account_id, nextcloud_path)
			VALUES ($1::uuid, $2::uuid, $3)
			ON CONFLICT (source_binding_id) DO UPDATE
			SET connector_account_id = EXCLUDED.connector_account_id, nextcloud_path = EXCLUDED.nextcloud_path,
				worked_at = NULL, problem = NULL, failures = 0, next_try_at = clock_timestamp()`,
			bindingID, connectorAccountID, canonical); err != nil {
			return fmt.Errorf("save the Nextcloud folder of a source: %w", err)
		}
		return insertAudit(ctx, transaction, session, libraryID, "source.nextcloud_folder_set", "source_binding", bindingID,
			requestID, map[string]any{})
	}); err != nil {
		return Binding{}, err
	}
	return coordinator.bindingOf(ctx, session, bindingID)
}

func (coordinator *Coordinator) verifyNextcloudFolder(ctx context.Context, client davEntryStatter,
	credential identity.ConnectorCredential, folderPath, localRoot string, files []knownFolderFile) error {
	remoteContext, cancel := context.WithTimeout(ctx, nextcloudFolderRemoteBudget)
	defer cancel()
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &announce.Problem{Reason: announce.Unreachable}
	}
	defer coordinator.releaseRemote()
	stat := func(remote string) (nextcloud.DAVEntry, error) {
		return client.StatDAVEntry(remoteContext, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword, remote)
	}
	entry, err := stat(folderPath)
	if err != nil {
		if errors.Is(err, nextcloud.ErrDAVNotFound) {
			return &announce.Problem{Reason: announce.FolderMissing, Cause: err}
		}
		return lookProblem(ctx, err)
	}
	if !entry.IsCollection {
		return &announce.Problem{Reason: NextcloudFolderNotTheSame}
	}
	for _, file := range files {
		remote, err := accountPathForLocal(folderPath, localRoot, file.Path)
		if err != nil {
			return &announce.Problem{Reason: NextcloudFolderNotTheSame}
		}
		entry, err := stat(remote)
		if err != nil {
			if errors.Is(err, nextcloud.ErrDAVNotFound) {
				return &announce.Problem{Reason: NextcloudFolderNotTheSame, Cause: err}
			}
			return lookProblem(ctx, err)
		}
		if entry.BadName || entry.Unreadable || entry.IsCollection || entry.ContentLength == nil ||
			*entry.ContentLength != file.Bytes || entry.Path != "" && entry.Path != remote {
			return &announce.Problem{Reason: NextcloudFolderNotTheSame}
		}
		if file.ModifiedAt != nil && entry.ModifiedAt != nil && !sameSecond(*file.ModifiedAt, *entry.ModifiedAt) {
			return &announce.Problem{Reason: NextcloudFolderNotTheSame}
		}
	}
	return nil
}

func sameSecond(first, second time.Time) bool {
	return first.UTC().Truncate(time.Second).Equal(second.UTC().Truncate(time.Second))
}

// accountPathForLocal turns a path of a source into the path of the folder in
// Nextcloud that shows the same files.
func accountPathForLocal(accountFolder, localRoot, localPath string) (string, error) {
	folder, err := nextcloud.NormalizeDAVPath(accountFolder)
	if err != nil {
		return "", err
	}
	if localRoot == "" {
		localRoot = "/"
	}
	root, err := nextcloud.NormalizeDAVPath(localRoot)
	if err != nil {
		return "", err
	}
	var relative string
	switch {
	case root == "/":
		if !strings.HasPrefix(localPath, "/") {
			return "", fmt.Errorf("%w: a source path does not begin at its root", ErrInvalidInput)
		}
		relative = strings.TrimPrefix(localPath, "/")
	case localPath == root:
		return folder, nil
	default:
		prefix := root + "/"
		rest, found := strings.CutPrefix(localPath, prefix)
		if !found || rest == "" {
			return "", fmt.Errorf("%w: a source path is outside its folder", ErrInvalidInput)
		}
		relative = rest
	}
	if relative == "" {
		return folder, nil
	}
	joined := strings.TrimSuffix(folder, "/") + "/" + relative
	return nextcloud.NormalizeDAVPath(joined)
}

// ClearNextcloudFolder ends telling Nextcloud about changes in this folder.
func (coordinator *Coordinator) ClearNextcloudFolder(ctx context.Context, session identity.Session, bindingID,
	requestID string,
) error {
	if !uuidPattern.MatchString(bindingID) {
		return ErrInvalidInput
	}
	return coordinator.repository.withFolder(ctx, session, bindingID, func(transaction pgx.Tx, libraryID string) error {
		result, err := transaction.Exec(ctx, `
			DELETE FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, bindingID)
		if err != nil {
			return fmt.Errorf("forget the Nextcloud folder of a source: %w", err)
		}
		if result.RowsAffected() > 0 {
			return insertAudit(ctx, transaction, session, libraryID, "source.nextcloud_folder_cleared", "source_binding",
				bindingID, requestID, map[string]any{})
		}
		return nil
	})
}

func (coordinator *Coordinator) bindingOf(ctx context.Context, session identity.Session, bindingID string) (Binding, error) {
	bindings, err := coordinator.ListBindings(ctx, session)
	if err != nil {
		return Binding{}, err
	}
	for _, binding := range bindings {
		if binding.ID == bindingID {
			return binding, nil
		}
	}
	return Binding{}, ErrNotFound
}
