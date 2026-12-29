package search

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// LibrarySearch is what the people who manage a library see of its search.
type LibrarySearch struct {
	Enabled bool `json:"enabled"`
	// Paused means that the person who switched search on no longer manages the
	// library. New photos wait until somebody else switches it on.
	Paused bool `json:"paused"`
	// Models holds the model that answers searches, and after it the one that is
	// to replace it.
	Models []LibraryModel `json:"models"`
}

type LibraryModel struct {
	SpaceID  string `json:"space_id"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	External bool   `json:"external"`
	Works    bool   `json:"works"`
	// Fetching means that the gallery does not have the files of its own model yet.
	Fetching bool `json:"fetching"`
	Progress
	// Approvals is what an external model may have, the uploaded photos first.
	Approvals []consents.Approval `json:"approvals"`
}

// Progress counts photos. A photo whose preview cannot be made is in none of the
// numbers.
type Progress struct {
	Ready   int `json:"ready"`
	Waiting int `json:"waiting"`
	Failed  int `json:"failed"`
}

// Actor is a signed-in person who changes the search of a library.
type Actor struct {
	UserID    string
	SessionID string
	RequestID string
}

// visibilityCheckLimit is up to how many waiting photos are counted without
// those whose source is withdrawn. For a whole library that would take seconds.
const visibilityCheckLimit = 5000

// Library returns the search settings of a library and how far the models are.
func (repository *Repository) Library(ctx context.Context, userID, libraryID string) (LibrarySearch, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(libraryID) {
		return LibrarySearch{}, ErrInvalidInput
	}
	var result LibrarySearch
	err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		if err := authorizeLibraryManagement(ctx, transaction, userID, libraryID); err != nil {
			return err
		}
		err := transaction.QueryRow(ctx, `
			SELECT setting.enabled, setting.enabled AND NOT EXISTS (
				SELECT FROM carlina.users AS person
				LEFT JOIN carlina.library_memberships AS member
				  ON member.user_id = person.user_id AND member.library_id = setting.library_id AND member.state = 'active'
				WHERE person.user_id = setting.changed_by AND person.state = 'active'
				  AND (person.system_role = 'admin' OR member.role IN ('owner', 'manager')))
			FROM carlina.library_search AS setting WHERE setting.library_id = $1::uuid`, libraryID).Scan(&result.Enabled, &result.Paused)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read the search settings of a library: %w", err)
		}
		spaces, err := modelsInUse(ctx, transaction)
		if err != nil {
			return err
		}
		result.Models = make([]LibraryModel, len(spaces))
		for index, space := range spaces {
			model := LibraryModel{SpaceID: space.ID, Provider: space.ProviderKey, Name: space.ProviderName, External: space.External, Works: space.State == "active", Fetching: space.ProviderKind == ProviderOwn && space.State != "active", Approvals: []consents.Approval{}}
			allowed, err := readPermissions(ctx, transaction, space.ID, libraryID)
			if err != nil {
				return err
			}
			if result.Enabled {
				if model.Progress, err = progress(ctx, transaction, space.ID, libraryID, allowed); err != nil {
					return err
				}
			}
			if space.External {
				if model.Approvals, err = consents.Approvals(ctx, transaction, userID, libraryID, space.ProviderID, source.ProcessingEmbedding); err != nil {
					return err
				}
			}
			result.Models[index] = model
		}
		return nil
	})
	return result, err
}

// progress counts the photos of one library, or of all that have search.
func progress(ctx context.Context, database querier, spaceID, libraryID string, allowed consents.Parts) (Progress, error) {
	uploads, sources := allowed.Lists()
	const inLibrary = `library_id IN (SELECT library_id FROM carlina.library_search WHERE enabled AND ($4 = '' OR library_id = NULLIF($4, '')::uuid))`
	const waiting = unknownPhoto + ` AND ` + notFailed + ` AND (picture.preview_id IS NOT NULL OR NOT ` + previews.FailedSQL + `)`
	var result Progress
	err := database.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE vector.embedding IS NOT NULL),
			count(*) FILTER (WHERE `+waiting+`),
			count(*) FILTER (WHERE `+unknownPhoto+` AND NOT `+notFailed+`)`+photosOfModel+` AND asset.`+inLibrary,
		spaceID, uploads, sources, libraryID).Scan(&result.Ready, &result.Waiting, &result.Failed)
	if err == nil && result.Waiting > 0 && result.Waiting <= visibilityCheckLimit {
		err = database.QueryRow(ctx, `
			SELECT count(*) FROM (SELECT asset.asset_id, asset.library_id, revision.blob_id`+photosOfModel+` AND asset.`+inLibrary+` AND `+waiting+`) AS asset
			WHERE `+visible, spaceID, uploads, sources, libraryID).Scan(&result.Waiting)
	}
	if err != nil {
		return Progress{}, fmt.Errorf("count the photos that a search model knows: %w", err)
	}
	return result, nil
}

