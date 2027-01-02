package search

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// SearchModels is how far the choice of the model for search has got.
type SearchModels struct {
	// SpaceID answers searches. NextSpaceID replaces it once it knows all photos.
	SpaceID     string `json:"space_id"`
	NextSpaceID string `json:"next_space_id"`
	// The numbers are those of the next model, or of the only one.
	Progress
	// Libraries is how many libraries hold the change up, because nobody has
	// allowed the next model to have their photos.
	Libraries int `json:"libraries_to_allow"`
}

// lockModelsTx comes before every change of the models, or of a provider. Who
// works with a model shares this lock and takes it first, too.
func lockModelsTx(ctx context.Context, transaction pgx.Tx) error {
	if _, err := transaction.Exec(ctx, `SELECT FROM carlina.installation WHERE singleton FOR NO KEY UPDATE`); err != nil {
		return fmt.Errorf("lock the search models: %w", err)
	}
	return nil
}

// ChooseModelTx makes a connected model the one for search. If another one
// answers searches now, that goes on until the new one knows all photos.
func (repository *Repository) ChooseModelTx(ctx context.Context, transaction pgx.Tx, actor Actor, spaceID string) error {
	if !uuidPattern.MatchString(spaceID) {
		return ErrInvalidInput
	}
	if err := lockModelsTx(ctx, transaction); err != nil {
		return err
	}
	chosen, err := readSpaces(ctx, transaction, ` WHERE space.space_id = $1::uuid AND space.state <> 'retired' AND provider.state <> 'disabled'`, spaceID)
	if err != nil {
		return err
	}
	if len(chosen) == 0 {
		return ErrNotFound
	}
	var before string
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(next_search_space_id, search_space_id)::text FROM carlina.installation
		WHERE singleton AND COALESCE(next_search_space_id, search_space_id) IS NOT NULL`).Scan(&before); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read the search model: %w", err)
	}
	if err := changelog.LogSetting(ctx, transaction, actor.UserID, actor.SessionID, changelog.SettingChange{
		Of: changelog.SearchModel, Name: chosen[0].DisplayName, Before: before, After: chosen[0].ID, ForGood: before == "",
	}); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation SET next_search_space_id = NULLIF($1::uuid, search_space_id) WHERE singleton`, spaceID); err != nil {
		return fmt.Errorf("choose the search model: %w", err)
	}
	return settleModelsTx(ctx, transaction, "", "")
}

