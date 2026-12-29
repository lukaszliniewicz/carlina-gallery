package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// embeddingStub stands for the repository and the provider. It notes what the
// worker does, in order.
type embeddingStub struct {
	models  []search.Space
	photos  []search.Photo
	picture previews.File
	log     []string
	sent    [][]byte
	stored  int

	open, authorize, store, provide error
	// late says what takes until the time for the photo is over.
	late string
	// provided answers one photo after the other, if it is there.
	provided []error
}

func (stub *embeddingStub) note(format string, arguments ...any) {
	stub.log = append(stub.log, fmt.Sprintf(format, arguments...))
}

func (stub *embeddingStub) Alone(ctx context.Context, work func(context.Context) error) error {
	return work(ctx)
}

func (stub *embeddingStub) WorkingModels(context.Context) ([]search.Space, error) {
	return stub.models, nil
}

func (stub *embeddingStub) Missing(context.Context, search.Space, int) ([]search.Photo, error) {
	return stub.photos, nil
}

// wait takes too long if this is what is late.
func (stub *embeddingStub) wait(ctx context.Context, what string) error {
	if stub.late != what {
		return nil
	}
	<-ctx.Done()
	return fmt.Errorf("%s: %w", what, ctx.Err())
}

func (stub *embeddingStub) Open(ctx context.Context, _ search.Space, photo search.Photo) (previews.File, error) {
	stub.note("open %s", photo.AssetID)
	if err := stub.wait(ctx, "open"); err != nil {
		return previews.File{}, err
	}
	return stub.picture, stub.open
}

func (stub *embeddingStub) Authorize(ctx context.Context, _ search.Space, _ search.Photo) error {
	stub.note("authorize")
	return errors.Join(stub.wait(ctx, "authorize"), stub.authorize)
}

func (stub *embeddingStub) EmbedImage(ctx context.Context, _ search.Space, _ string, data []byte) ([]float32, error) {
	stub.note("send")
	stub.sent = append(stub.sent, data)
	if err := stub.wait(ctx, "answer"); err != nil {
		// That is what the adapters make of an answer that is cut off.
		return nil, &providers.ProviderError{Code: "provider.response_invalid", Err: providers.ErrProviderResponse}
	}
	err := stub.provide
	if len(stub.provided) != 0 {
		err, stub.provided = stub.provided[0], stub.provided[1:]
	}
	if err != nil {
		return nil, err
	}
	return []float32{1}, nil
}

func (stub *embeddingStub) Store(context.Context, search.Space, search.Photo, []float32) error {
	stub.note("store")
	if stub.store == nil {
		stub.stored++
	}
	return stub.store
}

func (stub *embeddingStub) Fail(_ context.Context, _ search.Space, photo search.Photo, code string, again bool) error {
	stub.note("fail %s %s %t", photo.AssetID, code, again)
	return nil
}

func (stub *embeddingStub) PictureLost(_ context.Context, previewID string) error {
	stub.note("lost %s", previewID)
	return nil
}

func (stub *embeddingStub) FinishChange(context.Context) (bool, error) { return false, nil }

func (stub *embeddingStub) DeleteUnusedVectors(context.Context, int) (int64, error) { return 0, nil }

// newEmbeddingStub has one model and one photo, whose preview is in a store.
func newEmbeddingStub(t *testing.T) (*EmbeddingWorker, *embeddingStub) {
	t.Helper()
	data := []byte("a preview")
	digest := sha256.Sum256(data)
	store, err := storage.NewLocalStore("previews.test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	staged, err := store.Stage(t.Context(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	key, err := storage.OriginalObjectKey("00000000-0000-4000-8000-000000000001", staged.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Commit(t.Context(), staged, key); err != nil {
		t.Fatal(err)
	}
	stub := &embeddingStub{
		models: []search.Space{{ID: "model"}}, photos: []search.Photo{{AssetID: "1"}},
		picture: previews.File{ID: "preview", BackendKey: store.BackendKey(), ObjectKey: key, Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:])},
	}
	worker, err := NewEmbedding(stub, stub, []storage.ObjectStore{store}, nil, EmbeddingOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return worker, stub
}

func (stub *embeddingStub) run(t *testing.T, worker *EmbeddingWorker, want EmbeddingSummary, log ...string) {
	t.Helper()
	summary, err := worker.RunOnce(t.Context())
	if err != nil || summary != want {
		t.Errorf("summary = %+v, %v, want %+v", summary, err, want)
	}
	if !slices.Equal(stub.log, log) {
		t.Errorf("the worker did %q, want %q", stub.log, log)
	}
}

