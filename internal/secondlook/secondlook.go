// Package secondlook lets a model look again at the best results of a search by meaning.
//
// The first look compares one vector of each photo with the words, which takes a moment for
// all photos. A model that sees the photo and the words together knows much better whether
// they fit, but needs a part of a second for each photo. So it only gets the first ones.
package secondlook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	// MostPhotos is how many photos a search by meaning finds.
	MostPhotos = 500
	// fewestPhotos are about those that a page shows at once. Among fewer, nothing comes up
	// that somebody has not seen already.
	fewestPhotos = 20
	// looksAtOnce is for one person.
	looksAtOnce = 2
	// failuresInARow end a look. The cause is then probably not the photos.
	failuresInARow = 3
	// maximumKnown is how many answers are remembered, less than 200 bytes each.
	maximumKnown = 50_000
)

// usuallyFits is a likelihood for which d1-2b had nine of ten right photos above it in
// everyday searches among 3,600, and four of five above it were right.
const usuallyFits = 0.7

// levelTimes are how long people are ready to wait. An older graphics card gets to about
// 50 photos in the second one, which bring most of what a look at 150 does.
var levelTimes = []time.Duration{5 * time.Second, 15 * time.Second, 40 * time.Second}

const (
	ErrNoModel = photolist.Unavailable("no model for a second look is connected, or it may not have these photos")
	ErrBusy    = photolist.Unavailable("two of your searches are being looked at already, please wait for one of them")
)

// Model is one that somebody can let look at the results of a search.
type Model struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// LoadingSeconds is how much longer it takes if the model has to be loaded first, as far
	// as that is known.
	LoadingSeconds float64 `json:"loading_seconds"`
	Levels         []Level `json:"levels"`
	// Fits is the likelihood from which on most photos are what somebody means.
	Fits float64 `json:"fits"`
}

// Level is how thorough a look is: how many photos, and about how long that takes here.
type Level struct {
	Photos  int     `json:"photos"`
	Seconds float64 `json:"seconds"`
}

// levelsOf returns what a model manages in the times that people are ready to wait. If it
// does not get to the fewest photos that are worth it, it gets up to twice the time for
// them, and a slow model as long as it takes. A level with hardly more photos than the one
// before is left out.
func levelsOf(perSecond float64) []Level {
	levels := []Level{}
	if !(perSecond > 0) || math.IsInf(perSecond, 0) {
		return levels
	}
	for index, limit := range levelTimes {
		photos := int(min(perSecond*limit.Seconds(), MostPhotos)) / 10 * 10
		if photos < fewestPhotos {
			photos = fewestPhotos
			if index < len(levelTimes)-1 && float64(photos)/perSecond > 2*limit.Seconds() {
				continue
			}
		}
		if len(levels) == 0 || 2*photos >= 3*levels[len(levels)-1].Photos {
			levels = append(levels, Level{Photos: photos, Seconds: math.Ceil(float64(photos) / perSecond)})
		}
	}
	return levels
}

// Lists finds the photos of a search.
type Lists interface {
	Best(ctx context.Context, userID string, selection photolist.Selection, limit int) (photolist.Best, error)
}

// Permissions says what a model may have.
type Permissions interface {
	LookLibraries(ctx context.Context, userID, provider, digest string) ([]string, error)
	ToLookAt(ctx context.Context, looking search.Looking, assetIDs []string) ([]search.Photo, error)
	AuthorizeLook(ctx context.Context, looking search.Looking, photo search.Photo) error
}

// Models are the connected ones.
type Models interface {
	Judges(ctx context.Context) ([]providers.Judge, error)
	Judge(ctx context.Context, judge providers.Judge, words string, picture []byte, authorize func(context.Context) error) (float64, error)
}

// Pictures opens the previews that a person may see.
type Pictures interface {
	OpenPreview(ctx context.Context, userID, previewID string, jxl bool) (catalog.Delivery, error)
}

// Service looks at photos again. It remembers answers for a while, but only in memory:
// what people look for is not stored.
type Service struct {
	lists       Lists
	permissions Permissions
	models      Models
	pictures    Pictures
	logger      *slog.Logger

	mutex   sync.Mutex
	known   map[question]float64
	looking map[string]int // looks of each person
	places  map[string]*places
}

// question is what a model was asked: the digest belongs to its address and key, and the
// version to the file of the photo.
type question struct{ digest, words, version string }

// places are how many photos a model gets at the same time, from everybody together.
type places struct {
	*semaphore.Weighted
	atOnce int
}

func New(lists Lists, permissions Permissions, models Models, pictures Pictures, logger *slog.Logger) *Service {
	return &Service{
		lists: lists, permissions: permissions, models: models, pictures: pictures, logger: logger,
		known: map[question]float64{}, looking: map[string]int{}, places: map[string]*places{},
	}
}

