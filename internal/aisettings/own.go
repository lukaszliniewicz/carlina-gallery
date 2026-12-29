package aisettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// ErrInvalidLibrary means that the person cannot switch search on for a library.
var ErrInvalidLibrary = errors.New("search cannot be switched on for one of the libraries")

const (
	// ownRetryFirst is the pause after a download without a connection. It doubles up to
	// ownRetryLast, which is also how often the gallery looks whether the files still exist.
	ownRetryFirst = 3 * time.Minute
	ownRetryLast  = time.Hour
)

// ownSeconds is how long the model looks at a photo with 1, 2, 3 and 4 threads, on the
// computer of the numbers in package previews.
var ownSeconds = [...]float64{0.50, 0.29, 0.26, 0.24}

// OwnModel is how far the model is that the gallery runs itself.
type OwnModel struct {
	// State is absent, fetching or ready. It is fetching as long as somebody wants the
	// model and it is not there. Problem says why it does not go on. Without a connection,
	// there will be another attempt. The other problems wait for StartOwnModel.
	State        string              `json:"state"`
	Bytes        int64               `json:"bytes"`
	FetchedBytes int64               `json:"fetched_bytes"`
	FreeBytes    int64               `json:"free_bytes"`
	Problem      searchmodel.Problem `json:"problem"`
	// Seconds is for all photos.
	Photos  int   `json:"photos"`
	Seconds int64 `json:"seconds"`
}

// ownFetching is the download in the process that answers the pages.
type ownFetching struct {
	again chan struct{} // somebody wants it now
	// changing is for one StartOwnModel or RemoveOwnModel at a time. Otherwise the end of a
	// removal could stop the download that somebody has started after it.
	changing sync.Mutex
	mutex    sync.Mutex
	stop     context.CancelFunc
	problem  searchmodel.Problem
}

func (fetching *ownFetching) set(problem searchmodel.Problem, stop context.CancelFunc) {
	fetching.mutex.Lock()
	defer fetching.mutex.Unlock()
	fetching.problem, fetching.stop = problem, stop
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
			service.fetching.mutex.Lock()
			found.Problem = service.fetching.problem
			service.fetching.mutex.Unlock()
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
// not run on this computer, nothing changes, and the error wraps searchmodel.NotPossible.
func (service *Service) StartOwnModel(ctx context.Context, actor settings.Actor, libraries []string) error {
	current, err := service.current(ctx)
	if err != nil {
		return err
	}
	if current.record.find(providers.OwnKey) < 0 {
		if err := service.own.Try(ctx); err != nil {
			return fmt.Errorf("%w: %w", searchmodel.NotPossible, err)
		}
	}
	service.fetching.changing.Lock()
	defer service.fetching.changing.Unlock()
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
	service.fetching.mutex.Lock()
	service.fetching.problem = ""
	service.fetching.mutex.Unlock()
	select {
	case service.fetching.again <- struct{}{}:
	default:
	}
	return nil
}

// RemoveOwnModel forgets the model and deletes its files. What it has computed stays, as
// with every provider. If its files have not come yet and there is no other model, search
// is off again where StartOwnModel has switched it on.
func (service *Service) RemoveOwnModel(ctx context.Context, actor settings.Actor) error {
	fetching := service.own.Check() != nil
	service.fetching.changing.Lock()
	defer service.fetching.changing.Unlock()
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
	service.fetching.mutex.Lock()
	if service.fetching.stop != nil {
		service.fetching.stop()
	}
	service.fetching.mutex.Unlock()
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
// there, until the context ends. A download that was cut off goes on, also after a restart.
func (service *Service) RunOwnModel(ctx context.Context, logger *slog.Logger) {
	pause := ownRetryFirst
	for ctx.Err() == nil {
		problem, err := service.fetchOwn(ctx)
		wait := time.After(ownRetryLast)
		if err == nil {
			pause = ownRetryFirst
		} else if ctx.Err() == nil {
			logger.Warn("the model for search could not be fetched", "error", observability.Cause(err))
			switch problem {
			case searchmodel.NoConnection, "":
				wait, pause = time.After(pause), min(2*pause, ownRetryLast)
			default:
				wait = nil // The same would happen again.
			}
		}
		select {
		case <-ctx.Done():
		case <-wait:
		case <-service.fetching.again:
			pause = ownRetryFirst
		}
	}
}

func (service *Service) fetchOwn(ctx context.Context) (searchmodel.Problem, error) {
	fetchContext, stop := context.WithCancel(ctx)
	defer stop()
	// From here on, RemoveOwnModel can stop it. If that was faster, the model is not
	// connected any more.
	service.fetching.set("", stop)
	current, err := service.current(ctx)
	if err != nil || current.record.find(providers.OwnKey) < 0 {
		return "", err
	}
	if service.own.Check() != nil {
		err = service.own.Fetch(fetchContext)
		if fetchContext.Err() != nil {
			return "", nil
		}
		var problem searchmodel.Problem
		errors.As(err, &problem)
		service.fetching.set(problem, nil)
		if err != nil {
			return problem, err
		}
	}
	// Now it may answer searches.
	if _, err = service.check(ctx, providers.OwnKey); errors.Is(err, ErrNotFound) {
		return "", nil // Somebody has just removed it.
	}
	return "", err
}