func TestAPictureIsSentAfterACheckAndForgotten(t *testing.T) {
	worker, stub := newEmbeddingStub(t)
	stub.run(t, worker, EmbeddingSummary{Embedded: 1}, "open 1", "authorize", "send", "store")
	if len(stub.sent) != 1 || strings.Trim(string(stub.sent[0]), "\x00") != "" {
		t.Errorf("the picture stays in memory: %q", stub.sent)
	}
}

func TestModelsGetAJPEGOfAJPEGXL(t *testing.T) {
	testsupport.PicturesProgram(t)
	worker, stub := newEmbeddingStub(t)
	for _, format := range []media.PreviewFormat{media.PreviewJPEG, media.PreviewJXL} {
		want := map[media.PreviewFormat]string{media.PreviewJPEG: "a preview", media.PreviewJXL: "a JPEG of a preview"}[format]
		stub.picture.Format = format
		data, err := readPicture(t.Context(), worker.stores, media.NewConverter(0), stub.picture, 1000)
		if err != nil || string(data) != want {
			t.Errorf("%s = %q, %v, want %q", format, data, err, want)
		}
	}
	var failure *embeddingFailure
	if _, err := readPicture(t.Context(), worker.stores, media.NewConverter(0), stub.picture, 10); !errors.As(err, &failure) || failure.code != "embedding.input_size" || failure.again {
		t.Errorf("a picture that is too large as a JPEG: %v", err)
	}
}

// A photo that may not be sent any more, or whose model has changed, is nobody's
// failure. Nothing is noted against it.
func TestARefusalIsNotAFailure(t *testing.T) {
	for _, refused := range []error{search.ErrNotPermitted, search.ErrProviderConfigChanged} {
		skipped := EmbeddingSummary{}
		if errors.Is(refused, search.ErrNotPermitted) {
			skipped.Skipped = 1
		}
		for name, test := range map[string]struct {
			prepare func(*embeddingStub)
			log     []string
		}{
			"when the picture is read": {func(stub *embeddingStub) { stub.open = refused }, []string{"open 1"}},
			"before it is sent":        {func(stub *embeddingStub) { stub.authorize = refused }, []string{"open 1", "authorize"}},
			// The adapters return the refusal of the check right before the request
			// as it is. Their own test shows that nothing is sent then.
			"in the last moment": {
				func(stub *embeddingStub) { stub.provide = fmt.Errorf("send: %w", refused) },
				[]string{"open 1", "authorize", "send"},
			},
			"when the vector is stored": {func(stub *embeddingStub) { stub.store = refused }, []string{"open 1", "authorize", "send", "store"}},
		} {
			t.Run(refused.Error()+" "+name, func(t *testing.T) {
				worker, stub := newEmbeddingStub(t)
				test.prepare(stub)
				stub.run(t, worker, skipped, test.log...)
				for _, picture := range stub.sent {
					if strings.Trim(string(picture), "\x00") != "" {
						t.Errorf("a refused picture stays in memory")
					}
				}
			})
		}
	}
}

func TestAChangedProviderEndsThePass(t *testing.T) {
	for _, changed := range []error{
		providers.ErrProviderConfigMismatch, providers.ErrProviderNotConfigured, providers.ErrSpaceMismatch, search.ErrEmbeddingUnavailable,
	} {
		worker, stub := newEmbeddingStub(t)
		stub.photos = append(stub.photos, search.Photo{AssetID: "2"})
		stub.provide = &providers.ProviderError{Code: "provider.config_mismatch", Err: changed}
		if errors.Is(changed, search.ErrEmbeddingUnavailable) {
			stub.provide = changed
		}
		stub.run(t, worker, EmbeddingSummary{}, "open 1", "authorize", "send")
	}
}

func TestOnlyFailuresOfThePhotoCountAgainstIt(t *testing.T) {
	broken := &providers.ProviderError{Code: "provider.request_rejected", Err: providers.ErrProviderUnavailable}
	for name, test := range map[string]struct {
		answers []error
		want    EmbeddingSummary
		fails   []string
	}{
		"a photo that the model rejects": {[]error{broken, nil, broken, nil}, EmbeddingSummary{Embedded: 2, Failed: 2}, []string{
			"fail 1 embedding.provider_request_rejected false", "fail 3 embedding.provider_request_rejected false",
		}},
		"three in a row": {[]error{broken, broken, broken, nil}, EmbeddingSummary{Failed: 3}, []string{
			"fail 1 embedding.provider_request_rejected false", "fail 2 embedding.provider_request_rejected false", "fail 3 embedding.provider_request_rejected false",
		}},
		"a server that is down": {
			[]error{nil, &providers.ProviderError{Code: "provider.remote_error", Retryable: true, Err: providers.ErrProviderUnavailable}},
			EmbeddingSummary{Embedded: 1, Failed: 1},
			[]string{"fail 2 embedding.provider_remote_error true"},
		},
		"a wrong key": {
			[]error{&providers.ProviderError{Code: "provider.authentication", Err: providers.ErrProviderUnavailable}},
			EmbeddingSummary{Failed: 1},
			[]string{"fail 1 embedding.provider_authentication true"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			worker, stub := newEmbeddingStub(t)
			stub.photos = []search.Photo{{AssetID: "1"}, {AssetID: "2"}, {AssetID: "3"}, {AssetID: "4"}}
			stub.provided = test.answers
			summary, err := worker.RunOnce(t.Context())
			if err != nil || summary != test.want {
				t.Errorf("summary = %+v, %v, want %+v", summary, err, test.want)
			}
			fails := slices.DeleteFunc(slices.Clone(stub.log), func(line string) bool { return !strings.HasPrefix(line, "fail") })
			if !slices.Equal(fails, test.fails) {
				t.Errorf("failures = %q, want %q", fails, test.fails)
			}
		})
	}
}

