package source

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// LoggedFolder is what the log of changes keeps of a folder that a program has added or
// removed. It is enough to add the folder again.
type LoggedFolder struct {
	Kind               string              `json:"kind"`
	LibraryID          string              `json:"library_id"`
	ConnectorAccountID string              `json:"connector_account_id,omitempty"`
	RootID             string              `json:"root_id,omitempty"`
	RootPath           string              `json:"root_path"`
	Selection          SelectionDefinition `json:"selection"`
}

// logFolder writes down that a folder was added, or that it is about to be removed.
func logFolder(ctx context.Context, transaction pgx.Tx, session identity.Session, bindingID string, added bool) error {
	binding, err := queryBinding(ctx, transaction, bindingID)
	if err != nil {
		return err
	}
	var policyID string
	if err := transaction.QueryRow(ctx, `
		SELECT active_policy_id::text FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, bindingID).Scan(&policyID); err != nil {
		return fmt.Errorf("read which rules a folder has: %w", err)
	}
	policy, err := loadSelectionPolicy(ctx, transaction, bindingID, policyID)
	if err != nil {
		return err
	}
	folder := LoggedFolder{
		Kind: binding.Kind, LibraryID: binding.LibraryID, ConnectorAccountID: binding.ConnectorAccountID,
		RootPath: binding.RootPath, Selection: selectionDefinition(policy),
	}
	if binding.Kind == "local_readonly" {
		folder.RootID = binding.RootReference
	}
	change := changelog.SettingChange{Of: changelog.Folder, ID: bindingID, Name: folderName(binding.RootPath, folder.RootID)}
	if added {
		change.After = folder
	} else {
		change.Before = folder
	}
	return changelog.LogSetting(ctx, transaction, session.User.ID, session.ID, change)
}

// folderName is the path below what the operator or Nextcloud offers. If that is
// chosen as a whole, it is the name that the operator's folder has.
func folderName(path, rootID string) string {
	if path == "/" && rootID != "" {
		return rootID
	}
	return path
}
