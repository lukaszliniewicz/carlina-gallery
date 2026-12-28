package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// originalsStub has originals that say their ID. Some have another name, some are
// gone, and one breaks off.
type originalsStub struct {
	stubGalleryService
	opened func()
}

func (stub *originalsStub) OpenOriginal(_ context.Context, _, id string, _ catalog.ByteRange) (catalog.Delivery, error) {
	if stub.opened != nil {
		stub.opened()
	}
	if strings.HasPrefix(id, "placed") {
		return catalog.Delivery{}, catalog.ErrPlaceWithheld
	}
	name, found := map[string]string{"1": "sea.jpg", "2": "SEA.JPG", "3": "sea.jpg", "4": "../missing.txt", "5": "half.jpg"}[id]
	if !found {
		return catalog.Delivery{}, catalog.ErrNotFound
	}
	text := "photo " + id
	delivery := catalog.Delivery{Filename: name, Length: int64(len(text)), Bytes: int64(len(text)), Reader: io.NopCloser(strings.NewReader(text))}
	if id == "5" {
		delivery.Reader = io.NopCloser(io.MultiReader(strings.NewReader("pho"), brokenReader{}))
	}
	return delivery, nil
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("the disk /private/path is gone") }

func archiveHandler(t *testing.T, gallery catalog.GalleryService, person *stubIdentityService, now func() time.Time) http.Handler {
	return New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Identity: person, Photos: &stubPhotoLists{}, Gallery: gallery, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: now,
	})
}

func askForArchive(t *testing.T, handler http.Handler, photos string) (address string) {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/photos/archive", `{"photos":`+photos+`}`, true))
	var answer struct {
		Address string
		Photos  int
		Bytes   int64
	}
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || response.Code != http.StatusOK || answer.Bytes != int64(7*answer.Photos) {
		t.Fatalf("%d %s", response.Code, response.Body)
	}
	return answer.Address
}

func TestAnArchiveOfOriginals(t *testing.T) {
	t.Parallel()
	now := authTestNow
	person := authenticatedStub(identity.SystemRoleUser)
	handler := archiveHandler(t, &originalsStub{}, person, func() time.Time { return now })
	fetch := func(method, address string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(method, address, "", false))
		return response
	}

	address := askForArchive(t, handler, `["1","2","3","gone.jpg","placed.jpg","4","5"]`)
	if response := fetch(http.MethodHead, address); response.Code != http.StatusMethodNotAllowed {
		t.Errorf("only looking: %d", response.Code)
	}
	response := fetch(http.MethodGet, address)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/zip" ||
		!strings.HasPrefix(response.Header().Get("Content-Disposition"), "attachment; filename=photos-") {
		t.Fatalf("%d %v", response.Code, response.Header())
	}
	archive, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		text, err := io.ReadAll(reader)
		if err != nil || file.Method != zip.Store || !file.Modified.Equal(authTestNow.Truncate(time.Second)) {
			t.Errorf("%s: method %d of %v, %v", file.Name, file.Method, file.Modified, err)
		}
		files[file.Name] = string(text)
	}
	if want := map[string]string{
		"sea.jpg": "photo 1", "SEA (2).JPG": "photo 2", "sea (3).jpg": "photo 3", ".._missing.txt": "photo 4", "half.jpg": "pho",
		"missing.txt": "These photos could not be read:\r\n\r\ngone.jpg\r\nhalf.jpg (only the beginning is here)\r\n" +
			"\r\nThese photos are left out, because their files say exactly where they were taken:\r\n\r\nplaced.jpg\r\n",
	}; !maps.Equal(files, want) {
		t.Errorf("the archive has %q, want %q", files, want)
	}

	if response := fetch(http.MethodGet, address); response.Code != http.StatusNotFound {
		t.Errorf("the address works twice: %d", response.Code)
	}
	for photos, want := range map[string]string{
		`["gone.jpg"]`:              `{"photos":1,"bytes":7,"unavailable":1}`,
		`["1","gone.jpg","gone 2"]`: `,"photos":3,"bytes":21,"unavailable":2}`,
		`["1","placed.jpg"]`:        `,"photos":2,"bytes":14,"place_withheld":1}`,
		`["gone.jpg","placed.jpg"]`: `{"photos":2,"bytes":14,"unavailable":1,"place_withheld":1}`,
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/photos/archive", `{"photos":`+photos+`}`, true))
		if !strings.HasSuffix(strings.TrimSpace(response.Body.String()), want) {
			t.Errorf("%s of a source that is gone: %s", photos, response.Body)
		}
	}
	address = askForArchive(t, handler, `["1"]`)
	person.session.ID = authTestUUID(2)
	if response := fetch(http.MethodGet, address); response.Code != http.StatusNotFound {
		t.Errorf("another session has the photos: %d", response.Code)
	}
	person.session.ID = authTestUUID(1)
	now = now.Add(archiveWaits + time.Second)
	if response := fetch(http.MethodGet, address); response.Code != http.StatusNotFound {
		t.Errorf("an old address works: %d", response.Code)
	}
}

