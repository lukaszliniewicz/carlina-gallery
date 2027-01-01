package secondlook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// stub is a search that has found some photos, and a model that answers as told. The
// photos are called "0", "1" and so on.
type stub struct {
	best      photolist.Best
	libraries []string
	refused   map[string]error // by photo, when it is about to leave
	forbidden map[string]bool  // photos that the model may not have from the start
	broken    func(preview string) error
	reply     func(ctx context.Context, asked int) (float64, error)
	asked     atomic.Int32
	atOnce    atomic.Int32
	most      atomic.Int32
	opened    atomic.Int32
	words     atomic.Value
	judges    []providers.Judge
}

func newStub(photos int) *stub {
	stub := &stub{libraries: []string{"library"}, refused: map[string]error{}}
	stub.best.Words = "a beach"
	for index := range photos {
		id := fmt.Sprint(index)
		stub.best.Photos = append(stub.best.Photos, photolist.Photo{ID: id, Version: "v" + id, Previews: previews.Set{Small: &previews.Preview{ID: "p" + id}}})
	}
	stub.reply = func(context.Context, int) (float64, error) { return 0.5, nil }
	stub.judges = []providers.Judge{{Key: "home", DisplayName: "At home", ConfigDigest: "digest", AtOnce: 2, Speed: &providers.Speed{PerSecond: 4}}}
	return stub
}

func (stub *stub) Best(_ context.Context, _ string, _ photolist.Selection, limit int) (photolist.Best, error) {
	best := stub.best
	best.Photos = best.Photos[:min(limit, len(best.Photos))]
	return best, nil
}

func (stub *stub) LookLibraries(context.Context, string, string, string) ([]string, error) {
	return stub.libraries, nil
}

func (stub *stub) ToLookAt(_ context.Context, _ search.Looking, ids []string) ([]search.Photo, error) {
	var photos []search.Photo
	for _, id := range ids {
		if len(stub.libraries) != 0 && !stub.forbidden[id] {
			photos = append(photos, search.Photo{AssetID: id, RevisionID: "v" + id})
		}
	}
	return photos, nil
}

func (stub *stub) AuthorizeLook(_ context.Context, _ search.Looking, photo search.Photo) error {
	return stub.refused[photo.AssetID]
}

func (stub *stub) Judges(context.Context) ([]providers.Judge, error) { return stub.judges, nil }

func (stub *stub) Judge(ctx context.Context, _ providers.Judge, words string, _ []byte, authorize func(context.Context) error) (float64, error) {
	now := stub.atOnce.Add(1)
	defer stub.atOnce.Add(-1)
	for most := stub.most.Load(); now > most && !stub.most.CompareAndSwap(most, now); most = stub.most.Load() {
	}
	if err := authorize(ctx); err != nil {
		return 0, err
	}
	stub.words.Store(words)
	return stub.reply(ctx, int(stub.asked.Add(1)))
}

func (stub *stub) OpenPreview(_ context.Context, _, preview string, _ bool) (catalog.Delivery, error) {
	stub.opened.Add(1)
	if stub.broken != nil {
		if err := stub.broken(preview); err != nil {
			return catalog.Delivery{}, err
		}
	}
	return catalog.Delivery{Reader: io.NopCloser(bytes.NewReader(aPicture(300, 200)))}, nil
}

func aPicture(width, height int) []byte {
	var picture bytes.Buffer
	_ = jpeg.Encode(&picture, image.NewGray(image.Rect(0, 0, width, height)), nil)
	return picture.Bytes()
}

func (stub *stub) service() *Service {
	return New(stub, stub, stub, stub, slog.New(slog.DiscardHandler))
}

// lookAt collects what a look says.
func lookAt(ctx context.Context, service *Service, photos int) (began Began, answers []Answer, ended Ended, err error) {
	ended, err = service.Look(ctx, search.Actor{UserID: "user"}, Request{Photos: photos}, Listener{
		Began:  func(first Began) { began = first },
		Answer: func(answer Answer) { answers = append(answers, answer) },
	})
	return began, answers, ended, err
}

