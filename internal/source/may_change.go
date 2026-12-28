package source

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// SetMayChange lets the gallery change the files in a folder on this server, or ends
// that. Before it begins, the gallery tries in the folder itself what it will do with
// photos there: a right on paper can be missing on the disk. What is in the trash of
// the folder stays there.
func (coordinator *Coordinator) SetMayChange(ctx context.Context, session identity.Session, bindingID string, mayChange bool,
	requestID string,
) (Binding, error) {
	if !uuidPattern.MatchString(bindingID) {
		return Binding{}, ErrInvalidInput
	}
	if mayChange {
		// The folder is not touched for somebody who may not decide about it.
		if err := coordinator.repository.withFolder(ctx, session, bindingID, func(pgx.Tx, string) error { return nil }); err != nil {
			return Binding{}, err
		}
		if err := coordinator.tryChanges(ctx, bindingID); err != nil {
			return Binding{}, err
		}
	}
	if err := coordinator.repository.withFolder(ctx, session, bindingID, func(transaction pgx.Tx, libraryID string) error {
		changed, err := transaction.Exec(ctx, `
			UPDATE carlina.source_bindings SET may_change = $2, updated_at = clock_timestamp()
			WHERE source_binding_id = $1::uuid AND may_change <> $2`, bindingID, mayChange)
		if err != nil {
			return fmt.Errorf("record whether a folder may change: %w", err)
		}
		if !mayChange {
			if _, err := transaction.Exec(ctx, `DELETE FROM carlina.change_listeners WHERE source_binding_id = $1::uuid`, bindingID); err != nil {
				return fmt.Errorf("tell Nextcloud nothing more: %w", err)
			}
			if _, err := transaction.Exec(ctx, `DELETE FROM carlina.unheard_changes WHERE source_binding_id = $1::uuid`, bindingID); err != nil {
				return fmt.Errorf("forget what was waiting for others: %w", err)
			}
		}
		if changed.RowsAffected() == 0 {
			return nil
		}
		return insertAudit(ctx, transaction, session, libraryID, "source.may_change", "source_binding", bindingID, requestID,
			map[string]any{"may_change": mayChange})
	}); err != nil {
		return Binding{}, err
	}
	bindings, err := coordinator.ListBindings(ctx, session)
	if err != nil {
		return Binding{}, err
	}
	index := slices.IndexFunc(bindings, func(binding Binding) bool { return binding.ID == bindingID })
	if index < 0 {
		return Binding{}, ErrNotFound
	}
	return bindings[index], nil
}

func (coordinator *Coordinator) tryChanges(ctx context.Context, sourceID string) error {
	folder, err := coordinator.openChangingFolder(ctx, sourceID)
	if err != nil {
		return err
	}
	defer folder.Close()
	if err := folder.confirm(ctx); err != nil {
		return err
	}
	return cannotChange(folder.tree.folder.tryChanges(ctx))
}

// withFolder is for the administrators of a folder on this server.
func (repository *Repository) withFolder(ctx context.Context, session identity.Session, bindingID string,
	change func(transaction pgx.Tx, libraryID string) error,
) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.validateSession(ctx, transaction, session); err != nil {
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
			return fmt.Errorf("%w: only a folder on this server needs this", ErrInvalidInput)
		}
		return change(transaction, libraryID)
	})
}