// Models returns the models that may look at photos of this person.
func (service *Service) Models(ctx context.Context, userID string) ([]Model, error) {
	judges, err := service.models.Judges(ctx)
	if err != nil {
		return nil, err
	}
	models := []Model{}
	for _, judge := range judges {
		libraries, err := service.permissions.LookLibraries(ctx, userID, judge.Key, judge.ConfigDigest)
		if errors.Is(err, search.ErrProviderConfigChanged) {
			continue // It has just been changed.
		}
		if err != nil {
			return nil, err
		}
		if len(libraries) == 0 || judge.Speed == nil || judge.Speed.PerSecond <= 0 {
			continue
		}
		models = append(models, Model{
			Key: judge.Key, Name: judge.DisplayName, LoadingSeconds: judge.Speed.LoadingSeconds, Levels: levelsOf(judge.Speed.PerSecond), Fits: usuallyFits,
		})
	}
	return models, nil
}

// Request is which photos to look at again.
type Request struct {
	Selection photolist.Selection
	// Model is the key of a model. Without one, it is the first.
	Model string
	// Photos is how many of the best ones.
	Photos int
}

// Began is the first thing that a look says.
type Began struct {
	Model string `json:"model"`
	// Photos is how many the model will look at.
	Photos int `json:"photos"`
}

// Answer is about one photo.
type Answer struct {
	Photo   string `json:"photo"`
	Version string `json:"version"`
	// Likely says how likely the photo is what somebody is looking for, from 0 to 1.
	Likely float64 `json:"likely"`
}

// Ended is the last thing.
type Ended struct {
	Looked  int `json:"looked"`
	LeftOut int `json:"left_out"`
	// Problem is a code if the model has not looked at all of them.
	Problem string `json:"problem,omitempty"`
}

// Listener hears about a look, one thing after the other.
type Listener struct {
	Began  func(Began)
	Answer func(Answer)
}

// Look lets a model look at the best photos of a search. An error means that it has not
// begun.
func (service *Service) Look(ctx context.Context, actor search.Actor, request Request, listener Listener) (Ended, error) {
	if request.Photos < 1 || request.Photos > MostPhotos {
		return Ended{}, photolist.InputError("a second look is at 1 to 500 photos")
	}
	judge, err := service.choose(ctx, request.Model)
	if err != nil {
		return Ended{}, err
	}
	if !service.begin(actor.UserID) {
		return Ended{}, ErrBusy
	}
	defer service.end(actor.UserID)
	best, err := service.lists.Best(ctx, actor.UserID, request.Selection, MostPhotos)
	if err != nil {
		return Ended{}, err
	}
	looking := search.Looking{Actor: actor, Provider: judge.Key, Digest: judge.ConfigDigest, Album: best.Album}
	pictures := make(map[string]string, len(best.Photos))
	ids := make([]string, len(best.Photos))
	for index, photo := range best.Photos {
		ids[index] = photo.ID
		if photo.Previews.Small != nil {
			pictures[photo.Version] = photo.Previews.Small.ID
		}
	}
	photos, err := service.permissions.ToLookAt(ctx, looking, ids)
	if errors.Is(err, search.ErrProviderConfigChanged) || err == nil && len(photos) == 0 && len(ids) > 0 {
		return Ended{}, ErrNoModel
	}
	if err != nil {
		return Ended{}, err
	}
	// The ones before the last of them that the model may not have are left out, and without
	// enough others all of them.
	leftOut := len(ids) - len(photos)
	if len(photos) >= request.Photos {
		photos = photos[:request.Photos]
		leftOut = slices.Index(ids, photos[len(photos)-1].AssetID) + 1 - len(photos)
	}
	listener.Began(Began{Model: judge.DisplayName, Photos: len(photos)})
	look := look{service: service, judge: judge, looking: looking, words: best.Words, pictures: pictures, answer: listener.Answer}
	look.ended.LeftOut = leftOut
	return look.at(ctx, photos), nil
}

func (service *Service) choose(ctx context.Context, key string) (providers.Judge, error) {
	judges, err := service.models.Judges(ctx)
	if err != nil {
		return providers.Judge{}, err
	}
	for _, judge := range judges {
		if key == "" || judge.Key == key {
			return judge, nil
		}
	}
	return providers.Judge{}, ErrNoModel
}

func (service *Service) begin(userID string) bool {
	service.mutex.Lock()
	defer service.mutex.Unlock()
	if service.looking[userID] >= looksAtOnce {
		return false
	}
	service.looking[userID]++
	return true
}

func (service *Service) end(userID string) {
	service.mutex.Lock()
	defer service.mutex.Unlock()
	if service.looking[userID]--; service.looking[userID] == 0 {
		delete(service.looking, userID)
	}
}