func TestTheModelLooksAtTheBestPhotosAndRemembersThem(t *testing.T) {
	stub := newStub(30)
	stub.best.Photos[3].Previews.Small = nil
	stub.refused["5"] = search.ErrNotPermitted
	stub.reply = func(context.Context, int) (float64, error) { time.Sleep(20 * time.Millisecond); return 0.5, nil }
	service := stub.service()
	began, answers, ended, err := lookAt(t.Context(), service, 20)
	if err != nil || began != (Began{Model: "At home", Photos: 20}) || len(answers) != 18 || ended != (Ended{Looked: 18, LeftOut: 2}) {
		t.Fatalf("began %+v, %d answers, ended %+v, %v", began, len(answers), ended, err)
	}
	for _, answer := range answers {
		if answer.Likely != 0.5 || answer.Version != "v"+answer.Photo || answer.Photo == "3" || answer.Photo == "5" {
			t.Errorf("answer = %+v", answer)
		}
	}
	if stub.words.Load() != "a beach" || stub.most.Load() != 2 {
		t.Errorf("it was asked for %q, %d at once", stub.words.Load(), stub.most.Load())
	}

	// Again, and a few more. Only those are new.
	if _, answers, _, err = lookAt(t.Context(), service, 25); err != nil || len(answers) != 23 || stub.asked.Load() != 23 {
		t.Errorf("%d answers after %d questions, %v", len(answers), stub.asked.Load(), err)
	}
	// What is remembered needs the same permission.
	stub.refused["0"] = search.ErrNotPermitted
	if _, answers, ended, err = lookAt(t.Context(), service, 20); err != nil || ended.LeftOut != 3 || slices.ContainsFunc(answers, func(answer Answer) bool { return answer.Photo == "0" }) {
		t.Errorf("ended %+v, %v", ended, err)
	}
}

func TestALookEndsWhenTheModelDoesNotWork(t *testing.T) {
	unavailable := &providers.ProviderError{Code: "provider.unavailable", Err: providers.ErrProviderUnavailable}
	unusable := &providers.ProviderError{Code: "provider.unusable_answers", Err: providers.ErrProviderResponse}
	for name, test := range map[string]struct {
		reply   func(ctx context.Context, asked int) (float64, error)
		problem string
		most    int32
		least   int
	}{
		"nothing answers":       {func(context.Context, int) (float64, error) { return 0, unavailable }, "second_look_no_answer", 4, 0},
		"it only says nonsense": {func(context.Context, int) (float64, error) { return 0, unusable }, "second_look_no_answer", 6, 0},
		"it says nonsense now and then": {func(_ context.Context, asked int) (float64, error) {
			if asked%4 == 0 {
				return 0, unusable
			}
			return 0.5, nil
		}, "", 40, 30},
		"somebody signs out": {func(context.Context, int) (float64, error) { return 0, access.ErrSignedOut }, "authentication_required", 4, 0},
		"the model changes":  {func(context.Context, int) (float64, error) { return 0, providers.ErrProviderConfigMismatch }, "second_look_changed", 4, 0},
		"something else":     {func(context.Context, int) (float64, error) { return 0, errors.New("the database is gone") }, "second_look_failed", 4, 0},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newStub(40)
			stub.reply = test.reply
			_, answers, ended, err := lookAt(t.Context(), stub.service(), 40)
			if err != nil || ended.Problem != test.problem || stub.asked.Load() > test.most || len(answers) < test.least || ended.Looked != len(answers) {
				t.Errorf("ended %+v, %v, after %d questions and %d answers", ended, err, stub.asked.Load(), len(answers))
			}
		})
	}
}

// One picture that cannot be read is no reason to give up all others, but a broken disk is.
func TestAPictureThatCannotBeRead(t *testing.T) {
	unreadable := fmt.Errorf("open an object: %w", &fs.PathError{Op: "open", Path: "/srv/private/ab/cd", Err: syscall.EIO})
	for name, test := range map[string]struct {
		broken func(preview string) error
		want   Ended
	}{
		"one": {func(preview string) error {
			if preview == "p3" {
				return unreadable
			}
			return nil
		}, Ended{Looked: 39, LeftOut: 1}},
		"all": {func(string) error { return unreadable }, Ended{LeftOut: 3, Problem: "second_look_failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			stub := newStub(40)
			stub.broken = test.broken
			var log bytes.Buffer
			service := New(stub, stub, stub, stub, slog.New(slog.NewTextHandler(&log, nil)))
			_, _, ended, err := lookAt(t.Context(), service, 40)
			if ended.LeftOut = min(ended.LeftOut, 3); err != nil || ended != test.want {
				t.Errorf("ended %+v, %v, want %+v", ended, err, test.want)
			}
			if text := log.String(); !strings.Contains(text, "input/output error") || strings.Contains(text, "private") {
				t.Errorf("the log says %s", text)
			}
		})
	}
}

func TestPhotosThatTheModelMayNotHaveAreLeftOut(t *testing.T) {
	stub := newStub(30)
	stub.forbidden = map[string]bool{"0": true, "4": true, "25": true}
	service := stub.service()
	for photos, want := range map[int]Ended{20: {Looked: 20, LeftOut: 2}, 30: {Looked: 27, LeftOut: 3}} {
		if _, _, ended, err := lookAt(t.Context(), service, photos); err != nil || ended != want {
			t.Errorf("at %d photos: %+v, %v, want %+v", photos, ended, err, want)
		}
	}
}

