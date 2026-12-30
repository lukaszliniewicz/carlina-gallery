package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

type stubAlbums struct {
	err  error
	last string
}

func (stub *stubAlbums) Create(_ context.Context, _ albums.Actor, album albums.New) (string, error) {
	stub.last = fmt.Sprintf("create %s in %s, private %t, %s", album.Name, album.Library, album.Private, album.Selection)
	return "new", stub.err
}

func (stub *stubAlbums) Change(_ context.Context, _ albums.Actor, id string, change albums.Change) error {
	text := func(text *string) string {
		if text == nil {
			return "-"
		}
		return fmt.Sprintf("%q", *text)
	}
	stub.last = strings.Join([]string{"change", id, text(change.Name), text(change.Description), text(change.Order), text(change.Cover)}, " ")
	if change.Private != nil {
		stub.last += fmt.Sprintf(" private %t", *change.Private)
	}
	return stub.err
}

func (stub *stubAlbums) Delete(_ context.Context, _ albums.Actor, id string) error {
	stub.last = "delete " + id
	return stub.err
}

func (stub *stubAlbums) Move(_ context.Context, _ albums.Actor, id string, photoIDs []string, before string) error {
	stub.last = fmt.Sprintf("move %s %v %q", id, photoIDs, before)
	return stub.err
}

func (stub *stubAlbums) TakeBack(_ context.Context, actor albums.Actor, change changelog.Entry) error {
	stub.last = fmt.Sprintf("take back %s with %q", change.ID, actor.ProgramID)
	return stub.err
}

func TestAlbumsAreChangedAsAsked(t *testing.T) {
	t.Parallel()
	const album = `{"id":"%s","name":"Holiday","description":"","library":"","private":false,"smart":false,"order":"","created":"0001-01-01T00:00:00Z","photos":0,"cover":[],"may":{"change":false,"hide":false}}` + "\n"
	for _, test := range []struct{ method, address, body, want, answer string }{
		{"POST", "/api/v1/albums", `{"name":"Holiday","library":"l","private":true}`, "create Holiday in l, private true, ", fmt.Sprintf(album, "new")},
		{"POST", "/api/v1/albums", `{"name":"Trees","library":"l","selection":{"tag":"t"}}`, `create Trees in l, private false, {"tag":"t"}`, fmt.Sprintf(album, "new")},
		{"PATCH", "/api/v1/albums/1", `{"name":"Sea","order":"hand","private":false}`, `change 1 "Sea" - "hand" - private false`, fmt.Sprintf(album, "1")},
		{"PATCH", "/api/v1/albums/1", `{"description":"","cover":"p"}`, `change 1 - "" - "p"`, fmt.Sprintf(album, "1")},
		{"PATCH", "/api/v1/albums/1", `{"cover":null}`, `change 1 - - - ""`, fmt.Sprintf(album, "1")},
		{"DELETE", "/api/v1/albums/1", "", "delete 1", ""},
		{"POST", "/api/v1/albums/1/order", `{"photos":["a","b"],"before":"c"}`, `move 1 [a b] "c"`, ""},
	} {
		send := func(changes *stubAlbums, csrf bool) *httptest.ResponseRecorder {
			handler := New(Dependencies{
				Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
				Identity: authenticatedStub(identity.SystemRoleUser), Photos: &stubPhotoLists{}, Albums: changes,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
			})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, test.address, test.body, csrf))
			return response
		}
		changes := &stubAlbums{}
		if response := send(changes, false); response.Code != http.StatusForbidden || changes.last != "" {
			t.Errorf("%s %s from another site: %d, %q", test.method, test.address, response.Code, changes.last)
		}
		if response := send(changes, true); response.Code/100 != 2 || changes.last != test.want || response.Body.String() != test.answer {
			t.Errorf("%s %s: %d %s, asked for %q", test.method, test.address, response.Code, response.Body, changes.last)
		}
		for err, status := range map[error]int{
			albums.ErrNotAllowed: http.StatusForbidden, albums.ErrNeeded: http.StatusConflict, photolist.ErrNotFound: http.StatusNotFound, photolist.InputError("too long"): http.StatusBadRequest,
		} {
			if response := send(&stubAlbums{err: err}, true); response.Code != status {
				t.Errorf("%s %s: %v gives %d", test.method, test.address, err, response.Code)
			}
		}
	}
}