// The browser must not take half of an archive for all of it.
func TestAnArchiveBreaksOffWithItsSession(t *testing.T) {
	t.Parallel()
	person := authenticatedStub(identity.SystemRoleUser)
	gallery := &originalsStub{}
	server := httptest.NewServer(archiveHandler(t, gallery, person, func() time.Time { return authTestNow }))
	defer server.Close()
	address := askForArchive(t, server.Config.Handler, `["1","2","3"]`)
	var opened atomic.Int32
	gallery.opened = func() {
		if opened.Add(1) == 2 {
			person.resolveErr = identity.ErrUnauthenticated
		}
	}
	request := authenticatedRequest(http.MethodGet, server.URL+address, "", false)
	request.RequestURI = ""
	response, err := server.Client().Do(request)
	if err == nil {
		defer response.Body.Close() //nolint:errcheck
		_, err = io.ReadAll(response.Body)
	}
	if err == nil || opened.Load() != 2 {
		t.Errorf("the archive is complete after %d photos", opened.Load())
	}
}

func TestOneArchiveAtATime(t *testing.T) {
	t.Parallel()
	archives := &archives{waiting: map[string]waitingArchive{}, running: map[string]bool{}}
	first, _ := archives.add("session", authTestNow, nil)
	second, err := archives.add("session", authTestNow, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, found := archives.start("session", strings.TrimPrefix(first, archiveAddress), authTestNow); found {
		t.Error("an address that has been replaced works")
	}
	_, done, found := archives.start("session", strings.TrimPrefix(second, archiveAddress), authTestNow)
	if !found {
		t.Fatal("the address does not work")
	}
	if _, err := archives.add("session", authTestNow, nil); !errors.Is(err, errArchiveRunning) {
		t.Errorf("two at a time: %v", err)
	}
	if _, err := archives.add("other", authTestNow, nil); err != nil {
		t.Errorf("another session has to wait: %v", err)
	}
	done()
	if _, err := archives.add("session", authTestNow, nil); err != nil || len(archives.running) != 0 {
		t.Errorf("after the first one: %v", err)
	}
}

func TestNamesInAnArchive(t *testing.T) {
	t.Parallel()
	names := archiveNames{missingName: 1}
	for _, test := range [][2]string{
		{"a.jpg", "a.jpg"}, {"A.JPG", "A (2).JPG"}, {"a (3).jpg", "a (3).jpg"}, {"a.jpg", "a (4).jpg"}, {"a (3).jpg", "a (3) (2).jpg"},
		{"missing.txt", "missing (2).txt"}, {" .", "photo"}, {"", "photo (2)"},
	} {
		if got := names.next(test[0]); got != test[1] {
			t.Errorf("%q is called %q, want %q", test[0], got, test[1])
		}
	}
	// Many cameras begin again with the same names. To try all numbers for each would take minutes.
	for range 50_000 {
		names.next("IMG_0001.JPG")
	}
	if got := names.next("IMG_0001.JPG"); got != "IMG_0001 (50001).JPG" {
		t.Errorf("the last one is called %q", got)
	}
}