func TestALookStopsWithThePersonWhoWantedIt(t *testing.T) {
	stub := newStub(40)
	ctx, leave := context.WithCancel(t.Context())
	stub.reply = func(ctx context.Context, asked int) (float64, error) {
		if asked == 3 {
			leave()
		}
		if asked > 2 {
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return 0.5, nil
	}
	service := stub.service()
	if _, answers, ended, err := lookAt(ctx, service, 40); err != nil || ended.Problem != "" || ended.LeftOut != 0 || len(answers) != 2 {
		t.Fatalf("ended %+v, %v, after %d answers", ended, err, len(answers))
	}
	if len(service.looking) != 0 {
		t.Errorf("the look still counts: %v", service.looking)
	}
}

func TestOnePersonHasTwoLooksAtOnce(t *testing.T) {
	stub := newStub(5)
	goOn := make(chan struct{})
	stub.reply = func(context.Context, int) (float64, error) { <-goOn; return 0.5, nil }
	service := stub.service()
	var began, done sync.WaitGroup
	for range looksAtOnce {
		began.Add(1)
		done.Go(func() {
			_, err := service.Look(t.Context(), search.Actor{UserID: "user"}, Request{Photos: 5}, Listener{Began: func(Began) { began.Done() }, Answer: func(Answer) {}})
			if err != nil {
				t.Error(err)
			}
		})
	}
	began.Wait()
	if _, _, _, err := lookAt(t.Context(), service, 5); !errors.Is(err, ErrBusy) {
		t.Errorf("a third look: %v", err)
	}
	close(goOn)
	done.Wait()
	if stub.most.Load() > 2 {
		t.Errorf("the model got %d photos at once from both", stub.most.Load())
	}
	if _, _, _, err := lookAt(t.Context(), service, 5); err != nil {
		t.Errorf("after the others: %v", err)
	}
}

func TestWhatALookNeeds(t *testing.T) {
	stub := newStub(5)
	service := stub.service()
	for _, photos := range []int{0, -1, MostPhotos + 1} {
		if _, _, _, err := lookAt(t.Context(), service, photos); err == nil {
			t.Errorf("a look at %d photos", photos)
		}
	}
	if _, err := service.Look(t.Context(), search.Actor{UserID: "user"}, Request{Model: "other", Photos: 5}, Listener{}); !errors.Is(err, ErrNoModel) {
		t.Errorf("an unknown model: %v", err)
	}
	stub.libraries = nil
	if _, _, _, err := lookAt(t.Context(), service, 5); !errors.Is(err, ErrNoModel) {
		t.Errorf("without a consent: %v", err)
	}
	if models, err := service.Models(t.Context(), "user"); err != nil || len(models) != 0 {
		t.Errorf("models = %+v, %v", models, err)
	}
}

func TestTheLevelsFollowTheSpeed(t *testing.T) {
	for perSecond, want := range map[float64][]Level{
		0:    {},
		0.26: {{Photos: 20, Seconds: 77}},
		1.25: {{Photos: 20, Seconds: 16}, {Photos: 50, Seconds: 40}},
		3.4:  {{Photos: 20, Seconds: 6}, {Photos: 50, Seconds: 15}, {Photos: 130, Seconds: 39}},
		4.1:  {{Photos: 20, Seconds: 5}, {Photos: 60, Seconds: 15}, {Photos: 160, Seconds: 40}},
		30:   {{Photos: 150, Seconds: 5}, {Photos: 450, Seconds: 15}},
		1000: {{Photos: 500, Seconds: 1}},
	} {
		if got := levelsOf(perSecond); !slices.Equal(got, want) {
			t.Errorf("%v a second: %+v, want %+v", perSecond, got, want)
		}
	}
}

func TestThePictureIsSmall(t *testing.T) {
	for _, test := range []struct{ width, height, wantWidth, wantHeight int }{{600, 400, 384, 256}, {400, 600, 256, 384}, {300, 200, 300, 200}, {3000, 2, 384, 1}} {
		made, err := smaller(aPicture(test.width, test.height))
		if err != nil {
			t.Fatal(err)
		}
		size, err := jpeg.DecodeConfig(bytes.NewReader(made))
		if err != nil || size.Width != test.wantWidth || size.Height != test.wantHeight {
			t.Errorf("%d x %d became %d x %d, %v", test.width, test.height, size.Width, size.Height, err)
		}
	}
	if _, err := smaller([]byte("no picture")); !errors.Is(err, errUnprepared) {
		t.Errorf("error = %v", err)
	}
}

func TestOldAnswersAreForgotten(t *testing.T) {
	service := newStub(0).service()
	for index := range maximumKnown + 10 {
		service.remember(question{"digest", "words", fmt.Sprint(index)}, 0.5)
	}
	if len(service.known) != maximumKnown {
		t.Errorf("%d answers are remembered", len(service.known))
	}
}
