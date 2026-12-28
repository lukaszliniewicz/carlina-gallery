package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type stubPreviews struct {
	catalog.GalleryService
	calls    []string
	openErr  error
	assetIDs []string
	large    bool
	priority int16

	status previews.Status
	actor  settings.Actor
	err    error
}

func (stub *stubPreviews) OpenPreview(_ context.Context, userID, previewID string) (catalog.Delivery, error) {
	stub.calls = append(stub.calls, "open")
	if stub.openErr != nil {
		return catalog.Delivery{}, stub.openErr
	}
	return catalog.Delivery{
		Reader: io.NopCloser(strings.NewReader("a picture")), MediaType: "image/jpeg", SHA256: strings.Repeat("a", 64), Bytes: 9, Length: 9,
	}, nil
}

func (stub *stubPreviews) RequestPreviews(_ context.Context, _ string, assetIDs []string, large bool, priority int16) ([]catalog.PreviewedPhoto, error) {
	stub.calls = append(stub.calls, "request")
	stub.assetIDs, stub.large, stub.priority = assetIDs, large, priority
	return []catalog.PreviewedPhoto{
		{AssetID: assetIDs[0], RevisionID: authTestUUID(30), Previews: previews.Set{Medium: &previews.Preview{ID: authTestUUID(31), Width: 768, Height: 512}}},
		{AssetID: authTestUUID(32), RevisionID: authTestUUID(33), Previews: previews.Set{Failed: true}},
	}, nil
}

func (stub *stubPreviews) Status(context.Context) (previews.Status, error) {
	return stub.status, nil
}

func (stub *stubPreviews) SaveLargeInAdvance(_ context.Context, actor settings.Actor, wanted bool) error {
	stub.calls, stub.actor, stub.status.LargeInAdvance = append(stub.calls, "save"), actor, wanted
	return stub.err
}

func (stub *stubPreviews) MakeAllAgain(_ context.Context, actor settings.Actor) error {
	stub.calls, stub.actor = append(stub.calls, "remake"), actor
	return stub.err
}

func (stub *stubPreviews) RetryFailed(_ context.Context, actor settings.Actor) error {
	stub.calls, stub.actor = append(stub.calls, "retry"), actor
	return stub.err
}

func (stub *stubPreviews) TopUp(context.Context) (bool, error) {
	stub.calls = append(stub.calls, "top up")
	return false, nil
}

func previewHandler(role string, stub *stubPreviews, log io.Writer) http.Handler {
	return New(Dependencies{
		Identity: authenticatedStub(role), Gallery: stub, PreviewSettings: stub, Logger: slog.New(slog.NewTextHandler(log, nil)),
	})
}

func TestPreviewStaysInTheBrowserForOneSession(t *testing.T) {
	t.Parallel()
	stub := &stubPreviews{}
	handler := previewHandler(identity.SystemRoleUser, stub, io.Discard)
	path := "/api/v1/previews/" + authTestUUID(20)

	signedOut := httptest.NewRecorder()
	handler.ServeHTTP(signedOut, httptest.NewRequest(http.MethodGet, path, nil))
	if signedOut.Code != http.StatusUnauthorized || len(stub.calls) != 0 || signedOut.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("signed out: status=%d calls=%v headers=%v", signedOut.Code, stub.calls, signedOut.Header())
	}

	shown := httptest.NewRecorder()
	handler.ServeHTTP(shown, authenticatedRequest(http.MethodGet, path, "", false))
	etag := `"sha256-` + strings.Repeat("a", 64) + `"`
	if shown.Code != http.StatusOK || shown.Body.String() != "a picture" {
		t.Fatalf("status=%d body=%q", shown.Code, shown.Body)
	}
	for name, want := range map[string]string{
		"Cache-Control": "private, max-age=31536000, immutable", "Vary": "Cookie", "ETag": etag,
		"Content-Type": "image/jpeg", "Content-Length": "9", "X-Content-Type-Options": "nosniff",
		"Cross-Origin-Resource-Policy": "same-origin",
	} {
		if got := shown.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	again := authenticatedRequest(http.MethodGet, path, "", false)
	again.Header.Set("If-None-Match", etag)
	unchanged := httptest.NewRecorder()
	handler.ServeHTTP(unchanged, again)
	if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
		t.Fatalf("unchanged: status=%d body=%q", unchanged.Code, unchanged.Body)
	}

	signOut := httptest.NewRecorder()
	handler.ServeHTTP(signOut, authenticatedRequest(http.MethodPost, "/api/v1/auth/logout", "", true))
	if signOut.Code != http.StatusOK || signOut.Header().Get("Clear-Site-Data") != `"cache"` {
		t.Fatalf("signing out: status=%d headers=%v", signOut.Code, signOut.Header())
	}
}

