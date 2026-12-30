//go:build integration

package aisettings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/modelfiles"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// ownGallery has a library of its administrator, and gets the model from a server that
// sends the half of it until released is closed.
type ownGallery struct {
	gallery
	photos   *testsupport.Gallery
	library  string
	contents []byte
	released chan struct{}
	model    *searchmodel.Model
}

func openOwnGallery(t *testing.T) *ownGallery {
	t.Helper()
	g := &ownGallery{gallery: openGallery(t), contents: bytes.Repeat([]byte("numbers "), 1000), released: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-g.released:
		default:
			writer.Header().Set("Content-Length", "8000")
			_, _ = writer.Write(g.contents[:4000])
			writer.(http.Flusher).Flush()
			select {
			case <-g.released:
			case <-request.Context().Done():
			}
			return
		}
		http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(g.contents))
	}))
	t.Cleanup(server.Close)
	hash := sha256.Sum256(g.contents)
	g.model = searchmodel.New(filepath.Join(t.TempDir(), "models"), 1)
	g.model.Address, g.model.Client = server.URL+"/", server.Client()
	g.model.Files.Files = []modelfiles.File{{Name: "model", Bytes: 8000, SHA256: hex.EncodeToString(hash[:])}}
	g.model.Try = func(context.Context) error { return nil }
	g.server.own, g.server.fetching = g.model, modelfiles.NewFetching(g.model.Files)
	g.photos = testsupport.NewGallery(t, g.pool, "photos")
	g.photos.AddPhoto(t, testsupport.Original{Name: "sea.jpg", ObjectKey: "originals/sea.jpg", Bytes: 8, Width: 60, Height: 40})
	g.library = g.photos.LibraryID
	return g
}

// run is the process of the server, until the returned function ends it.
func (g *ownGallery) run() (stop func()) {
	ctx, cancel := context.WithCancel(g.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.server.RunOwnModel(ctx, slog.New(slog.DiscardHandler))
	}()
	return func() { cancel(); <-done }
}