func (service *Service) placesOf(judge providers.Judge) *places {
	service.mutex.Lock()
	defer service.mutex.Unlock()
	known := service.places[judge.Key]
	if known == nil || known.atOnce != judge.AtOnce {
		known = &places{semaphore.NewWeighted(int64(judge.AtOnce)), judge.AtOnce}
		service.places[judge.Key] = known
	}
	return known
}

func (service *Service) recall(asked question) (float64, bool) {
	service.mutex.Lock()
	defer service.mutex.Unlock()
	likely, known := service.known[asked]
	return likely, known
}

func (service *Service) remember(asked question, likely float64) {
	service.mutex.Lock()
	defer service.mutex.Unlock()
	if len(service.known) >= maximumKnown {
		for one := range service.known {
			delete(service.known, one)
			break
		}
	}
	service.known[asked] = likely
}

// look is one that has begun.
type look struct {
	service  *Service
	judge    providers.Judge
	looking  search.Looking
	words    string
	pictures map[string]string // the small previews by version of the photo
	answer   func(Answer)

	mutex    sync.Mutex
	ended    Ended
	failures int // in a row
}

// errEnough ends a look whose model does not work.
var errEnough = errors.New("the model for a second look does not work")

func (look *look) at(ctx context.Context, photos []search.Photo) Ended {
	places := look.service.placesOf(look.judge)
	group, under := errgroup.WithContext(ctx)
	// While the model looks at some, the pictures of the next ones are made ready.
	group.SetLimit(2 * look.judge.AtOnce)
	for _, photo := range photos {
		if under.Err() != nil {
			break
		}
		group.Go(func() error {
			if under.Err() != nil {
				return nil
			}
			likely, err := look.ask(under, places, photo)
			if under.Err() != nil {
				return nil // That says nothing about the photo.
			}
			return look.note(photo, likely, err)
		})
	}
	if err := group.Wait(); err != nil && look.ended.Problem == "" {
		look.ended.Problem = "second_look_failed"
	}
	return look.ended
}

func (look *look) ask(ctx context.Context, places *places, photo search.Photo) (float64, error) {
	authorize := func(ctx context.Context) error {
		return look.service.permissions.AuthorizeLook(ctx, look.looking, photo)
	}
	asked := question{look.judge.ConfigDigest, look.words, photo.RevisionID}
	if likely, known := look.service.recall(asked); known {
		return likely, authorize(ctx)
	}
	picture, err := look.picture(ctx, photo)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", errNoPicture, err)
	}
	if err := places.Acquire(ctx, 1); err != nil {
		return 0, err
	}
	defer places.Release(1)
	likely, err := look.service.models.Judge(ctx, look.judge, look.words, picture, authorize)
	if err == nil {
		look.service.remember(asked, likely)
	}
	return likely, err
}

// note writes down what has come of a photo, and says whether the look goes on.
func (look *look) note(photo search.Photo, likely float64, err error) error {
	look.mutex.Lock()
	defer look.mutex.Unlock()
	var failed *providers.ProviderError
	switch {
	case err == nil:
		look.ended.Looked++
		look.failures = 0
		look.answer(Answer{Photo: photo.AssetID, Version: photo.RevisionID, Likely: likely})
		return nil
	case errors.Is(err, search.ErrNotPermitted), errors.Is(err, errUnprepared), errors.Is(err, catalog.ErrNotFound), errors.Is(err, storage.ErrObjectNotFound):
		look.ended.LeftOut++
		return nil
	case errors.Is(err, errNoPicture):
		look.ended.LeftOut++
		look.failures++
		look.service.logger.Warn("read a small preview for a second look", "error", observability.Cause(err))
		if look.failures < failuresInARow {
			return nil
		}
		look.ended.Problem = "second_look_failed" // The disk is broken rather than one picture.
		return errEnough
	case errors.Is(err, access.ErrSignedOut):
		look.ended.Problem = "authentication_required"
		return errEnough
	case errors.Is(err, search.ErrProviderConfigChanged), errors.Is(err, providers.ErrProviderConfigMismatch), errors.Is(err, providers.ErrProviderNotConfigured):
		look.ended.Problem = "second_look_changed"
		return errEnough
	case errors.As(err, &failed):
		look.ended.LeftOut++
		look.failures++
		code := providers.ErrorCode(err)
		if look.failures < failuresInARow && code != "provider.unavailable" && code != "provider.timeout" && code != "provider.authentication" {
			return nil
		}
		look.service.logger.Warn("the model for a second look does not answer", "provider", look.judge.Key, "code", code)
		look.ended.Problem = "second_look_no_answer"
		return errEnough
	default:
		look.service.logger.Error("look again at a photo", "error", observability.Cause(err))
		look.ended.Problem = "second_look_failed"
		return errEnough
	}
}