func TestPreviewThatCannotBeShown(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		err    error
		status int
		code   string
		logged int
	}{
		"no access":    {catalog.ErrNotFound, http.StatusNotFound, "preview_not_found", 0},
		"missing file": {fmt.Errorf("open /private/one.jpg: %w", storage.ErrObjectNotFound), http.StatusNotFound, "preview_file_missing", 1},
		"other":        {errors.New("no store"), http.StatusInternalServerError, "gallery_delivery_failed", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var log bytes.Buffer
			response := httptest.NewRecorder()
			previewHandler(identity.SystemRoleUser, &stubPreviews{openErr: test.err}, &log).
				ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/previews/"+authTestUUID(20), "", false))
			if response.Code != test.status || !strings.Contains(response.Body.String(), `"`+test.code+`"`) ||
				response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "/private/") {
				t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body)
			}
			if got := strings.Count(log.String(), "level=WARN") + strings.Count(log.String(), "level=ERROR"); got != test.logged ||
				test.code == "preview_file_missing" && strings.Contains(log.String(), "/private/") {
				t.Fatalf("log = %s", log.String())
			}
		})
	}
}

func TestPagesAskForMissingPreviews(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/previews/requests"
	ids := func(count int) string {
		quoted := make([]string, count)
		for index := range quoted {
			quoted[index] = `"` + authTestUUID(20) + `"`
		}
		return `[` + strings.Join(quoted, ",") + `]`
	}
	stub := &stubPreviews{}
	handler := previewHandler(identity.SystemRoleUser, stub, io.Discard)
	for name, test := range map[string]struct {
		request *http.Request
		want    int
	}{
		"signed out":     {httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"asset_ids":`+ids(1)+`}`)), http.StatusUnauthorized},
		"no CSRF token":  {authenticatedRequest(http.MethodPost, path, `{"asset_ids":`+ids(1)+`}`, false), http.StatusForbidden},
		"no photos":      {authenticatedRequest(http.MethodPost, path, `{"asset_ids":[]}`, true), http.StatusBadRequest},
		"too many":       {authenticatedRequest(http.MethodPost, path, `{"asset_ids":`+ids(101)+`}`, true), http.StatusBadRequest},
		"not an ID":      {authenticatedRequest(http.MethodPost, path, `{"asset_ids":["one"]}`, true), http.StatusBadRequest},
		"unknown fields": {authenticatedRequest(http.MethodPost, path, `{"asset_ids":`+ids(1)+`,"priority":1000}`, true), http.StatusBadRequest},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, test.request)
		if response.Code != test.want || len(stub.calls) != 0 {
			t.Errorf("%s: status=%d want=%d calls=%v body=%s", name, response.Code, test.want, stub.calls, response.Body)
		}
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, path, `{"asset_ids":`+ids(100)+`}`, true))
	want := fmt.Sprintf(`{"photos":[{"asset_id":%q,"revision_id":%q,"previews":{"medium":{"id":%q,"width":768,"height":512}}},`+
		`{"asset_id":%q,"revision_id":%q,"previews":{"failed":true}}]}`,
		authTestUUID(20), authTestUUID(30), authTestUUID(31), authTestUUID(32), authTestUUID(33))
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want ||
		len(stub.assetIDs) != 100 || stub.large || stub.priority != previews.PriorityOpen {
		t.Fatalf("status=%d stub=%+v body=%s", response.Code, stub, response.Body)
	}
	handler.ServeHTTP(httptest.NewRecorder(), authenticatedRequest(http.MethodPost, path, `{"asset_ids":`+ids(1)+`,"large":true,"next":true}`, true))
	if !stub.large || stub.priority != previews.PriorityNext {
		t.Fatalf("neighbour: %+v", stub)
	}
}

func TestAnAdministratorChangesPreviews(t *testing.T) {
	t.Parallel()
	const path = "/api/v1/admin/settings/previews"
	for _, test := range []struct {
		method, path, body string
		calls              []string
		answer             string
	}{
		{http.MethodPut, path, `{"large_in_advance":true}`, []string{"save", "top up"}, `{"large_in_advance":true,"waiting":7,"failed":2,"photos":0}`},
		{http.MethodPost, path + "/retry", "", []string{"retry", "top up"}, `{"large_in_advance":false,"waiting":7,"failed":2,"photos":0}`},
		{http.MethodPost, path + "/remake", "", []string{"remake", "top up"}, `{"large_in_advance":false,"waiting":7,"failed":2,"photos":0}`},
	} {
		stub := &stubPreviews{status: previews.Status{Waiting: 7, Failed: 2}}
		administrator := previewHandler(identity.SystemRoleAdmin, stub, io.Discard)
		member := previewHandler(identity.SystemRoleUser, stub, io.Discard)
		for name, refused := range map[string]*httptest.ResponseRecorder{
			"member":        serve(member, authenticatedRequest(test.method, test.path, test.body, true)),
			"no CSRF token": serve(administrator, authenticatedRequest(test.method, test.path, test.body, false)),
		} {
			if refused.Code != http.StatusForbidden || len(stub.calls) != 0 {
				t.Errorf("%s %s by %s: status=%d calls=%v", test.method, test.path, name, refused.Code, stub.calls)
			}
		}
		response := serve(administrator, authenticatedRequest(test.method, test.path, test.body, true))
		if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != test.answer || !slices.Equal(stub.calls, test.calls) {
			t.Errorf("%s %s: status=%d calls=%v body=%s", test.method, test.path, response.Code, stub.calls, response.Body)
		}
		stub.err = errors.New("no database")
		stub.calls = nil
		if response := serve(administrator, authenticatedRequest(test.method, test.path, test.body, true)); response.Code != http.StatusServiceUnavailable || len(stub.calls) != 1 {
			t.Errorf("%s %s without a database: status=%d calls=%v", test.method, test.path, response.Code, stub.calls)
		}
	}

	stub := &stubPreviews{status: previews.Status{Waiting: 7}}
	administrator := previewHandler(identity.SystemRoleAdmin, stub, io.Discard)
	for _, body := range []string{`{}`, `{"large_in_advance":null}`, `{"large_in_advance":"yes"}`, `{"round":5}`} {
		if response := serve(administrator, authenticatedRequest(http.MethodPut, path, body, true)); response.Code != http.StatusBadRequest || len(stub.calls) != 0 {
			t.Errorf("%s: status=%d calls=%v", body, response.Code, stub.calls)
		}
	}
	if response := serve(administrator, authenticatedRequest(http.MethodGet, path, "", false)); response.Code != http.StatusOK ||
		strings.TrimSpace(response.Body.String()) != `{"large_in_advance":false,"waiting":7,"failed":0,"photos":0}` {
		t.Errorf("read: status=%d body=%s", response.Code, response.Body)
	}
	if response := serve(previewHandler(identity.SystemRoleUser, stub, io.Discard), authenticatedRequest(http.MethodGet, path, "", false)); response.Code != http.StatusForbidden {
		t.Errorf("read by a member: status=%d", response.Code)
	}
}

func serve(handler http.Handler, request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
