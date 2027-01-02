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
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

type stubPhotoChanges struct {
	err      error
	id, last string
	ended    bool
	steps    func(report func(photochanges.Progress))
}

func (stub *stubPhotoChanges) Apply(ctx context.Context, actor photochanges.Actor, which photolist.Which, _ photochanges.Change, report func(photochanges.Progress)) (photochanges.Result, error) {
	if stub.steps != nil {
		stub.steps(report)
	}
	stub.last = fmt.Sprintf("%v %s", which.Photos, which.Selection)
	if which.Expected != nil {
		stub.last += fmt.Sprint(" ", *which.Expected)
	}
	stub.ended = ctx.Err() != nil || actor.SessionID == "" || actor.CSRFHash == ""
	return photochanges.Result{ID: stub.id, Changed: 2, Refused: []photochanges.Refusal{}}, stub.err
}

func (stub *stubPhotoChanges) TakeBack(_ context.Context, actor photochanges.Actor, change changelog.Entry, _ func(photochanges.Progress)) (photochanges.Result, error) {
	stub.last = "take back " + change.ID + " in " + actor.SessionID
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
		"within":      {"within", `{"photos":["a","b"],"selection":{"trashed":true}}`, "", `{"photos":["a"]}`, nil, 200},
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

// Whoever changes a whole library sees how far it has come.
func TestALongChangeSaysHowFarItIs(t *testing.T) {
	t.Parallel()
	const result = `{"changed":2,"unchanged":0,"refused":[],"refused_total":0,"pending":false}` + "\n"
	step := func(report func(photochanges.Progress), done int, changed bool, wait time.Duration) {
		report(photochanges.Progress{Done: done, Of: 9000, Changed: changed})
		time.Sleep(wait)
	}
	for name, test := range map[string]struct {
		accept string
		steps  func(report func(photochanges.Progress))
		err    error
		status int
		want   string
	}{
		"many steps": {progressType, func(report func(photochanges.Progress)) {
			step(report, 0, false, 300*time.Millisecond)
			for done := 1000; done <= 9000; done += 1000 {
				step(report, done, true, 210*time.Millisecond)
			}
		}, nil, 200, `{"done":1000,"of":9000}` + "\n" + `{"done":4000,"of":9000}` + "\n" + `{"done":6000,"of":9000}` + "\n" + `{"done":9000,"of":9000}` + "\n" + result},
		"one long step": {progressType, func(report func(photochanges.Progress)) {
			step(report, 0, false, 900*time.Millisecond)
			step(report, 1000, true, 40*time.Second)
		}, nil, 200, strings.Repeat(`{"done":1000,"of":9000}`+"\n", 20) + result},
		"nobody lets go of the photos": {progressType, func(report func(photochanges.Progress)) { step(report, 0, false, 3*time.Second) }, nil, 200,
			`{"done":0,"of":9000}` + "\n" + result},
		"a short change": {progressType, func(report func(photochanges.Progress)) { step(report, 9000, true, 100*time.Millisecond) }, nil, 200, result},
		"another number": {progressType, nil, photolist.OtherNumber(815), 409, `"photos":815`},
		"signed out": {progressType, func(report func(photochanges.Progress)) { step(report, 1000, false, time.Second) }, photochanges.ErrSignedOut, 401,
			`"code":"authentication_required"`},
		"signed out after a while": {progressType, func(report func(photochanges.Progress)) { step(report, 0, false, 3*time.Second) }, photochanges.ErrSignedOut, 200,
			`{"done":0,"of":9000}` + "\n" + `{"error":{"code":"authentication_required",`},
		"nobody asks for it": {"application/json", func(report func(photochanges.Progress)) { step(report, 1000, true, 40*time.Second) }, nil, 200, result},
	} {
		synctest.Test(t, func(t *testing.T) {
			handler := New(Dependencies{
				Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
				Identity: authenticatedStub(identity.SystemRoleUser), Photos: &stubPhotoLists{}, PhotoChanges: &stubPhotoChanges{err: test.err, steps: test.steps},
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
			})
			response := httptest.NewRecorder()
			request := authenticatedRequest(http.MethodPost, "/api/v1/photos/changes", `{"photos":["a","b"],"change":{"rating":3}}`, true)
			request.Header.Set("Accept", test.accept)
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != test.status || (test.err == nil && body != test.want) || !strings.Contains(body, test.want) {
				t.Errorf("%s: %d %s", name, response.Code, body)
			}
			if lines := strings.Count(body, "\n") > 1; response.Flushed != lines || lines != (response.Result().Header.Get("Content-Type") == progressType) {
				t.Errorf("%s: flushed %t, %v", name, response.Flushed, response.Result().Header)
			}
		})
	}
}
