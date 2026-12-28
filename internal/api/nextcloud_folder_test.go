package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type folderSourceService struct {
	*stubSourceService
	setResult  source.Binding
	setErr     error
	clearErr   error
	setCalls   int
	clearCalls int
	setArgs    [4]string
	clearArgs  string
}

func (service *folderSourceService) SetNextcloudFolder(_ context.Context, _ identity.Session, bindingID, connectorAccountID, path, requestID string) (source.Binding, error) {
	service.setCalls++
	service.setArgs = [4]string{bindingID, connectorAccountID, path, requestID}
	return service.setResult, service.setErr
}

func (service *folderSourceService) ClearNextcloudFolder(_ context.Context, _ identity.Session, bindingID, requestID string) error {
	service.clearCalls++
	service.clearArgs = bindingID
	return service.clearErr
}

func folderHandler(identityService identity.Service, sources source.Service, hook ChangeHook) http.Handler {
	return New(Dependencies{
		Config: config.Config{Environment: "test"}, Identity: identityService, Sources: sources, ChangeHook: hook,
		Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return authTestNow },
	})
}

func TestChoosingAndClearingTheNextcloudFolderOfASource(t *testing.T) {
	t.Parallel()
	const sourceID, connectorID = "00000000-0000-4000-8000-000000000901", "00000000-0000-4000-8000-000000000902"
	endpoint := "/api/v1/sources/" + sourceID + "/nextcloud-folder"
	service := &folderSourceService{stubSourceService: &stubSourceService{},
		setResult: source.Binding{ID: sourceID, MayChange: true, NextcloudFolder: &source.NextcloudFolder{
			ConnectorAccountID: connectorID, Account: "Ada", Path: "/Photos",
		}}}
	handler := folderHandler(authenticatedStub(identity.SystemRoleAdmin), service, nil)

	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, authenticatedRequest(http.MethodPut, endpoint, `{"connector_account_id":"`+connectorID+`","path":"/Photos"}`, false))
	if withoutCSRF.Code != http.StatusForbidden || service.setCalls != 0 {
		t.Fatalf("without CSRF = %d, calls %d", withoutCSRF.Code, service.setCalls)
	}
	for _, body := range []string{`{}`, `{"path":"/Photos"}`, `{"connector_account_id":"` + connectorID + `"}`, `{"connector_account_id":"` + connectorID + `","path":null}`} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, endpoint, body, true))
		if response.Code != http.StatusBadRequest || service.setCalls != 0 || !strings.Contains(response.Body.String(), "invalid_source_input") {
			t.Errorf("body %s = %d %s", body, response.Code, response.Body.String())
		}
	}
	saved := httptest.NewRecorder()
	handler.ServeHTTP(saved, authenticatedRequest(http.MethodPut, endpoint,
		`{"connector_account_id":"`+connectorID+`","path":"/Photos"}`, true))
	if saved.Code != http.StatusOK || service.setCalls != 1 || service.setArgs[0] != sourceID ||
		service.setArgs[1] != connectorID || service.setArgs[2] != "/Photos" ||
		!strings.Contains(saved.Body.String(), `"nextcloud_folder":{"connector_account_id":"`+connectorID+`","account":"Ada","path":"/Photos"}`) {
		t.Fatalf("save = %d %s, args %+v", saved.Code, saved.Body.String(), service.setArgs)
	}
	deleted := httptest.NewRecorder()
	handler.ServeHTTP(deleted, authenticatedRequest(http.MethodDelete, endpoint, "", true))
	if deleted.Code != http.StatusNoContent || service.clearCalls != 1 || deleted.Body.Len() != 0 {
		t.Fatalf("clear = %d %s, calls %d", deleted.Code, deleted.Body.String(), service.clearCalls)
	}
}

func TestChoosingANextcloudFolderGivesTheReasonsAsCodes(t *testing.T) {
	t.Parallel()
	const endpoint = "/api/v1/sources/00000000-0000-4000-8000-000000000901/nextcloud-folder"
	const body = `{"connector_account_id":"00000000-0000-4000-8000-000000000902","path":"/Photos"}`
	for _, reason := range []string{
		source.NextcloudFolderNotTheSame, source.NextcloudFolderNothingToCompare, source.NextcloudFolderMayNotChange,
		announce.PasswordRefused, announce.SwitchedOff, announce.FolderMissing, announce.NotPermitted, announce.Unreachable,
	} {
		service := &folderSourceService{stubSourceService: &stubSourceService{},
			setErr: &announce.Problem{Reason: reason, Cause: errors.New("private /srv/photos https://cloud.example.test/Secret")}}
		response := httptest.NewRecorder()
		folderHandler(authenticatedStub(identity.SystemRoleAdmin), service, nil).ServeHTTP(response,
			authenticatedRequest(http.MethodPut, endpoint, body, true))
		if response.Code < 400 || response.Code >= 500 || !strings.Contains(response.Body.String(), `"code":"`+reason+`"`) ||
			strings.Contains(response.Body.String(), "private") || strings.Contains(response.Body.String(), "Secret") ||
			strings.Contains(response.Body.String(), "cloud.example.test") {
			t.Errorf("%s = %d %s", reason, response.Code, response.Body.String())
		}
	}
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{source.ErrForbidden, http.StatusForbidden, "source_forbidden"},
		{source.ErrNotFound, http.StatusNotFound, "source_not_found"},
		{source.ErrInvalidInput, http.StatusBadRequest, "invalid_source_input"},
	} {
		service := &folderSourceService{stubSourceService: &stubSourceService{}, setErr: test.err}
		response := httptest.NewRecorder()
		folderHandler(authenticatedStub(identity.SystemRoleAdmin), service, nil).ServeHTTP(response,
			authenticatedRequest(http.MethodPut, endpoint, body, true))
		if response.Code != test.status || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) {
			t.Errorf("%v = %d %s", test.err, response.Code, response.Body.String())
		}
	}
	service := &folderSourceService{stubSourceService: &stubSourceService{}, clearErr: &announce.Problem{Reason: announce.PasswordRefused}}
	response := httptest.NewRecorder()
	folderHandler(authenticatedStub(identity.SystemRoleAdmin), service, nil).ServeHTTP(response,
		authenticatedRequest(http.MethodDelete, endpoint, "", true))
	if response.Code < 400 || response.Code >= 500 || !strings.Contains(response.Body.String(), `"code":"password_refused"`) {
		t.Errorf("clear = %d %s", response.Code, response.Body.String())
	}
}
