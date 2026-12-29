package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
)

// CreateLibrary makes a library that belongs to one person, often to somebody else than
// the administrator who makes it. Nobody but the owner sees it until others get access.
func (repository *Repository) CreateLibrary(ctx context.Context, session Session, library NewLibrary, ownerID, requestID string) (id string, err error) {
	if library, err = library.checked(); err != nil {
		return "", err
	}
	if !uuidPattern.MatchString(ownerID) {
		return "", ErrInvalidInput
	}
	if !repository.initialLibraryStoresConfigured() {
		return "", ErrOnboardingUnavailable
	}
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.requireCurrentAdminSessionLocked(ctx, transaction, session); err != nil {
			return err
		}
		if err := freeLibraryName(ctx, transaction, "", library.Name); err != nil {
			return err
		}
		if _, err := loadActiveUser(ctx, transaction, ownerID); err != nil {
			if errors.Is(err, ErrUnauthenticated) {
				return fmt.Errorf("%w: a library needs an owner who can sign in", ErrInvalidInput)
			}
			return err
		}
		originals, err := ensureInitialLocalStore(ctx, transaction, repository.managedOriginalStoreKey)
		if err != nil {
			return err
		}
		previews, err := ensureInitialLocalStore(ctx, transaction, repository.previewStoreKey)
		if err != nil {
			return err
		}
		if err := transaction.QueryRow(ctx, `
			WITH library AS (
				INSERT INTO carlina.libraries (library_key, name, original_store_id, preview_store_id, language)
				VALUES ('library-' || gen_random_uuid(), $1, $2::uuid, $3::uuid, $6) RETURNING library_id
			)
			INSERT INTO carlina.library_memberships (library_id, user_id, role, state, location_precision, membership_revision, created_by)
			SELECT library_id, $4::uuid, 'owner', 'active', 'exact', 1, $5::uuid FROM library
			RETURNING library_id::text`, library.Name, originals, previews, ownerID, session.User.ID, library.Language).Scan(&id); err != nil {
			return fmt.Errorf("create a library: %w", err)
		}
		if err := changelog.LogSetting(ctx, transaction, session.User.ID, session.ID, changelog.SettingChange{
			Of: changelog.Library, Name: library.Name, After: library.Name, ForGood: true,
		}); err != nil {
			return err
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.library_created", "library", id,
			"success", requestID, map[string]any{"owner_id": ownerID})
	})
	return id, err
}

// RenameLibrary is for the owners of the library.
func (repository *Repository) RenameLibrary(ctx context.Context, session Session, libraryID, name, requestID string) error {
	name, err := normalizeInitialLibraryName(name)
	if err != nil {
		return err
	}
	if !uuidPattern.MatchString(libraryID) {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := repository.holdSession(ctx, transaction, session); err != nil {
			return err
		}
		if err := freeLibraryName(ctx, transaction, libraryID, name); err != nil {
			return err
		}
		var before string
		err := transaction.QueryRow(ctx, `
			UPDATE carlina.libraries AS library SET name = $2, updated_at = clock_timestamp()
			FROM (SELECT library_id, name FROM carlina.libraries WHERE library_id = $1::uuid FOR UPDATE) AS before
			WHERE library.library_id = before.library_id AND EXISTS (
				SELECT FROM carlina.library_memberships AS member JOIN carlina.users AS person USING (user_id)
				WHERE member.library_id = library.library_id AND member.user_id = $3::uuid
				  AND member.state = 'active' AND member.role = 'owner' AND person.state = 'active')
			RETURNING before.name`, libraryID, name, session.User.ID).Scan(&before)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrForbidden
		}
		if err != nil {
			return fmt.Errorf("rename a library: %w", err)
		}
		if err := changelog.LogSetting(ctx, transaction, session.User.ID, session.ID, changelog.SettingChange{
			Of: changelog.Library, ID: libraryID, Name: name, Before: before, After: name,
		}); err != nil {
			return err
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "identity.library_renamed", "library", libraryID,
			"success", requestID, map[string]any{})
	})
}

// freeLibraryName refuses the name of another library, because people could not tell the
// two apart. It holds the lock of the first library, so that no two get one name at once.
func freeLibraryName(ctx context.Context, transaction pgx.Tx, libraryID, name string) error {
	if _, err := transaction.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.initial_library'))`); err != nil {
		return fmt.Errorf("lock the names of the libraries: %w", err)
	}
	var taken bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM carlina.libraries WHERE lower(name) = lower($2) AND library_id::text <> $1)`, libraryID, name).Scan(&taken); err != nil {
		return fmt.Errorf("compare the names of the libraries: %w", err)
	}
	if taken {
		return fmt.Errorf("%w: another library has this name", ErrConflict)
	}
	return nil
}
