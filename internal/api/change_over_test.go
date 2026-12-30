package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestChangingASourceOverFromNextcloud(t *testing.T) {
	t.Parallel()
	sourceID := authTestUUID(9)
	endpoint := "/api/v1/sources/" + sourceID + "/change-over"
	service := &stubSourceService{
		changeOverLook:    source.ChangeOverLook{LookedAt: 4, Same: 3, Missing: 1},
		changeOverBinding: source.Binding{ID: sourceID, Kind: "local_readonly", RootReference: "photos", RootPath: "/"},
	}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)

	look := httptest.NewRecorder()
	handler.ServeHTTP(look, authenticatedRequest(http.MethodPost, endpoint, `{"root_id":"photos","path":"/","only_look":true}`, true))
	if look.Code != http.StatusOK {
		t.Fatalf("only_look status=%d body=%s", look.Code, look.Body.String())
	}
	var looked map[string]any
	if err := json.Unmarshal(look.Body.Bytes(), &looked); err != nil {
		t.Fatal(err)
	}
	if len(looked) != 4 || looked["looked_at"] != float64(4) || looked["same"] != float64(3) ||
		looked["missing"] != float64(1) || looked["different"] != float64(0) {
		t.Fatalf("only_look answer = %s", look.Body.String())
	}
	if service.changeOverCalls != 1 || service.changeOverBindingID != sourceID ||
		!service.changeOverInput.OnlyLook || service.changeOverInput.RootID != "photos" || service.changeOverInput.Path != "/" {
		t.Fatalf("only_look call = id %s input %+v calls %d", service.changeOverBindingID, service.changeOverInput, service.changeOverCalls)
	}

	changed := httptest.NewRecorder()
	handler.ServeHTTP(changed, authenticatedRequest(http.MethodPost, endpoint, `{"root_id":"photos","path":"/"}`, true))
	if changed.Code != http.StatusOK || !strings.Contains(changed.Body.String(), `"id":"`+sourceID+`"`) ||
		!strings.Contains(changed.Body.String(), `"kind":"local_readonly"`) || service.changeOverInput.OnlyLook {
		t.Fatalf("change-over status=%d body=%s input=%+v", changed.Code, changed.Body.String(), service.changeOverInput)
	}

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPost, endpoint, `{"root_id":"photos","path":"/"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.changeOverCalls != 2 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, service.changeOverCalls)
	}
	invalid := httptest.NewRecorder()
	handler.ServeHTTP(invalid, authenticatedRequest(http.MethodPost, endpoint, `{"root_id":"photos"}`, true))
	if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "invalid_source_input") {
		t.Fatalf("invalid body status=%d body=%s", invalid.Code, invalid.Body.String())
	}
}

// A folder with very many files takes longer than other answers may.
func TestChangingASourceOverTakesItsTime(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{changeOverBinding: source.Binding{ID: authTestUUID(9), Kind: "local_readonly"}}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	ask := func() *http.Request {
		return authenticatedRequest(http.MethodPost, "/api/v1/sources/"+authTestUUID(9)+"/change-over", `{"root_id":"photos","path":"/"}`, true)
	}

	service.changeOverRuns = func(context.Context) { time.Sleep(300 * time.Millisecond) }
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	defer server.Close()
	request := ask()
	address, err := request.URL.Parse(server.URL + request.URL.Path)
	if err != nil {
		t.Fatal(err)
	}
	request.URL, request.RequestURI = address, ""
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	defer response.Body.Close() //nolint:errcheck
	if text, err := io.ReadAll(response.Body); err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(text), "local_readonly") {
		t.Errorf("%d %s, %v", response.StatusCode, text, err)
	}

	service.changeOverRuns = func(ctx context.Context) {
		if ctx.Err() != nil {
			t.Error("the change ends with the page")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	handler.ServeHTTP(httptest.NewRecorder(), ask().WithContext(ctx))
	if service.changeOverCalls != 2 {
		t.Errorf("%d calls, want 2", service.changeOverCalls)
	}
}

func TestChangeOverErrorsAreClear(t *testing.T) {
	t.Parallel()
	sourceID := authTestUUID(9)
	endpoint := "/api/v1/sources/" + sourceID + "/change-over"
	for name, test := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"still busy":         {source.ErrStillBusy, http.StatusConflict, "still_busy"},
		"trash not empty":    {source.ErrTrashNotEmpty, http.StatusConflict, "trash_not_empty"},
		"not the same":       {source.ErrNotTheSame, http.StatusConflict, "not_the_same"},
		"nothing to compare": {source.ErrNothingToCompare, http.StatusConflict, "nothing_to_compare"},
		"forbidden":          {source.ErrForbidden, http.StatusForbidden, "source_forbidden"},
		"not found":          {source.ErrNotFound, http.StatusNotFound, "source_not_found"},
		"invalid input":      {source.ErrInvalidInput, http.StatusBadRequest, "invalid_source_input"},
	} {
		t.Run(name, func(t *testing.T) {
			service := &stubSourceService{changeOverErr: test.err}
			response := httptest.NewRecorder()
			sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response,
				authenticatedRequest(http.MethodPost, endpoint, `{"root_id":"photos","path":"/"}`, true))
			if response.Code != test.status || !strings.Contains(response.Body.String(), `"`+test.code+`"`) {
				t.Fatalf("%s = %d %s", name, response.Code, response.Body.String())
			}
		})
	}
	t.Run("unusable names", func(t *testing.T) {
		service := &stubSourceService{changeOverErr: &source.UnusableNamesError{Files: 7}}
		response := httptest.NewRecorder()
		sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response,
			authenticatedRequest(http.MethodPost, endpoint, `{"root_id":"photos","path":"/"}`, true))
		var answer struct {
			Files int `json:"files"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusConflict || answer.Files != 7 || answer.Error.Code != "unusable_names" {
			t.Fatalf("unusable names = %d %s", response.Code, response.Body.String())
		}
	})
}

func TestChangeOverIsClosedToPrograms(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{}
	handler := New(Dependencies{
		Identity: programStub(identity.SystemRoleAdmin, identity.Scopes...),
		Sources:  service,
		Logger:   slog.New(slog.DiscardHandler),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, programRequest(http.MethodPost,
		"/api/v1/sources/"+authTestUUID(9)+"/change-over", `{"root_id":"photos","path":"/"}`))
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "not_for_programs") || service.changeOverCalls != 0 {
		t.Fatalf("program change-over = %d %s", response.Code, response.Body.String())
	}
}
