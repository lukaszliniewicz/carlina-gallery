package source

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

// openDiskCopy opens a file of a Nextcloud source from the copy on this server
// if it still has the size and the time that the source knows. A file that was
// replaced by one with the same of both is taken for the old one until the next
// scan, because only reading all of it would tell.
func (coordinator *Coordinator) openDiskCopy(ctx context.Context, source sourceAccess, path string, size int64,
	modifiedAt *time.Time,
) *localFile {
	if source.Kind != "nextcloud_dav" || source.DiskRootReference == "" || source.DiskPath == "" {
		return nil
	}
	mapped, err := changeOverPath(source.RootReference, source.DiskPath, path)
	if err != nil || coordinator.localRoots == nil {
		observability.ObserveDiskOriginal(ctx, observability.DiskOriginalMissing)
		return nil
	}
	folder, err := coordinator.localRoots.openFolder(source.DiskRootReference, source.DiskPath)
	if err != nil {
		observability.ObserveDiskOriginal(ctx, observability.DiskOriginalMissing)
		return nil
	}
	file, err := folder.open(mapped)
	folder.Close()
	if err != nil {
		observability.ObserveDiskOriginal(ctx, observability.DiskOriginalMissing)
		return nil
	}
	if modifiedAt == nil || file.entry.Size != size || !sameSecond(file.entry.ModifiedAt, *modifiedAt) {
		_ = file.Close()
		observability.ObserveDiskOriginal(ctx, observability.DiskOriginalDifferent)
		return nil
	}
	observability.ObserveDiskOriginal(ctx, observability.DiskOriginalOnDisk)
	return file
}

// SetDiskCopy makes a Nextcloud source read its files from a folder on this
// server too. The files still change through WebDAV. With input.OnlyLook,
// nothing changes and the answer says what the comparison found.
func (coordinator *Coordinator) SetDiskCopy(ctx context.Context, session identity.Session, bindingID string,
	input DiskCopyInput, requestID string,
) (ChangeOverLook, Binding, error) {
	var look ChangeOverLook
	var result Binding
	if session.Program != nil {
		return look, result, ErrForbidden
	}
	authority, err := coordinator.repository.preauthorizeNextcloudFolder(ctx, session, bindingID, false)
	if err != nil {
		return look, result, err
	}
	rootID, canonical, err := normalizeChosenFolder(input.RootID, input.Path)
	if err != nil {
		return look, result, err
	}
	chosen, err := coordinator.openChosenFolder(rootID, canonical)
	if err != nil {
		return look, result, err
	}
	defer chosen.Close()
	look, err = coordinator.compareSourceFolder(ctx, authority.BindingID, authority.OldRoot, canonical, chosen.folder)
	if err != nil {
		return look, result, err
	}
	if input.OnlyLook {
		return look, result, nil
	}
	if foldersDifferTooMuch(look) {
		return look, result, ErrNotTheSame
	}
	err = pgx.BeginFunc(ctx, coordinator.repository.pool, func(transaction pgx.Tx) error {
		libraryID, err := lockDiskCopySource(ctx, transaction, session, bindingID, authority)
		if err != nil {
			return err
		}
		if err := coordinator.verifyChosenFolder(rootID, canonical, chosen.identity); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings
			SET disk_root_reference = $2, disk_path = $3, updated_at = clock_timestamp()
			WHERE source_binding_id = $1::uuid`, bindingID, rootID, canonical); err != nil {
			return fmt.Errorf("save where the files of a source are on this server: %w", err)
		}
		if err := insertAudit(ctx, transaction, session, libraryID, "source.disk_copy_set", "source_binding",
			bindingID, requestID, map[string]any{}); err != nil {
			return err
		}
		result, err = queryBinding(ctx, transaction, bindingID)
		if err != nil {
			return err
		}
		result.seenBy(session.User.ID)
		result.DiskCopy = &DiskCopy{RootLabel: chosen.root.Label, Path: canonical}
		return nil
	})
	if err != nil {
		return look, Binding{}, err
	}
	return look, result, nil
}

// ClearDiskCopy takes the folder on this server away from a Nextcloud source.
// Doing it again is not an error.
func (coordinator *Coordinator) ClearDiskCopy(ctx context.Context, session identity.Session, bindingID,
	requestID string,
) (Binding, error) {
	if session.Program != nil {
		return Binding{}, ErrForbidden
	}
	authority, err := coordinator.repository.preauthorizeNextcloudFolder(ctx, session, bindingID, false)
	if err != nil {
		return Binding{}, err
	}
	var result Binding
	err = pgx.BeginFunc(ctx, coordinator.repository.pool, func(transaction pgx.Tx) error {
		libraryID, err := lockDiskCopySource(ctx, transaction, session, bindingID, authority)
		if err != nil {
			return err
		}
		changed, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings
			SET disk_root_reference = NULL, disk_path = NULL, updated_at = clock_timestamp()
			WHERE source_binding_id = $1::uuid AND disk_root_reference IS NOT NULL`, bindingID)
		if err != nil {
			return fmt.Errorf("clear where the files of a source are on this server: %w", err)
		}
		if changed.RowsAffected() > 0 {
			if err := insertAudit(ctx, transaction, session, libraryID, "source.disk_copy_cleared", "source_binding",
				bindingID, requestID, map[string]any{}); err != nil {
				return err
			}
		}
		result, err = queryBinding(ctx, transaction, bindingID)
		if err != nil {
			return err
		}
		result.seenBy(session.User.ID)
		return nil
	})
	if err != nil {
		return Binding{}, err
	}
	return result, nil
}