// Whatever has taken too long, the photo gets another chance, and the worker goes on.
func TestAPhotoWhoseTimeIsOverGetsAnotherChance(t *testing.T) {
	for late, steps := range map[string][]string{
		"open": {"open 1"}, "authorize": {"open 1", "authorize"}, "answer": {"open 1", "authorize", "send"},
	} {
		t.Run(late, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				worker, stub := newEmbeddingStub(t)
				stub.late = late
				stub.run(t, worker, EmbeddingSummary{Failed: 1}, append(steps, "fail 1 embedding.timeout true")...)
			})
		})
	}
}

func TestABrokenPreviewIsNotSent(t *testing.T) {
	for name, test := range map[string]struct {
		damage func(*previews.File)
		log    []string
		want   EmbeddingSummary
	}{
		"another content":  {func(file *previews.File) { file.SHA256 = strings.Repeat("0", 64) }, []string{"open 1", "fail 1 embedding.object_integrity false"}, EmbeddingSummary{Failed: 1}},
		"cut off":          {func(file *previews.File) { file.Bytes++ }, []string{"open 1", "fail 1 embedding.object_read true"}, EmbeddingSummary{Failed: 1}},
		"longer than said": {func(file *previews.File) { file.Bytes-- }, []string{"open 1", "fail 1 embedding.object_read true"}, EmbeddingSummary{Failed: 1}},
		"empty":            {func(file *previews.File) { file.Bytes = 0 }, []string{"open 1", "fail 1 embedding.input_size false"}, EmbeddingSummary{Failed: 1}},
		"too large":        {func(file *previews.File) { file.Bytes = 65 << 20 }, []string{"open 1", "fail 1 embedding.input_size false"}, EmbeddingSummary{Failed: 1}},
		"unknown store":    {func(file *previews.File) { file.BackendKey = "other" }, []string{"open 1", "fail 1 embedding.store_unavailable true"}, EmbeddingSummary{Failed: 1}},
		"file is gone": {
			func(file *previews.File) { file.ObjectKey = strings.Replace(file.ObjectKey, "00000000", "10000000", 1) },
			[]string{"open 1", "lost preview"}, EmbeddingSummary{Skipped: 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			worker, stub := newEmbeddingStub(t)
			test.damage(&stub.picture)
			stub.run(t, worker, test.want, test.log...)
		})
	}
}

func TestAStoppedWorkerBlamesNoPhoto(t *testing.T) {
	worker, stub := newEmbeddingStub(t)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	stub.provide = context.Canceled
	if _, err := worker.RunOnce(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a stopped worker returned %v", err)
	}
	if slices.ContainsFunc(stub.log, func(line string) bool { return strings.HasPrefix(line, "fail") }) {
		t.Errorf("a stopped worker did %q", stub.log)
	}
}

func TestABatchWaitsForMemoryAndMakesRoom(t *testing.T) {
	t.Parallel()
	worker, stub := newEmbeddingStub(t)
	stub.photos = []search.Photo{{AssetID: "1"}, {AssetID: "2"}, {AssetID: "3"}}
	var batch *EmbeddingBatch
	var ended []int
	worker.options.Begin = func(context.Context) (*EmbeddingBatch, error) { return batch, nil }
	if summary, err := worker.RunOnce(t.Context()); err != nil || summary != (EmbeddingSummary{}) || len(stub.log) != 0 {
		t.Fatalf("without memory: %+v, %v, %q", summary, err, stub.log)
	}
	batch = &EmbeddingBatch{
		Provider: stub, AtOnce: 1,
		Interrupted: func() bool { return stub.stored == 2 },
		End:         func(embedded int, _ time.Duration) { ended = append(ended, embedded) },
	}
	summary, err := worker.RunOnce(t.Context())
	if err != nil || summary.Embedded != 2 || summary.More || !slices.Equal(ended, []int{2}) {
		t.Errorf("a photo waits after two: %+v, %v, ended with %v", summary, err, ended)
	}
}
