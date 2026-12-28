package search

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
)

// OwnModel is the repository for the worker with the model that the gallery runs itself.
// It is another process than the one for the models of other services, and neither waits
// for the other. What comes after a change of the model is up to that one.
type OwnModel struct{ *Repository }

// Alone is like that of Repository, for this worker.
func (own OwnModel) Alone(ctx context.Context, work func(context.Context) error) error {
	return own.alone(ctx, "carlina.search.own", work)
}

// WorkingModels returns the model if it needs vectors and its files are there.
func (own OwnModel) WorkingModels(ctx context.Context) ([]Space, error) {
	return own.workingModels(ctx, true)
}

// FinishChange does nothing.
func (OwnModel) FinishChange(context.Context) (bool, error) { return false, nil }

// DeleteUnusedVectors does nothing.
func (OwnModel) DeleteUnusedVectors(context.Context, int) (int64, error) { return 0, nil }

// SetSpeed notes how long a photo took lately.
func (own OwnModel) SetSpeed(ctx context.Context, seconds float64) error {
	if _, err := own.pool.Exec(ctx, `
		UPDATE carlina.embedding_spaces AS space SET seconds_per_photo = $1
		FROM carlina.embedding_provider_profiles AS provider
		WHERE provider.provider_id = space.provider_id AND provider.kind = 'own' AND space.state <> 'retired'`, seconds); err != nil {
		return fmt.Errorf("note the speed of the search model: %w", err)
	}
	return nil
}

// Speed returns what SetSpeed has noted last, or 0.
func (own OwnModel) Speed(ctx context.Context) (seconds float64, err error) {
	err = own.pool.QueryRow(ctx, `
		SELECT COALESCE(max(space.seconds_per_photo), 0)::float8 FROM carlina.embedding_spaces AS space
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
		WHERE provider.kind = 'own' AND space.state <> 'retired'`).Scan(&seconds)
	if err != nil {
		return 0, fmt.Errorf("read the speed of the search model: %w", err)
	}
	return seconds, nil
}

// ConnectTx saves the model although it cannot work before its files are there. It is the
// one for search then, unless there is another one.
func (own OwnModel) ConnectTx(ctx context.Context, transaction pgx.Tx, actor Actor, provider ProviderDefinition, spaces []SpaceDefinition) error {
	provider.Unready = true
	if err := own.SaveProviderTx(ctx, transaction, provider, spaces); err != nil {
		return err
	}
	chosen, err := modelsInUse(ctx, transaction)
	if err != nil || len(chosen) == 0 || chosen[0].ProviderKind != ProviderOwn {
		return err
	}
	return changelog.LogSetting(ctx, transaction, actor.UserID, actor.SessionID, changelog.SettingChange{
		Of: changelog.SearchModel, Name: chosen[0].DisplayName, Before: "", After: chosen[0].ID, ForGood: true,
	})
}

// SwitchOnTx switches search on in libraries and returns those where it was off.
func (own OwnModel) SwitchOnTx(ctx context.Context, transaction pgx.Tx, actor Actor, libraries []string) (switched []string, err error) {
	libraries = slices.Clone(libraries)
	slices.Sort(libraries) // Nobody else locks them in another order.
	for _, library := range slices.Compact(libraries) {
		before, err := setLibraryTx(ctx, transaction, actor, library, true)
		if err != nil {
			return nil, err
		}
		if !before {
			switched = append(switched, library)
		}
	}
	return switched, nil
}

// TakeBackTx stops the use of the model. If no other one is chosen, search is off again in
// the given libraries.
func (own OwnModel) TakeBackTx(ctx context.Context, transaction pgx.Tx, actor Actor, providerKey string, libraries []string) error {
	if err := own.RetireProviderTx(ctx, transaction, providerKey); err != nil {
		return err
	}
	if others, err := modelsInUse(ctx, transaction); err != nil || len(others) > 0 {
		return err
	}
	for _, library := range libraries {
		// Whoever stops the model may not manage the library any more, or it is gone.
		if _, err := setLibraryTx(ctx, transaction, actor, library, false); err != nil && !errors.Is(err, ErrForbidden) {
			return err
		}
	}
	return nil
}