// lockDiskCopySource checks the session, the source and the caller's authority again
// in the transaction that saves a disk copy.
func lockDiskCopySource(ctx context.Context, transaction pgx.Tx, session identity.Session, bindingID string,
	authority changeOverAuthority,
) (string, error) {
	if err := access.RequireSession(ctx, transaction, session.User.ID, session.ID); errors.Is(err, access.ErrSignedOut) {
		return "", ErrForbidden
	} else if err != nil {
		return "", fmt.Errorf("check the session of a disk copy: %w", err)
	}
	var kind, state, libraryID, createdBy, oldRoot, grantID string
	if err := transaction.QueryRow(ctx, `
		SELECT kind, state, library_id::text, created_by::text, root_reference,
			COALESCE(nextcloud_source_grant_id::text, '')
		FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid FOR UPDATE`, bindingID).Scan(
		&kind, &state, &libraryID, &createdBy, &oldRoot, &grantID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("lock a source for a disk copy: %w", err)
	}
	if state != "active" {
		return "", ErrNotFound
	}
	if kind != "nextcloud_dav" || grantID == "" || grantID != authority.GrantID ||
		libraryID != authority.LibraryID || createdBy != authority.CreatedBy || oldRoot != authority.OldRoot {
		return "", ErrConflict
	}
	var systemRole, membershipRole, membershipState string
	if err := transaction.QueryRow(ctx, `
		SELECT person.system_role, membership.role, membership.state
		FROM carlina.users AS person
		JOIN carlina.library_memberships AS membership
		  ON membership.user_id = person.user_id AND membership.library_id = $2::uuid
		WHERE person.user_id = $1::uuid AND person.state = 'active'
		FOR SHARE OF person, membership`, session.User.ID, libraryID).Scan(
		&systemRole, &membershipRole, &membershipState); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	} else if err != nil {
		return "", fmt.Errorf("lock the person of a disk copy: %w", err)
	}
	if systemRole != identity.SystemRoleAdmin || membershipState != "active" ||
		(membershipRole != identity.MembershipRoleOwner && membershipRole != identity.MembershipRoleManager) {
		return "", ErrForbidden
	}
	var grantConnector, grantState, grantRoot string
	var changedOver *time.Time
	if err := transaction.QueryRow(ctx, `
		SELECT connector_account_id::text, state, root_path, changed_over_at
		FROM carlina.source_grants
		WHERE source_grant_id = $1::uuid FOR SHARE`, grantID).Scan(
		&grantConnector, &grantState, &grantRoot, &changedOver); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	} else if err != nil {
		return "", fmt.Errorf("lock the Nextcloud grant of a disk copy: %w", err)
	}
	if grantConnector != authority.ConnectorID || grantState != "active" || changedOver != nil || grantRoot != oldRoot {
		return "", ErrConflict
	}
	var provider, connectorState string
	if err := transaction.QueryRow(ctx, `
		SELECT provider, state
		FROM carlina.connector_accounts
		WHERE connector_account_id = $1::uuid FOR SHARE`, authority.ConnectorID).Scan(
		&provider, &connectorState); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	} else if err != nil {
		return "", fmt.Errorf("lock the Nextcloud account of a disk copy: %w", err)
	}
	if provider != "nextcloud" || connectorState == "revoked" {
		return "", ErrForbidden
	}
	return libraryID, nil
}
