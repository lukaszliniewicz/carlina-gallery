//go:build integration

package workers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// searchFixture is a gallery with a worker for previews and one for search by
// meaning. The fixture itself is the model: it counts the pictures it gets.
type searchFixture struct {
	*previewFixture
	search   *search.Repository
	lists    *photolist.Repository
	embedder *EmbeddingWorker
	pictures []string
	session  testsupport.Session
	// meanwhile runs while a picture is at the model.
	meanwhile func()
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	f := &searchFixture{previewFixture: newPreviewFixture(t), meanwhile: func() {}}
	var err error
	if f.search, err = search.NewRepository(f.pool, f.queue); err != nil {
		t.Fatal(err)
	}
	f.lists = photolist.New(f.pool)
	f.lists.Model = search.NewTexts(f.pool, f, 100, 1, slog.New(slog.DiscardHandler))
	f.embedder, err = NewEmbedding(f.search, f, []storage.ObjectStore{f.store}, nil, EmbeddingOptions{})
	if err != nil {
		t.Fatal(err)
	}
	service, _ := providers.Builtin(search.ProviderOpenCLIP)
	model := service.Spaces[0]
	f.in(t, func(tx pgx.Tx) error {
		return f.search.SaveProviderTx(t.Context(), tx, search.ProviderDefinition{
			Key: service.Key, Kind: service.Kind, DisplayName: service.DisplayName, ConfigDigest: digestOf("address and key"),
		}, []search.SpaceDefinition{{
			ProviderKey: service.Key, Key: model.Key, Version: model.Version, DisplayName: model.DisplayName,
			ModelID: model.ModelID, ModelRevision: model.ModelRevision, Dimension: model.Dimension, NativeDimension: model.NativeDimension,
			AdapterContract: model.AdapterContract, PreprocessingDigest: digestOf("preprocessing"),
			InputRecipeKey: model.InputRecipeKey, InputFormatKey: model.InputFormatKey, DefinitionDigest: digestOf("definition"),
		}})
	})
	f.session = f.SignIn(t, f.UserID)
	if err := f.search.SetLibrary(t.Context(), search.Actor{UserID: f.UserID, SessionID: f.session.SessionID}, f.LibraryID, true); err != nil {
		t.Fatal(err)
	}
	return f
}

func digestOf(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func (f *searchFixture) EmbedImage(_ context.Context, space search.Space, _ string, picture []byte) ([]float32, error) {
	f.pictures = append(f.pictures, string(picture))
	f.meanwhile()
	return f.EmbedText(context.Background(), space, "")
}

func (f *searchFixture) EmbedText(_ context.Context, space search.Space, _ string) ([]float32, error) {
	vector := make([]float32, space.Dimension)
	vector[0] = 1
	return vector, nil
}

func (f *searchFixture) embed(t *testing.T, want EmbeddingSummary) {
	t.Helper()
	summary, err := f.embedder.RunOnce(t.Context())
	if err != nil || summary != want {
		t.Fatalf("embedding worker = %+v, %v, want %+v", summary, err, want)
	}
}

// expectProgress reads the numbers that the settings of the library show.
func (f *searchFixture) expectProgress(t *testing.T, want search.Progress) {
	t.Helper()
	status, err := f.search.Library(t.Context(), f.UserID, f.LibraryID)
	if err != nil || len(status.Models) != 1 || status.Models[0].Progress != want {
		t.Fatalf("search of the library = %+v, %v, want %+v", status, err, want)
	}
}

// expectFound searches as a page does.
func (f *searchFixture) expectFound(t *testing.T, want ...testsupport.Photo) {
	t.Helper()
	selection, err := photolist.ParseSelection(`{"meaning":"a flower"}`)
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.lists.Page(t.Context(), f.UserID, photolist.Query{Selection: selection, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var found, wanted []string
	for _, photo := range page.Photos {
		found = append(found, photo.ID)
	}
	slices.Sort(found)
	for _, photo := range want {
		wanted = append(wanted, photo.AssetID)
	}
	slices.Sort(wanted)
	if !slices.Equal(found, wanted) {
		t.Fatalf("found %v, want %v", found, wanted)
	}
}

func TestANewPhotoIsFoundWithoutAnybodyOpeningIt(t *testing.T) {
	f := newSearchFixture(t)
	first := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Embedded: 1})
	f.expectFound(t, first)

	added := f.unseenPhoto(t)
	f.embed(t, EmbeddingSummary{})
	f.expectProgress(t, search.Progress{Ready: 1, Waiting: 1})
	f.expectFound(t, first)
	f.maintain(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Embedded: 1})
	f.expectFound(t, first, added)
	f.expectProgress(t, search.Progress{Ready: 2})
	if !slices.Equal(f.pictures, []string{"medium.jpg", "medium.jpg"}) {
		t.Fatalf("the model got %q", f.pictures)
	}
}