func (g *ownGallery) wait(t *testing.T, what string, reached func(OwnModel) bool) OwnModel {
	t.Helper()
	for {
		found, err := g.server.OwnModel(g.ctx, 1, false)
		if err != nil {
			t.Fatalf("wait until %s: %v", what, err)
		}
		if reached(found) {
			return found
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (g *ownGallery) searched(t *testing.T) (enabled bool, chosen search.SearchModels, inLibrary []search.LibraryModel) {
	t.Helper()
	library, err := g.server.search.Library(g.ctx, g.admin.UserID, g.library)
	if err != nil {
		t.Fatal(err)
	}
	if chosen, err = g.server.SearchModels(g.ctx); err != nil {
		t.Fatal(err)
	}
	return library.Enabled, chosen, library.Models
}

func TestOneClickGivesAGallerySearchByMeaning(t *testing.T) {
	g := openOwnGallery(t)
	own := search.OwnModel{Repository: g.server.search}
	stop := g.run()
	if found := g.wait(t, "nothing is there", func(OwnModel) bool { return true }); found.State != "absent" || found.Bytes != 8000 {
		t.Fatalf("a new gallery: %+v", found)
	}
	program := g.photos.ConnectProgram(t, g.admin.UserID, "Claude")
	if err := g.server.StartOwnModel(g.ctx, settings.Actor{UserID: program.UserID, SessionID: program.SessionID}, []string{g.library}); err != nil {
		t.Fatal(err)
	}
	var log []string
	if err := g.pool.QueryRow(g.ctx, `SELECT array_agg(change->>'of' ORDER BY at, change_id) FROM carlina.change_log`).Scan(&log); err != nil || !slices.Equal(log, []string{"search_model", "search"}) {
		t.Errorf("the log of what a program has done: %q, %v", log, err)
	}
	g.wait(t, "the first half is there", func(found OwnModel) bool { return found.State == "fetching" && found.FetchedBytes == 4000 })
	enabled, chosen, models := g.searched(t)
	if !enabled || chosen.SpaceID == "" || len(models) != 1 || !models[0].Fetching || models[0].Works || models[0].External {
		t.Fatalf("while the model is fetched: %t, %+v, %+v", enabled, chosen, models)
	}
	if working, err := own.WorkingModels(g.ctx); err != nil || len(working) != 0 {
		t.Fatalf("a model without its files works: %+v, %v", working, err)
	}

	// The next start goes on, although nobody is signed in any more.
	stop()
	if _, err := g.pool.Exec(g.ctx, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'signed_out'`); err != nil {
		t.Fatal(err)
	}
	close(g.released)
	defer g.run()()
	g.wait(t, "the model is there", func(found OwnModel) bool {
		working, err := own.WorkingModels(g.ctx)
		return err == nil && len(working) == 1 && found.State == "ready"
	})
	if _, _, models := g.searched(t); models[0].Fetching || !models[0].Works {
		t.Fatalf("with the model: %+v", models)
	}
	if others, err := g.server.search.WorkingModels(g.ctx); err != nil || len(others) != 0 {
		t.Fatalf("the worker for other services has the model: %+v, %v", others, err)
	}
	listed := g.providers(t)
	if len(listed) != 1 || listed[0].Kind != search.ProviderOwn || listed[0].Name != "SigLIP 2" || listed[0].Models[0].State != StateReady {
		t.Fatalf("providers = %+v", listed)
	}

	// Until it has worked, the time comes from a table.
	if found := g.wait(t, "it says the time", func(OwnModel) bool { return true }); found.Photos != 1 || found.Seconds != 1 {
		t.Errorf("before it has worked: %+v", found)
	}
	if err := own.SetSpeed(g.ctx, 6.5); err != nil {
		t.Fatal(err)
	}
	if found := g.wait(t, "it says the time", func(OwnModel) bool { return true }); found.Seconds != 7 {
		t.Errorf("after it has worked: %+v", found)
	}
}

func TestAStoppedDownloadTakesBackWhatTheClickHasDone(t *testing.T) {
	g := openOwnGallery(t)
	defer g.run()()
	start := func() {
		t.Helper()
		if err := g.server.StartOwnModel(g.ctx, g.admin, []string{g.library}); err != nil {
			t.Fatal(err)
		}
		g.wait(t, "the first half is there", func(found OwnModel) bool { return found.FetchedBytes == 4000 })
	}
	start()
	if err := g.server.RemoveOwnModel(g.ctx, g.admin); err != nil {
		t.Fatal(err)
	}
	enabled, _, models := g.searched(t)
	if found := g.wait(t, "it is gone", func(OwnModel) bool { return true }); found.State != "absent" || found.FetchedBytes != 0 || enabled || len(models) != 0 {
		t.Fatalf("after it was stopped: %+v, library: %t %+v", found, enabled, models)
	}

	// A library that had search before keeps it, and so does one with another model.
	if err := g.server.search.SetLibrary(g.ctx, search.Actor(g.admin), g.library, true); err != nil {
		t.Fatal(err)
	}
	start()
	if err := g.server.Remove(g.ctx, g.admin, providers.OwnKey); err != nil {
		t.Fatal(err)
	}
	if enabled, _, _ := g.searched(t); !enabled {
		t.Error("search is off, which was on before")
	}
	if err := g.server.search.SetLibrary(g.ctx, search.Actor(g.admin), g.library, false); err != nil {
		t.Fatal(err)
	}
	server := testsupport.NewEmbeddingServer(t, testsupport.EmbeddingModel{Name: "model"})
	other := g.connect(t, server, "model", "").Models[0].SpaceID
	start()
	if _, chosen, _ := g.searched(t); chosen.SpaceID != other || chosen.NextSpaceID != "" {
		t.Errorf("the click has replaced a model: %+v", chosen)
	}
	if err := g.server.RemoveOwnModel(g.ctx, g.admin); err != nil {
		t.Fatal(err)
	}
	if enabled, _, _ := g.searched(t); !enabled {
		t.Error("search is off, although there is another model")
	}

	// Somebody without a connection to the internet copies the files.
	if err := errors.Join(os.MkdirAll(g.model.Directory, 0o700), os.WriteFile(filepath.Join(g.model.Directory, "model"), g.contents, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := g.server.StartOwnModel(g.ctx, g.admin, nil); err != nil {
		t.Fatal(err)
	}
	g.wait(t, "the copied model works", func(found OwnModel) bool {
		listed := g.providers(t)
		return found.State == "ready" && listed[len(listed)-1].Models[0].State == StateReady
	})
}

func TestAClickThatCannotWorkChangesNothing(t *testing.T) {
	g := openOwnGallery(t)
	version := func() (version int64) {
		if err := g.pool.QueryRow(g.ctx, `SELECT COALESCE(max(version), 0) FROM carlina.settings WHERE topic = 'ai'`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	before := version()
	for _, library := range []string{"family", "00000000-0000-4000-8000-000000000001"} {
		if err := g.server.StartOwnModel(g.ctx, g.admin, []string{g.library, library}); !errors.Is(err, ErrInvalidLibrary) {
			t.Errorf("library %s: %v", library, err)
		}
	}
	g.model.Try = func(context.Context) error { return errors.New("illegal instruction") }
	if err := g.server.StartOwnModel(g.ctx, g.admin, nil); !errors.Is(err, modelfiles.NotPossible) {
		t.Errorf("on a computer that cannot run it: %v", err)
	}
	if enabled, _, _ := g.searched(t); enabled || version() != before || len(g.providers(t)) != 0 {
		t.Errorf("something has changed: %t, %+v", enabled, g.providers(t))
	}
	if _, err := g.server.Connect(g.ctx, g.admin, NewProvider{Kind: search.ProviderOwn}); !errors.Is(err, ErrInvalid) {
		t.Errorf("connecting it like another provider: %v", err)
	}
}
