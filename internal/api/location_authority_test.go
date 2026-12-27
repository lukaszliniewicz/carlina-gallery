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

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/locationauthority"
)

func TestLocationAuthorityRoutesRequireExactCommands(t *testing.T) {
	service := &stubLocationAuthority{status: locationauthority.Status{AssetID: authTestUUID(10), RevisionID: authTestUUID(11), History: []locationauthority.AuthorityRevision{}}}
	handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), LocationAuthority: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	path := "/api/v1/gallery/assets/" + authTestUUID(10) + "/location"
	get := httptest.NewRecorder()
	handler.ServeHTTP(get, authenticatedRequest(http.MethodGet, path, "", false))
	if get.Code != http.StatusOK || get.Header().Get("Cache-Control") != "private, no-store" || service.statusCalls != 1 {
		t.Fatalf("get=%d headers=%v calls=%d", get.Code, get.Header(), service.statusCalls)
	}
	for index, body := range []string{
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"set","latitude":50.1,"longitude":19.5,"release_policy":"exact"}`,
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":1,"operation":"source","release_policy":"hidden"}`,
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":2,"operation":"restore","restore_authority_revision_id":"` + authTestUUID(12) + `"}`,
	} {
		request := authenticatedRequest(http.MethodPut, path, body, true)
		request.Header.Set("Idempotency-Key", fmt.Sprintf("location-key-%d", index))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("body=%s status=%d response=%s", body, response.Code, response.Body.String())
		}
		if response.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("body=%s cache-control=%q", body, response.Header().Get("Cache-Control"))
		}
	}
	if service.applyCalls != 3 || service.inputs[0].Operation != locationauthority.OperationSet || service.inputs[0].Latitude == nil || service.inputs[1].ReleasePolicy != locationauthority.ReleaseHidden || service.inputs[2].RestoreAuthorityRevisionID != authTestUUID(12) {
		t.Fatalf("inputs=%+v", service.inputs)
	}
	for _, body := range []string{
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"set","latitude":50.1,"longitude":19.5,"release_policy":"exact","extra":true}`,
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"set","latitude":50.1,"longitude":19.5,"release_policy":"exact","latitude":50.2}`,
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"source","release_policy":"exact","latitude":50.1}`,
		`{"expected_revision_id":"` + authTestUUID(11) + `","expected_generation":0,"operation":"set","latitude":90.1,"longitude":19.5,"release_policy":"exact"}`,
	} {
		request := authenticatedRequest(http.MethodPut, path, body, true)
		request.Header.Set("Idempotency-Key", "location-invalid")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":"invalid_location_authority_input"`) {
			t.Fatalf("body=%s status=%d response=%s", body, response.Code, response.Body.String())
		}
	}
}

func TestLocationAuthorityRoutesMapClosedErrors(t *testing.T) {
	path := "/api/v1/gallery/assets/" + authTestUUID(10) + "/location"
	for _, test := range []struct {
		err    error
		code   string
		status int
	}{
		{locationauthority.ErrAccessDenied, "location_authority_forbidden", http.StatusForbidden}, {locationauthority.ErrNotFound, "location_authority_not_found", http.StatusNotFound}, {locationauthority.ErrGeneration, "location_authority_conflict", http.StatusConflict}, {errors.New("/private/path"), "location_authority_failed", http.StatusInternalServerError},
	} {
		service := &stubLocationAuthority{err: test.err}
		handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), LocationAuthority: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		request := authenticatedRequest(http.MethodPut, path, `{"expected_revision_id":"`+authTestUUID(11)+`","expected_generation":0,"operation":"source","release_policy":"exact"}`, true)
		request.Header.Set("Idempotency-Key", "location-error")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status || response.Header().Get("Cache-Control") != "private, no-store" || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) || strings.Contains(response.Body.String(), "/private/path") {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
}

type stubLocationAuthority struct {
	status                  locationauthority.Status
	err                     error
	statusCalls, applyCalls int
	inputs                  []locationauthority.Input
}

func (s *stubLocationAuthority) Status(context.Context, locationauthority.Actor, string) (locationauthority.Status, error) {
	s.statusCalls++
	return s.status, s.err
}
func (s *stubLocationAuthority) Apply(_ context.Context, _ locationauthority.Actor, input locationauthority.Input) (locationauthority.Status, error) {
	s.applyCalls++
	s.inputs = append(s.inputs, input)
	return s.status, s.err
}
