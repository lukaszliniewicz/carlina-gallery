package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestSettingAndClearingTheDiskCopyOfASource(t *testing.T) {
	t.Parallel()
	sourceID := authTestUUID(9)
	endpoint := "/api/v1/sources/" + sourceID + "/disk-copy"
	service := &stubSourceService{
		diskCopyLook: source.ChangeOverLook{LookedAt: 4, Same: 3, Missing: 1},
		diskCopyBinding: source.Binding{ID: sourceID, Kind: "nextcloud_dav",
			DiskCopy: &source.DiskCopy{RootLabel: "Photos", Path: "/Photos"}},
		clearDiskCopyBinding: source.Binding{ID: sourceID, Kind: "nextcloud_dav"},
	}
	handler := sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPut, endpoint,
		`{"root_id":"photos","path":"/","only_look":true}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.diskCopyCalls != 0 {
		t.Fatalf("without CSRF = %d, calls %d", withoutCSRF.Code, service.diskCopyCalls)
	}
	withoutClearCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutClearCSRF, authenticatedRequest(http.MethodDelete, endpoint, "", false))
	if withoutClearCSRF.Code != http.StatusForbidden || service.clearDiskCopyCalls != 0 {
		t.Fatalf("delete without CSRF = %d, calls %d", withoutClearCSRF.Code, service.clearDiskCopyCalls)
	}
	for _, body := range []string{`{}`, `{"root_id":"photos"}`, `{"path":"/"}`} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, endpoint, body, true))
		if response.Code != http.StatusBadRequest || service.diskCopyCalls != 0 ||
			!strings.Contains(response.Body.String(), "invalid_source_input") {
			t.Errorf("body %s = %d %s", body, response.Code, response.Body.String())
		}
	}
	look := httptest.NewRecorder()
	handler.ServeHTTP(look, authenticatedRequest(http.MethodPut, endpoint,
		`{"root_id":"photos","path":"/","only_look":true}`, true))
	if look.Code != http.StatusOK || service.diskCopyCalls != 1 || service.diskCopyBindingID != sourceID ||
		!service.diskCopyInput.OnlyLook || service.diskCopyInput.RootID != "photos" || service.diskCopyInput.Path != "/" {
		t.Fatalf("only_look = %d %s, id %s input %+v calls %d", look.Code, look.Body.String(),
			service.diskCopyBindingID, service.diskCopyInput, service.diskCopyCalls)
	}
	var looked map[string]any
	if err := json.Unmarshal(look.Body.Bytes(), &looked); err != nil {
		t.Fatal(err)
	}
	if len(looked) != 4 || looked["looked_at"] != float64(4) || looked["same"] != float64(3) ||
		looked["missing"] != float64(1) || looked["different"] != float64(0) {
		t.Fatalf("only_look answer = %s", look.Body.String())
	}
	saved := httptest.NewRecorder()
	handler.ServeHTTP(saved, authenticatedRequest(http.MethodPut, endpoint, `{"root_id":"photos","path":"/"}`, true))
	if saved.Code != http.StatusOK || service.diskCopyCalls != 2 || service.diskCopyInput.OnlyLook ||
		!strings.Contains(saved.Body.String(), `"id":"`+sourceID+`"`) ||
		!strings.Contains(saved.Body.String(), `"disk_copy":{"root_label":"Photos","path":"/Photos"}`) {
		t.Fatalf("save = %d %s, input %+v", saved.Code, saved.Body.String(), service.diskCopyInput)
	}
	deleted := httptest.NewRecorder()
	handler.ServeHTTP(deleted, authenticatedRequest(http.MethodDelete, endpoint, "", true))
	if deleted.Code != http.StatusOK || service.clearDiskCopyCalls != 1 || service.clearDiskCopyBindingID != sourceID ||
		!strings.Contains(deleted.Body.String(), `"id":"`+sourceID+`"`) {
		t.Fatalf("clear = %d %s, calls %d", deleted.Code, deleted.Body.String(), service.clearDiskCopyCalls)
	}
	if strings.Contains(deleted.Body.String(), `"disk_copy"`) {
		t.Fatalf("cleared source still has a disk copy: %s", deleted.Body.String())
	}
}

func TestDiskCopyErrorsAreClear(t *testing.T) {
	t.Parallel()
	sourceID := authTestUUID(9)
	endpoint := "/api/v1/sources/" + sourceID + "/disk-copy"
	for name, test := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"not the same":       {source.ErrNotTheSame, http.StatusConflict, "not_the_same"},
		"nothing to compare": {source.ErrNothingToCompare, http.StatusConflict, "nothing_to_compare"},
		"forbidden":          {source.ErrForbidden, http.StatusForbidden, "source_forbidden"},
		"not found":          {source.ErrNotFound, http.StatusNotFound, "source_not_found"},
		"conflict":           {source.ErrConflict, http.StatusConflict, "source_conflict"},
		"invalid input":      {source.ErrInvalidInput, http.StatusBadRequest, "invalid_source_input"},
	} {
		t.Run(name, func(t *testing.T) {
			service := &stubSourceService{diskCopyErr: test.err}
			response := httptest.NewRecorder()
			sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response,
				authenticatedRequest(http.MethodPut, endpoint, `{"root_id":"photos","path":"/"}`, true))
			if response.Code != test.status || !strings.Contains(response.Body.String(), `"`+test.code+`"`) {
				t.Fatalf("%s = %d %s", name, response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), "private") {
				t.Fatalf("%s exposed detail: %s", name, response.Body.String())
			}
		})
	}
	service := &stubSourceService{clearDiskCopyErr: source.ErrForbidden}
	response := httptest.NewRecorder()
	sourceTestHandler(authenticatedStub(identity.SystemRoleAdmin), service).ServeHTTP(response,
		authenticatedRequest(http.MethodDelete, endpoint, "", true))
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"source_forbidden"`) {
		t.Fatalf("clear = %d %s", response.Code, response.Body.String())
	}
}

func TestDiskCopyIsClosedToPrograms(t *testing.T) {
	t.Parallel()
	service := &stubSourceService{}
	handler := New(Dependencies{
		Identity: programStub(identity.SystemRoleAdmin, identity.Scopes...),
		Sources:  service,
		Logger:   slog.New(slog.DiscardHandler),
	})
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, programRequest(method,
			"/api/v1/sources/"+authTestUUID(9)+"/disk-copy", `{"root_id":"photos","path":"/"}`))
		if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "not_for_programs") ||
			service.diskCopyCalls != 0 || service.clearDiskCopyCalls != 0 {
			t.Fatalf("program %s disk-copy = %d %s, calls %d/%d", method, response.Code, response.Body.String(),
				service.diskCopyCalls, service.clearDiskCopyCalls)
		}
	}
}
