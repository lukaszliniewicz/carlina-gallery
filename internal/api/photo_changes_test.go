package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

type stubPhotoChanges struct {
	err   error
	last  string
	ended bool
}

func (stub *stubPhotoChanges) Apply(ctx context.Context, actor photochanges.Actor, which photolist.Which, _ photochanges.Change) (photochanges.Result, error) {
	stub.last = fmt.Sprintf("%v %s", which.Photos, which.Selection)
	if which.Expected != nil {
		stub.last += fmt.Sprint(" ", *which.Expected)
	}
	stub.ended = ctx.Err() != nil || actor.SessionID == "" || actor.CSRFHash == ""
	return photochanges.Result{Changed: 2, Refused: []photochanges.Refusal{}}, stub.err
}

func TestChangesOfPhotos(t *testing.T) {
	t.Parallel()
	const good = `{"photos":["a","b"],"change":{"rating":3}}`
	for name, test := range map[string]struct {
		address, body, last, answer string
		err                         error
		status                      int
	}{
		"some photos": {"changes", good, "[a b] ", `{"changed":2,"unchanged":0,"refused":[],"refused_total":0,"pending":false}`, nil, 200},
		"a selection": {"changes", `{"selection":{"all":[]},"expected":812,"change":{"trash":true}}`, `[] {"all":[]} 812`, `"changed":2`, nil, 200},
		"no change":   {"changes", `{"photos":["a"]}`, "", "invalid_query", nil, 400},
		"a wrong one": {"changes", `{"photos":["a"],"change":{"rating":9}}`, "", "one to five stars", nil, 400},
		"another key": {"changes", `{"photos":["a"],"change":{"rating":3},"undo":true}`, "", "invalid_json", nil, 400},
		"other now":   {"changes", good, "[a b] ", `"code":"other_number","message":"the selection has 815 photos by now","request_id":"`, photolist.OtherNumber(815), 409},
		"with number": {"changes", good, "[a b] ", `"photos":815`, photolist.OtherNumber(815), 409},
		"signed out":  {"changes", good, "[a b] ", "authentication_required", photochanges.ErrSignedOut, 401},
		"look only":   {"changes", good, "[a b] ", "not_allowed", albums.ErrNotAllowed, 403},
		"broken":      {"changes", good, "[a b] ", "photos_failed", errors.New("secret"), 500},
		"summary":     {"summary", `{"photos":["a","b"]}`, "", `{"photos":0,"bytes":0,"tags":[],"albums":[]}`, nil, 200},
	} {
		send := func(changes *stubPhotoChanges, csrf bool) *httptest.ResponseRecorder {
			handler := New(Dependencies{
				Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
				Identity: authenticatedStub(identity.SystemRoleUser), Photos: &stubPhotoLists{}, PhotoChanges: changes,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
			})
			response := httptest.NewRecorder()
			request := authenticatedRequest(http.MethodPost, "/api/v1/photos/"+test.address, test.body, csrf)
			// The browser has gone away.
			ctx, cancel := context.WithCancel(request.Context())
			cancel()
			handler.ServeHTTP(response, request.WithContext(ctx))
			return response
		}
		changes := &stubPhotoChanges{err: test.err}
		if response := send(changes, false); response.Code != http.StatusForbidden || changes.last != "" {
			t.Errorf("%s from another site: %d, %q", name, response.Code, changes.last)
		}
		response := send(changes, true)
		if response.Code != test.status || changes.last != test.last || changes.ended || !strings.Contains(response.Body.String(), test.answer) || strings.Contains(response.Body.String(), "secret") {
			t.Errorf("%s: %d %s, asked for %q, ended %t", name, response.Code, response.Body, changes.last, changes.ended)
		}
	}
}
