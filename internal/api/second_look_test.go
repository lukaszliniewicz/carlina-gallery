package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/secondlook"
)

type stubSecondLook struct {
	err   error
	wait  time.Duration // before each of two answers
	asked secondlook.Request
	actor search.Actor
	left  chan struct{} // closed when the browser goes away
}

func (stub *stubSecondLook) Models(context.Context, string) ([]secondlook.Model, error) {
	return []secondlook.Model{{Key: "home", Name: "At home", Levels: []secondlook.Level{{Photos: 20, Seconds: 5}}}}, stub.err
}

func (stub *stubSecondLook) Look(ctx context.Context, actor search.Actor, request secondlook.Request, listener secondlook.Listener) (secondlook.Ended, error) {
	stub.asked, stub.actor = request, actor
	if stub.err != nil {
		return secondlook.Ended{}, stub.err
	}
	listener.Began(secondlook.Began{Model: "At home", Photos: 2})
	for _, photo := range []string{"a", "b"} {
		select {
		case <-time.After(stub.wait):
			listener.Answer(secondlook.Answer{Photo: photo, Version: "v" + photo, Likely: 0.25})
		case <-ctx.Done():
			close(stub.left)
			return secondlook.Ended{}, nil
		}
	}
	return secondlook.Ended{Looked: 2}, nil
}

func (stub *stubSecondLook) handler(t *testing.T) http.Handler {
	return New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Identity: authenticatedStub(identity.SystemRoleUser), Photos: &stubPhotoLists{}, SecondLook: stub,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
}

const (
	lookQuestion = `{"selection":{"all":[{"meaning":"a beach"}]},"model":"home","photos":20}`
	lookAnswer   = `{"model":"At home","photos":2}` + "\n" + `{"photo":"a","version":"va","likely":0.25}` + "\n" +
		`{"photo":"b","version":"vb","likely":0.25}` + "\n" + `{"looked":2,"left_out":0}` + "\n"
)

func TestASecondLook(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		method, body string
		err          error
		status       int
		want         string
	}{
		"which models there are": {http.MethodGet, "", nil, 200, `{"models":[{"key":"home","name":"At home","loading_seconds":0,"levels":[{"photos":20,"seconds":5}],"fits":0}]}`},
		"a look":                 {http.MethodPost, lookQuestion, nil, 200, lookAnswer},
		"no model":               {http.MethodPost, lookQuestion, secondlook.ErrNoModel, 503, `"message":"no model for a second look`},
		"an unknown field":       {http.MethodPost, `{"selection":{"all":[]},"words":"a beach"}`, nil, 400, "invalid_json"},
		"a wrong selection":      {http.MethodPost, `{"selection":{"some":[]}}`, nil, 400, "invalid_query"},
		"broken":                 {http.MethodPost, lookQuestion, errors.New("secret"), 500, `"code":`},
	} {
		stub := &stubSecondLook{err: test.err}
		handler := stub.handler(t)
		if test.method == http.MethodPost {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(test.method, "/api/v1/photos/looks", test.body, false))
			if response.Code != http.StatusForbidden || stub.actor.UserID != "" {
				t.Errorf("%s from another site: %d", name, response.Code)
			}
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(test.method, "/api/v1/photos/looks", test.body, true))
		if body := response.Body.String(); response.Code != test.status || !strings.Contains(body, test.want) || strings.Contains(body, "secret") {
			t.Errorf("%s: %d %s", name, response.Code, body)
		}
		if test.want == lookAnswer && (stub.asked.Model != "home" || stub.asked.Photos != 20 || stub.actor.SessionID == "" || response.Header().Get("Content-Type") != progressType) {
			t.Errorf("%s: asked %+v by %+v, %v", name, stub.asked, stub.actor, response.Header())
		}
	}
}

// Firefox may give up when nothing comes for 5 seconds, and a model needs a while to load.
func TestASecondLookIsNeverSilentForLong(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stub := &stubSecondLook{wait: 32 * time.Second}
		response := httptest.NewRecorder()
		stub.handler(t).ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/photos/looks", lookQuestion, true))
		body := response.Body.String()
		if strings.ReplaceAll(body, "{}\n", "") != lookAnswer || strings.Count(body, "{}\n") < 12 || strings.HasSuffix(body, "{}\n") {
			t.Errorf("the answer was %s", body)
		}
	})
}

func TestASecondLookMayTakeLongerThanOtherAnswers(t *testing.T) {
	t.Parallel()
	stub := &stubSecondLook{wait: 300 * time.Millisecond, left: make(chan struct{})}
	server := httptest.NewUnstartedServer(stub.handler(t))
	server.Config.ReadTimeout, server.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	server.Start()
	defer server.Close()
	ask := func(ctx context.Context) *http.Response {
		request := authenticatedRequest(http.MethodPost, server.URL+"/api/v1/photos/looks", lookQuestion, true).WithContext(ctx)
		request.RequestURI = ""
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	response := ask(t.Context())
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != lookAnswer {
		t.Fatalf("%v: %s", err, body)
	}

	// When the browser leaves, the model gets no more photos.
	stub.wait = time.Minute
	ctx, leave := context.WithCancel(t.Context())
	response = ask(ctx)
	leave()
	_ = response.Body.Close()
	select {
	case <-stub.left:
	case <-time.After(5 * time.Second):
		t.Error("the look goes on without the browser")
	}
}