func TestMakingAllPreviewsAgainComputesNoVectorAgain(t *testing.T) {
	f := newSearchFixture(t)
	photos := []testsupport.Photo{f.photo(t), f.photo(t)}
	makeAll := func() {
		t.Helper()
		if _, err := f.pool.Exec(t.Context(), `
			INSERT INTO carlina.settings (topic, value) VALUES ('previews', '{"round": 2}')
			ON CONFLICT (topic) DO UPDATE
			SET value = jsonb_build_object('round', (settings.value ->> 'round')::integer + 1)`); err != nil {
			t.Fatal(err)
		}
		before := f.files(t)
		f.maintain(t)
		if _, err := f.worker.RunOnce(t.Context(), 10); err != nil {
			t.Fatal(err)
		}
		if after := f.files(t); len(after) == len(before) {
			t.Fatal("no preview was made again")
		}
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Embedded: 2})

	// The previews change while the picture of a third photo is at the model.
	photos = append(photos, f.photo(t))
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.meanwhile = makeAll
	f.embed(t, EmbeddingSummary{Embedded: 1})
	f.meanwhile = func() {}
	makeAll()
	f.embed(t, EmbeddingSummary{})
	f.expectFound(t, photos...)
	if len(f.pictures) != 3 {
		t.Fatalf("the model got %d pictures of three photos", len(f.pictures))
	}
}

func TestAPhotoWhoseFileIsGoneGetsANewPreviewFirst(t *testing.T) {
	f := newSearchFixture(t)
	photo := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	for _, file := range f.files(t) {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	f.embed(t, EmbeddingSummary{Skipped: 1})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Embedded: 1})
	f.expectFound(t, photo)
}

func TestAPhotoWhosePreviewFailedIsFoundOnceItHasOne(t *testing.T) {
	f := newSearchFixture(t)
	good := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	bad := f.photo(t)
	f.before = func(context.Context) error {
		return &media.RenderError{Code: "media.preview_decode", Message: "the photo is damaged"}
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	f.embed(t, EmbeddingSummary{Embedded: 1})
	// Nobody waits for it for ever.
	f.expectProgress(t, search.Progress{Ready: 1})
	f.before = func(context.Context) error { return nil }
	if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1`, f.UserID); err != nil {
		t.Fatal(err)
	}
	if err := f.previews.RetryFailed(t.Context(), settings.Actor{UserID: f.UserID, SessionID: f.session.SessionID}); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Embedded: 1})
	f.expectFound(t, good, bad)
}

func TestNoVectorForAPhotoThatChangedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *searchFixture, testsupport.Photo){
		"moved to the trash": func(t *testing.T, f *searchFixture, photo testsupport.Photo) {
			f.SetTrashed(t, photo.AssetID, true)
		},
		"another original": func(t *testing.T, f *searchFixture, photo testsupport.Photo) {
			f.ReplaceOriginal(t, photo.AssetID, testsupport.Original{ObjectKey: "originals/new.jpg", SHA256: digestOf("new"), Bytes: 3, Width: 3, Height: 2})
		},
		"source withdrawn": func(t *testing.T, f *searchFixture, _ testsupport.Photo) { f.WithdrawFolder(t) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSearchFixture(t)
			photo := f.AddFolderPhoto(t, testsupport.Original{SHA256: digestOf("original"), Bytes: 8, Width: 3, Height: 2})
			testsupport.WritePreviewFile(t, f.root, f.AddPreview(t, photo, "medium"), "medium")
			f.meanwhile = func() { change(t, f, photo) }
			f.embed(t, EmbeddingSummary{Skipped: 1})
			var vectors int
			if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.photo_vectors`).Scan(&vectors); err != nil || vectors != 0 || len(f.pictures) != 1 {
				t.Fatalf("%d vectors after %d pictures, %v", vectors, len(f.pictures), err)
			}
		})
	}
}