// settleModelsTx brings the choice into line with the providers. A model that is
// no longer connected gives way: to the space that a changed provider has now,
// to the model that was to follow anyway, or to the fallback. If there is none
// of them, it stays chosen, in case somebody connects it again.
func settleModelsTx(ctx context.Context, transaction pgx.Tx, providerID, fallback string) error {
	type model struct {
		ID, ProviderID string
		Connected      bool
	}
	var current, next model
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(current.space_id::text, ''), COALESCE(current.provider_id::text, ''), COALESCE(current.state <> 'retired', false),
			COALESCE(next.space_id::text, ''), COALESCE(next.provider_id::text, ''), COALESCE(next.state <> 'retired', false)
		FROM carlina.installation AS installation
		LEFT JOIN carlina.embedding_spaces AS current ON current.space_id = installation.search_space_id
		LEFT JOIN carlina.embedding_spaces AS next ON next.space_id = installation.next_search_space_id
		WHERE installation.singleton`).Scan(
		&current.ID, &current.ProviderID, &current.Connected, &next.ID, &next.ProviderID, &next.Connected); err != nil {
		return fmt.Errorf("read the search models: %w", err)
	}
	if !next.Connected {
		former := next
		next = model{}
		if former.ID != "" && former.ProviderID == providerID && fallback != "" && fallback != current.ID {
			next = model{ID: fallback, Connected: true}
		}
	}
	if !current.Connected {
		switch {
		case fallback != "" && (current.ProviderID == providerID || next.ID == ""):
			current.ID = fallback
		case next.ID != "":
			current.ID, next.ID = next.ID, ""
		}
	}
	if next.ID == current.ID {
		next.ID = ""
	}
	return saveModelsTx(ctx, transaction, current.ID, next.ID)
}

// saveModelsTx also notes since when the other models are not used.
func saveModelsTx(ctx context.Context, transaction pgx.Tx, current, next string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET search_space_id = NULLIF($1, '')::uuid, next_search_space_id = NULLIF($2, '')::uuid
		WHERE singleton`, current, next); err != nil {
		return fmt.Errorf("save the search models: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.embedding_spaces
		SET unused_since = CASE WHEN space_id::text IN ($1, $2) THEN NULL ELSE clock_timestamp() END
		WHERE (space_id::text IN ($1, $2)) = (unused_since IS NOT NULL)`, current, next); err != nil {
		return fmt.Errorf("note which search models are not used: %w", err)
	}
	return nil
}

// modelsInUse returns the model that answers searches and the one that is to
// replace it, as far as they are connected.
func modelsInUse(ctx context.Context, database querier) ([]Space, error) {
	return readSpaces(ctx, database, `
		JOIN carlina.installation AS installation ON space.space_id IN (installation.search_space_id, installation.next_search_space_id)
		WHERE space.state <> 'retired' AND provider.state <> 'disabled'
		ORDER BY (space.space_id = installation.search_space_id) DESC`)
}

// WorkingModels returns the models of other services that need vectors and whose last
// check was good. The one that answers searches comes first.
func (repository *Repository) WorkingModels(ctx context.Context) ([]Space, error) {
	return repository.workingModels(ctx, false)
}

func (repository *Repository) workingModels(ctx context.Context, own bool) ([]Space, error) {
	models, err := modelsInUse(ctx, repository.pool)
	working := make([]Space, 0, len(models))
	for _, model := range models {
		if model.State == "active" && (model.ProviderKind == ProviderOwn) == own {
			working = append(working, model)
		}
	}
	return working, err
}

// Models says which models are in use, and how much of the photos of all
// libraries the latest of them knows.
func (repository *Repository) Models(ctx context.Context) (SearchModels, error) {
	var result SearchModels
	if err := repository.pool.QueryRow(ctx, `
		SELECT COALESCE(search_space_id::text, ''), COALESCE(next_search_space_id::text, '')
		FROM carlina.installation WHERE singleton`).Scan(&result.SpaceID, &result.NextSpaceID); err != nil {
		return SearchModels{}, fmt.Errorf("read the search models: %w", err)
	}
	latest := result.SpaceID
	if result.NextSpaceID != "" {
		latest = result.NextSpaceID
	}
	if latest == "" {
		return result, nil
	}
	permissions, err := readPermissions(ctx, repository.pool, latest, "")
	if err != nil {
		return SearchModels{}, err
	}
	if result.NextSpaceID != "" {
		if result.Libraries, err = librariesToAllow(ctx, repository.pool, latest, permissions); err != nil {
			return SearchModels{}, err
		}
	}
	result.Progress, err = progress(ctx, repository.pool, latest, "", permissions)
	return result, err
}

// FinishChange lets the next model answer from now on, if every library has
// allowed it and it knows every photo it may have. Photos that it failed on
// several times do not hold it up, unless they are most of them: then something is
// wrong with the model, and the present one keeps answering.
func (repository *Repository) FinishChange(ctx context.Context) (finished bool, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := lockModelsTx(ctx, transaction); err != nil {
			return err
		}
		models, err := readSpaces(ctx, transaction, `
			JOIN carlina.installation AS installation ON installation.next_search_space_id = space.space_id
			WHERE space.state = 'active' AND provider.state = 'active'`)
		if err != nil || len(models) == 0 {
			return err
		}
		next := models[0].ID
		permissions, err := readPermissions(ctx, transaction, next, "")
		if err != nil {
			return err
		}
		if waiting, err := librariesToAllow(ctx, transaction, next, permissions); err != nil || waiting != 0 {
			return err
		}
		uploads, sources := permissions.Lists()
		// A photo without a preview cannot be sent. If the present model finds it,
		// the change waits until it has one again.
		const comes = `(` + hasPicture + ` OR NOT ` + previews.FailedSQL + ` AND EXISTS (
			SELECT FROM carlina.photo_vectors AS known
			JOIN carlina.installation AS installation ON installation.search_space_id = known.space_id
			WHERE known.revision_id = asset.current_revision_id AND known.embedding IS NOT NULL))`
		var unknown bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT FROM (`+unknownPhotos+` AND `+notFailed+` AND `+comes+`) AS asset WHERE `+visible+`)`,
			next, uploads, sources).Scan(&unknown); err != nil {
			return fmt.Errorf("look for photos that the next search model does not know: %w", err)
		}
		if unknown {
			return nil
		}
		if known, err := progress(ctx, transaction, next, "", permissions); err != nil || known.Failed > known.Ready {
			return err
		}
		finished = true
		return saveModelsTx(ctx, transaction, next, "")
	})
	return finished, err
}

// DeleteUnusedVectors removes vectors of models that nobody has used for a week.
// Until then, going back to such a model costs nothing.
func (repository *Repository) DeleteUnusedVectors(ctx context.Context, limit int) (deleted int64, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		// Nobody can choose such a model again in the meantime.
		if err := lockModelsTx(ctx, transaction); err != nil {
			return err
		}
		command, err := transaction.Exec(ctx, `
			DELETE FROM carlina.photo_vectors AS vector
			USING (
				SELECT unused.revision_id, unused.space_id
				FROM carlina.photo_vectors AS unused
				JOIN carlina.embedding_spaces AS space ON space.space_id = unused.space_id
				WHERE space.unused_since < clock_timestamp() - interval '7 days'
				LIMIT $1
			) AS unused
			WHERE vector.revision_id = unused.revision_id AND vector.space_id = unused.space_id`, limit)
		if err != nil {
			return fmt.Errorf("delete vectors of unused search models: %w", err)
		}
		deleted = command.RowsAffected()
		return nil
	})
	return deleted, err
}

// SearchedWith returns the model that answers the searches of a person, or none if none
// of their libraries can be searched now.
func (repository *Repository) SearchedWith(ctx context.Context, userID string) (Space, bool, error) {
	space, err := searchSpace(ctx, repository.pool)
	if errors.Is(err, ErrEmbeddingUnavailable) {
		return Space{}, false, nil
	}
	if err != nil {
		return Space{}, false, err
	}
	libraries, err := searchedLibraries(ctx, repository.pool, space, userID)
	return space, len(libraries) != 0, err
}

// searchSpace returns the model that answers searches.
func searchSpace(ctx context.Context, database querier) (Space, error) {
	space, err := scanSpace(database.QueryRow(ctx, selectSpaces+`
		JOIN carlina.installation AS installation ON installation.search_space_id = space.space_id
		WHERE space.state = 'active' AND provider.state = 'active'`))
	if errors.Is(err, pgx.ErrNoRows) {
		return Space{}, ErrEmbeddingUnavailable
	}
	if err != nil {
		return Space{}, fmt.Errorf("read the search model: %w", err)
	}
	return space, nil
}
