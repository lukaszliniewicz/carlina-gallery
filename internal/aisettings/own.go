package aisettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// ErrInvalidLibrary means that the person cannot switch search on for a library.
var ErrInvalidLibrary = errors.New("search cannot be switched on for one of the libraries")

// ownSeconds is how long the model looks at a photo with 1, 2, 3 and 4 threads, on the
// computer of the numbers in package previews.
var ownSeconds = [...]float64{0.50, 0.29, 0.26, 0.24}

// OwnModel is how far the model is that the gallery runs itself.
type OwnModel struct {
	// State is absent, fetching or ready. It is fetching as long as somebody wants the
	// model and it is not there. Problem says why it does not go on. Without a connection,
	// there will be another attempt. The other problems wait for StartOwnModel.
	State        string             `json:"state"`
	Bytes        int64              `json:"bytes"`
	FetchedBytes int64              `json:"fetched_bytes"`
	FreeBytes    int64              `json:"free_bytes"`
	Problem      modelfiles.Problem `json:"problem"`
	// Seconds is for all photos.
	Photos  int   `json:"photos"`
	Seconds int64 `json:"seconds"`
}

// OwnModel says how far the model is. The time for all photos is for as many threads, and
// for a gallery that searches faces or not.
func (service *Service) OwnModel(ctx context.Context, threads int, searchFaces bool) (OwnModel, error) {
	current, err := service.current(ctx)
	if err != nil {
		return OwnModel{}, err
	}
	found := OwnModel{State: "absent"}
	found.Bytes, found.FetchedBytes = service.own.Sizes()
	if current.record.find(providers.OwnKey) >= 0 {
		if found.State = "ready"; service.own.Check() != nil {
			found.State = "fetching"
			found.Problem = service.fetching.Problem()
		}
	}
	photos, slower, err := previews.Speed(ctx, service.pool, searchFaces)
	if err != nil {
		return OwnModel{}, err
	}
	seconds, err := search.OwnModel{Repository: service.search}.Speed(ctx)
	if err != nil {
		return OwnModel{}, err
	}
	if seconds == 0 {
		seconds = slower * ownSeconds[min(max(threads, 1), len(ownSeconds))-1]
	}
	found.Photos, found.Seconds = photos, int64(math.Ceil(float64(photos)*seconds))
	return found, nil
}

// StartOwnModel saves at once all that somebody wants with one click: the model is
// connected, it is the one for search if there is no other, and the libraries have search.
// RunOwnModel then gets the files, which needs nobody who is signed in. If the model does
// not run on this computer, nothing changes, and the error wraps modelfiles.NotPossible.
func (service *Service) StartOwnModel(ctx context.Context, actor settings.Actor, libraries []string) error {
	current, err := service.current(ctx)
	if err != nil {
		return err
	}
	if current.record.find(providers.OwnKey) < 0 {
		if err := service.own.Try(ctx); err != nil {
			return fmt.Errorf("%w: %w", modelfiles.NotPossible, err)
		}
	}
	service.changingOwn.Lock()
	defer service.changingOwn.Unlock()
	own := search.OwnModel{Repository: service.search}
	err = service.changeOwn(ctx, actor, func(ctx context.Context, transaction pgx.Tx, saved *record) error {
		if saved.find(providers.OwnKey) < 0 {
			registry := providers.NewRegistry()
			if err := registry.Add(providers.Own(), nil); err != nil {
				return err
			}
			definition, spaces := registry.Definitions(providers.OwnKey)
			if err := own.ConnectTx(ctx, transaction, search.Actor(actor), definition, spaces); err != nil {
				return err
			}
			saved.Providers = append(saved.Providers, providers.Own())
			saved.OwnLibraries = nil
		}
		switched, err := own.SwitchOnTx(ctx, transaction, search.Actor(actor), libraries)
		if errors.Is(err, search.ErrForbidden) || errors.Is(err, search.ErrInvalidInput) {
			return ErrInvalidLibrary
		}
		saved.OwnLibraries = append(saved.OwnLibraries, switched...)
		return err
	})
	if err != nil {
		return err
	}
	service.fetching.Again()
	return nil
}

// RemoveOwnModel forgets the model and deletes its files. What it has computed stays, as
// with every provider. If its files have not come yet and there is no other model, search
// is off again where StartOwnModel has switched it on.
func (service *Service) RemoveOwnModel(ctx context.Context, actor settings.Actor) error {
	fetching := service.own.Check() != nil
	service.changingOwn.Lock()
	defer service.changingOwn.Unlock()
	err := service.changeOwn(ctx, actor, func(ctx context.Context, transaction pgx.Tx, saved *record) error {
		index := saved.find(providers.OwnKey)
		if index < 0 {
			return nil // Somebody may have put the files there.
		}
		if !fetching {
			saved.OwnLibraries = nil
		}
		err := search.OwnModel{Repository: service.search}.TakeBackTx(ctx, transaction, search.Actor(actor), providers.OwnKey, saved.OwnLibraries)
		saved.Providers, saved.OwnLibraries = slices.Delete(saved.Providers, index, index+1), nil
		return err
	})
	if err != nil {
		return err
	}
	service.fetching.Stop()
	service.own.Close()
	return service.own.Remove()
}

func (service *Service) changeOwn(ctx context.Context, actor settings.Actor, change func(context.Context, pgx.Tx, *record) error) error {
	return service.records.Change(ctx, actor, topic, func(ctx context.Context, transaction pgx.Tx, value []byte) (any, error) {
		var saved record
		if err := json.Unmarshal(value, &saved); err != nil {
			return nil, fmt.Errorf("read the AI providers: %w", err)
		}
		return &saved, change(ctx, transaction, &saved)
	})
}

// RunOwnModel gets the files of the model whenever somebody wants it and they are not
// there, until the context ends.
func (service *Service) RunOwnModel(ctx context.Context, logger *slog.Logger) {
	service.fetching.Run(ctx, logger, service.fetchOwn)
}

func (service *Service) fetchOwn(ctx context.Context) error {
	ready, err := service.fetching.Fetch(ctx, func(ctx context.Context) (bool, error) {
		current, err := service.current(ctx)
		return err == nil && current.record.find(providers.OwnKey) >= 0, err
	})
	if err != nil || !ready {
		return err
	}
	// Now it may answer searches.
	if _, err = service.check(ctx, providers.OwnKey); errors.Is(err, ErrNotFound) {
		return nil // Somebody has just removed it.
	}
	return err
}