// SetLibrary switches search on or off for a library. Its vectors stay, so
// switching it on again costs nothing.
func (repository *Repository) SetLibrary(ctx context.Context, actor Actor, libraryID string, enabled bool) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		_, err := setLibraryTx(ctx, transaction, actor, libraryID, enabled)
		return err
	})
}

// setLibraryTx also says how it was before.
func setLibraryTx(ctx context.Context, transaction pgx.Tx, actor Actor, libraryID string, enabled bool) (before bool, err error) {
	err = changeLibraryTx(ctx, transaction, actor, libraryID, func(transaction pgx.Tx) error {
		var name string
		if err := transaction.QueryRow(ctx, `
			SELECT enabled, name FROM carlina.library_search JOIN carlina.libraries USING (library_id)
			WHERE library_id = $1::uuid`, libraryID).Scan(&before, &name); err != nil {
			return fmt.Errorf("read whether a library has search: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.library_search SET enabled = $2, changed_by = $3::uuid, changed_at = clock_timestamp()
			WHERE library_id = $1::uuid`, libraryID, enabled, actor.UserID); err != nil {
			return fmt.Errorf("switch search of a library: %w", err)
		}
		if err := changelog.LogSetting(ctx, transaction, actor.UserID, actor.SessionID, changelog.SettingChange{
			Of: changelog.Search, ID: libraryID, Name: name, Before: before, After: enabled,
		}); err != nil {
			return err
		}
		return insertAudit(ctx, transaction, actor.UserID, libraryID, "search.library_changed", "library", libraryID, actor.RequestID,
			map[string]any{"enabled": enabled})
	})
	return before, err
}

// Allow replaces what the actor lets the provider of an external model have. That is
// the consent for everything that the gallery sends to this provider.
func (repository *Repository) Allow(ctx context.Context, actor Actor, libraryID, spaceID string, uploaded bool, sourceIDs []string) error {
	return repository.changeLibrary(ctx, actor, libraryID, func(transaction pgx.Tx) error {
		models, err := modelsInUse(ctx, transaction)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(models, func(model Space) bool { return model.ID == spaceID && model.External })
		if index < 0 {
			return ErrConflict
		}
		err = consents.Give(ctx, transaction, consents.Actor{UserID: actor.UserID, RequestID: actor.RequestID}, libraryID, models[index].ProviderID, uploaded, sourceIDs)
		switch {
		case errors.Is(err, consents.ErrInvalid):
			return ErrInvalidInput
		case errors.Is(err, consents.ErrForbidden):
			return ErrForbidden
		}
		return err
	})
}

// RetryFailed lets the models try at once what they have failed on in a library.
func (repository *Repository) RetryFailed(ctx context.Context, actor Actor, libraryID string) error {
	return repository.changeLibrary(ctx, actor, libraryID, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.photo_vectors AS vector SET attempts = 0, retry_at = clock_timestamp()
			FROM carlina.assets AS asset
			WHERE asset.library_id = $1::uuid AND vector.revision_id = asset.current_revision_id
			  AND vector.failure IS NOT NULL`, libraryID); err != nil {
			return fmt.Errorf("try failed photos of a library again: %w", err)
		}
		return nil
	})
}

// changeLibrary checks the actor and locks the settings of the library. The
// worker waits for that before it sends or stores anything of the library.
func (repository *Repository) changeLibrary(ctx context.Context, actor Actor, libraryID string, change func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		return changeLibraryTx(ctx, transaction, actor, libraryID, change)
	})
}

func changeLibraryTx(ctx context.Context, transaction pgx.Tx, actor Actor, libraryID string, change func(pgx.Tx) error) error {
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(libraryID) || len(actor.RequestID) > 128 {
		return ErrInvalidInput
	}
	if err := access.RequireSession(ctx, transaction, actor.UserID, actor.SessionID); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `SELECT FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
		return fmt.Errorf("lock the search models: %w", err)
	}
	if err := authorizeLibraryManagement(ctx, transaction, actor.UserID, libraryID); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_search (library_id, enabled, changed_by) VALUES ($1::uuid, false, $2::uuid)
		ON CONFLICT (library_id) DO NOTHING`, libraryID, actor.UserID); err != nil {
		return fmt.Errorf("prepare the search settings of a library: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		SELECT FROM carlina.library_search WHERE library_id = $1::uuid FOR UPDATE`, libraryID); err != nil {
		return fmt.Errorf("lock the search settings of a library: %w", err)
	}
	return change(transaction)
}
