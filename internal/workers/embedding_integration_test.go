//go:build integration

package workers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// searchFixture is a gallery with a worker for previews and one for search by
// meaning. The fixture itself is the model: it counts the pictures it gets.
type searchFixture struct {
	*previewFixture
	search   *search.Repository
	results  *search.ResultScopeRepository
	embedder *EmbeddingWorker
	spaceID  string
	session  string
	pictures []string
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
	if f.results, err = search.NewResultScopeRepository(f.pool, f.search, f); err != nil {
		t.Fatal(err)
	}
	f.embedder, err = NewEmbedding(f.search, f.queue, f, []storage.ObjectStore{f.store}, EmbeddingOptions{WorkerID: "test"})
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
	spaces, err := f.search.ListSpaces(t.Context())
	if err != nil || len(spaces) != 1 {
		t.Fatalf("spaces = %+v, %v", spaces, err)
	}
	f.spaceID = spaces[0].ID
	if err := f.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, repeat('a', 64), repeat('b', 64), auth_revision, now() + interval '1 hour', now() + interval '1 hour'
		FROM carlina.users WHERE user_id = $1::uuid RETURNING session_id::text`, f.UserID).Scan(&f.session); err != nil {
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

// start begins an index of the whole library.
func (f *searchFixture) start(t *testing.T) search.Run {
	t.Helper()
	run, err := f.search.CreateRun(t.Context(), search.CreateRunRequest{
		LibraryID: f.LibraryID, SpaceID: f.spaceID, CreatedBy: f.UserID, AllowManaged: true, ActivateWhenReady: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (f *searchFixture) embed(t *testing.T, want EmbeddingSummary) {
	t.Helper()
	f.embedder.nextWake = time.Time{}
	summary, err := f.embedder.RunOnce(t.Context(), 100)
	if err != nil || summary != want {
		t.Fatalf("embedding worker = %+v, %v, want %+v", summary, err, want)
	}
}

func (f *searchFixture) expectRun(t *testing.T, id string, state search.RunState, succeeded, reused, failed, skipped int) {
	t.Helper()
	run, err := f.search.GetRun(t.Context(), f.UserID, id)
	if err != nil || run.State != state || run.SucceededItems != succeeded || run.ReusedItems != reused || run.FailedItems != failed || run.SkippedItems != skipped {
		t.Fatalf("run = %+v, %v", run, err)
	}
}

// expectFound searches as a page does.
func (f *searchFixture) expectFound(t *testing.T, want ...testsupport.Photo) {
	t.Helper()
	result, err := f.results.CreateResultScope(t.Context(), search.ResultScopeCreateInput{
		Actor: search.ResultScopeActor{UserID: f.UserID, SessionID: f.session}, Query: "a flower",
	})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := f.pool.Query(t.Context(), `SELECT asset_id::text FROM carlina.search_result_scope_items WHERE result_id = $1::uuid ORDER BY 1`, result.ID)
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	var wanted []string
	for _, photo := range want {
		wanted = append(wanted, photo.AssetID)
	}
	slices.Sort(wanted)
	if !slices.Equal(found, wanted) {
		t.Fatalf("found %v, want %v", found, wanted)
	}
}

// keepUp switches the automatic index on.
func (f *searchFixture) keepUp(t *testing.T, from search.Run) {
	t.Helper()
	if _, err := f.search.SetCPUMaintenance(t.Context(), search.SetCPUMaintenanceRequest{
		LibraryID: f.LibraryID, ActorID: f.UserID, FromRunID: from.ID, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
}

// letUpkeepLook lets the automatic index compare the library with its last run at
// the next opportunity, and start a run without waiting for more changes.
func (f *searchFixture) letUpkeepLook(t *testing.T) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `
		UPDATE carlina.embedding_cpu_maintenance
		SET next_check_at = now(), pending_since = pending_since - interval '6 minutes',
			quiet_since = quiet_since - interval '6 minutes', last_start_at = last_start_at - interval '6 minutes'`); err != nil {
		t.Fatal(err)
	}
}

func (f *searchFixture) upkeepState(t *testing.T) string {
	t.Helper()
	upkeep, err := f.search.GetCPUMaintenance(t.Context(), f.UserID, f.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	return upkeep.State
}

func TestANewPhotoIsFoundWithoutAnybodyOpeningIt(t *testing.T) {
	f := newSearchFixture(t)
	first := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	run := f.start(t)
	f.embed(t, EmbeddingSummary{Claimed: 2, Succeeded: 2})
	f.expectFound(t, first)
	f.keepUp(t, run)
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{Claimed: 1, Succeeded: 1, Reused: 1})

	added := f.unseenPhoto(t)
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{})
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{Claimed: 2, Succeeded: 1, Reused: 1, Waiting: 1})
	if job := f.job(t, added); job.Priority != previews.PriorityAI {
		t.Fatalf("preview job = %+v", job)
	}
	f.expectFound(t, first)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Claimed: 1, Succeeded: 1})
	f.expectFound(t, first, added)
	if !slices.Equal(f.pictures, []string{"medium", "medium"}) {
		t.Fatalf("the model got %q", f.pictures)
	}
}

func TestMakingAllPreviewsAgainComputesNoVectorAgain(t *testing.T) {
	f := newSearchFixture(t)
	old := []testsupport.Photo{f.photo(t), f.photo(t)}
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
	f.start(t)
	f.embed(t, EmbeddingSummary{Claimed: 3, Succeeded: 3})

	// In a run that is under way the previews change before a photo gets its
	// turn, and once more while its picture is at the model.
	added := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	run := f.start(t)
	if summary, err := f.embedder.RunOnce(t.Context(), 1); err != nil || summary != (EmbeddingSummary{Claimed: 1, Succeeded: 1, Reused: 2}) {
		t.Fatalf("start of the run = %+v, %v", summary, err)
	}
	makeAll()
	f.meanwhile = makeAll
	f.embed(t, EmbeddingSummary{Claimed: 1, Succeeded: 1})
	f.expectRun(t, run.ID, search.RunReady, 3, 2, 0, 0)
	if len(f.pictures) != 3 {
		t.Fatalf("the model got %d pictures of three photos", len(f.pictures))
	}

	// The automatic index sees no change either, and a new index asks for nothing.
	f.keepUp(t, run)
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{Claimed: 1, Succeeded: 1, Reused: 3})
	f.meanwhile = func() {}
	makeAll()
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{})
	if state := f.upkeepState(t); state != "watching" {
		t.Fatalf("after new previews the automatic index is %s", state)
	}
	f.start(t)
	f.embed(t, EmbeddingSummary{Claimed: 1, Succeeded: 1, Reused: 3})
	f.expectFound(t, append(old, added)...)
	if len(f.pictures) != 3 {
		t.Fatalf("the model got %d pictures of three photos", len(f.pictures))
	}
}

func TestAPhotoWithoutAPreviewWaitsAndGoesOn(t *testing.T) {
	f := newSearchFixture(t)
	photo := f.unseenPhoto(t)
	run := f.start(t)
	f.embed(t, EmbeddingSummary{Claimed: 2, Succeeded: 1, Waiting: 1})
	for range 5 {
		f.embed(t, EmbeddingSummary{})
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	// The file disappears before the vector is made. The preview is made again.
	for _, file := range f.files(t) {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	f.embed(t, EmbeddingSummary{Claimed: 1, Waiting: 1})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.embed(t, EmbeddingSummary{Claimed: 1, Succeeded: 1})
	f.expectRun(t, run.ID, search.RunReady, 1, 0, 0, 0)
	f.expectFound(t, photo)
	var failures int
	if err := f.pool.QueryRow(t.Context(), `SELECT max(failure_count) FROM carlina.jobs`).Scan(&failures); err != nil || failures != 0 {
		t.Fatalf("waiting used up %d attempts, %v", failures, err)
	}
}

func TestAPhotoWhosePreviewFailedIsFoundOnceItHasOne(t *testing.T) {
	f := newSearchFixture(t)
	good := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	bad := f.photo(t)
	run := f.start(t)
	f.embed(t, EmbeddingSummary{Claimed: 3, Succeeded: 2, Waiting: 1})
	f.before = func(context.Context) error {
		return &media.DerivativeError{Code: "media.derivative_decode", Message: "the photo is damaged"}
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	f.embed(t, EmbeddingSummary{Claimed: 1, Dead: 1})
	f.expectRun(t, run.ID, search.RunReadyPartial, 1, 0, 1, 0)

	// It does not start run after run as long as nothing has changed.
	f.keepUp(t, run)
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{Claimed: 2, Succeeded: 1, Reused: 1, Dead: 1})
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{})
	if state := f.upkeepState(t); state != "watching" {
		t.Fatalf("with a damaged photo the automatic index is %s", state)
	}
	f.before = func(context.Context) error { return nil }
	if err := f.previews.RetryFailed(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{})
	f.letUpkeepLook(t)
	f.embed(t, EmbeddingSummary{Claimed: 2, Succeeded: 2, Reused: 1})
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
			f.addMedium(t, photo)
			f.meanwhile = func() { change(t, f, photo) }
			run := f.start(t)
			f.embed(t, EmbeddingSummary{Claimed: 2, Succeeded: 2})
			f.expectRun(t, run.ID, search.RunFailed, 0, 0, 0, 1)
			var vectors int
			if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.embedding_facts`).Scan(&vectors); err != nil || vectors != 0 || len(f.pictures) != 1 {
				t.Fatalf("%d vectors after %d pictures, %v", vectors, len(f.pictures), err)
			}
		})
	}
}

// addMedium gives a photo a medium preview without the worker, which would have
// to fetch its original first.
func (f *previewFixture) addMedium(t *testing.T, photo testsupport.Photo) {
	t.Helper()
	f.AddPreview(t, photo, "medium")
	if _, err := f.pool.Exec(t.Context(), `
		UPDATE carlina.previews SET sha256 = $2, byte_length = length('medium') WHERE revision_id = $1::uuid`,
		photo.RevisionID, digestOf("medium")); err != nil {
		t.Fatal(err)
	}
	var file previews.File
	f.in(t, func(tx pgx.Tx) (err error) {
		file, err = previews.Find(t.Context(), tx, photo.RevisionID, media.PreviewMedium)
		return err
	})
	path := filepath.Join(f.root, filepath.FromSlash(file.ObjectKey))
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o750), os.WriteFile(path, []byte("medium"), 0o600)); err != nil {
		t.Fatal(err)
	}
}
