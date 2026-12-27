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

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photosurfacepreferences"
)

func TestPhotoSurfacePreferenceRoutesUseCurrentSessionAndStrictSnapshot(t *testing.T) {
	identityService := authenticatedStub(identity.SystemRoleUser)
	service := &photoSurfacePreferenceStub{status: photosurfacepreferences.Preferences{
		Generation: 4, Layout: photosurfacepreferences.LayoutGrid,
		ThumbnailSize: photosurfacepreferences.ThumbnailSpacious, ShowDetails: false,
	}}
	handler := New(Dependencies{
		Config: config.Config{}, Identity: identityService, PhotoSurfacePreferences: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/preferences/photo-surface"

	read := httptest.NewRecorder()
	handler.ServeHTTP(read, authenticatedRequest(http.MethodGet, path, "", false))
	if read.Code != http.StatusOK || service.statusCalls != 1 || read.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(read.Body.String(), `"generation":4`) || !strings.Contains(read.Body.String(), `"thumbnail_size":"spacious"`) {
		t.Fatalf("read status=%d calls=%d cache=%q body=%s", read.Code, service.statusCalls, read.Header().Get("Cache-Control"), read.Body.String())
	}
	if service.statusActor.UserID != identityService.session.User.ID || service.statusActor.SessionID != identityService.session.ID || service.statusActor.CSRFHash != identityService.session.CSRFHash {
		t.Fatalf("status actor=%+v", service.statusActor)
	}

	write := authenticatedRequest(http.MethodPut, path,
		`{"expected_generation":4,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true}`, true)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, write)
	if response.Code != http.StatusOK || service.replaceCalls != 1 || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("write status=%d calls=%d cache=%q body=%s", response.Code, service.replaceCalls, response.Header().Get("Cache-Control"), response.Body.String())
	}
	if service.replaceActor.UserID != identityService.session.User.ID || service.replaceActor.SessionID != identityService.session.ID || service.replaceActor.CSRFHash != identityService.session.CSRFHash ||
		service.input.ExpectedGeneration != 4 || service.input.Layout != photosurfacepreferences.LayoutMosaic ||
		service.input.ThumbnailSize != photosurfacepreferences.ThumbnailComfortable || !service.input.ShowDetails {
		t.Fatalf("replace actor=%+v input=%+v", service.replaceActor, service.input)
	}
	if strings.Contains(response.Body.String(), identityService.session.User.ID) || strings.Contains(response.Body.String(), identityService.session.ID) {
		t.Fatalf("response leaked identity: %s", response.Body.String())
	}
}

func TestPhotoSurfacePreferenceRoutesRejectMalformedBodiesBeforeService(t *testing.T) {
	service := &photoSurfacePreferenceStub{}
	handler := New(Dependencies{
		Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), PhotoSurfacePreferences: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/preferences/photo-surface"
	valid := `{"expected_generation":0,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true}`
	for _, test := range []struct {
		name  string
		body  string
		setup func(*http.Request)
	}{
		{name: "missing field", body: `{"expected_generation":0,"layout":"mosaic","show_details":true}`},
		{name: "unknown field", body: valid[:len(valid)-1] + `,"extra":true}`},
		{name: "duplicate field", body: `{"expected_generation":0,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true,"show_details":false}`},
		{name: "trailing", body: valid + " {}"},
		{name: "wrong generation type", body: strings.Replace(valid, `0`, `0.0`, 1)},
		{name: "negative generation", body: strings.Replace(valid, `0`, `-1`, 1)},
		{name: "invalid layout", body: strings.Replace(valid, `mosaic`, `Mosaic`, 1)},
		{name: "invalid thumbnail size", body: strings.Replace(valid, `comfortable`, `tiny`, 1)},
		{name: "invalid boolean", body: strings.Replace(valid, `true`, `1`, 1)},
		{name: "query", body: valid, setup: func(request *http.Request) { request.URL.RawQuery = "unexpected=1" }},
		{name: "wrong content type", body: valid, setup: func(request *http.Request) { request.Header.Set("Content-Type", "text/plain") }},
		{name: "oversized", body: `{"expected_generation":0,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true,"padding":"` + strings.Repeat("x", 1200) + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodPut, path, test.body, true)
			if test.setup != nil {
				test.setup(request)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			want := http.StatusBadRequest
			if response.Code != want || service.replaceCalls != 0 || response.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(response.Body.String(), `"code":"invalid_photo_surface_preferences_input"`) {
				t.Fatalf("status=%d want=%d calls=%d headers=%v body=%s", response.Code, want, service.replaceCalls, response.Header(), response.Body.String())
			}
		})
	}
}

func TestPhotoSurfacePreferenceGETRejectsQueryBodyAndChunkedRequestsBeforeService(t *testing.T) {
	service := &photoSurfacePreferenceStub{}
	handler := New(Dependencies{
		Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), PhotoSurfacePreferences: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/preferences/photo-surface"
	for _, test := range []struct {
		name  string
		setup func(*http.Request)
	}{
		{name: "query", setup: func(request *http.Request) { request.URL.RawQuery = "unexpected=1" }},
		{name: "body", setup: func(request *http.Request) {
			request.Body = io.NopCloser(strings.NewReader("{}"))
			request.ContentLength = 2
		}},
		{name: "chunked", setup: func(request *http.Request) {
			request.Body = io.NopCloser(strings.NewReader("{}"))
			request.ContentLength = -1
			request.TransferEncoding = []string{"chunked"}
		}},
		{name: "unknown length", setup: func(request *http.Request) {
			request.Body = io.NopCloser(strings.NewReader("{}"))
			request.ContentLength = -1
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := authenticatedRequest(http.MethodGet, path, "", false)
			test.setup(request)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || service.statusCalls != 0 || response.Header().Get("Cache-Control") != "no-store" ||
				!strings.Contains(response.Body.String(), `"code":"invalid_photo_surface_preferences_input"`) {
				t.Fatalf("status=%d calls=%d headers=%v body=%s", response.Code, service.statusCalls, response.Header(), response.Body.String())
			}
		})
	}
}

func TestPhotoSurfacePreferenceRoutesEnforceSessionAndCSRF(t *testing.T) {
	service := &photoSurfacePreferenceStub{}
	identityService := authenticatedStub(identity.SystemRoleUser)
	handler := New(Dependencies{
		Config: config.Config{}, Identity: identityService, PhotoSurfacePreferences: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	path := "/api/v1/preferences/photo-surface"
	for _, test := range []struct {
		name    string
		request *http.Request
		want    int
	}{
		{name: "get unauthenticated", request: httptest.NewRequest(http.MethodGet, path, nil), want: http.StatusUnauthorized},
		{name: "put no csrf", request: authenticatedRequest(http.MethodPut, path, `{"expected_generation":0,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true}`, false), want: http.StatusForbidden},
		{name: "put cross origin", request: func() *http.Request {
			request := authenticatedRequest(http.MethodPut, path, `{"expected_generation":0,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true}`, true)
			request.Header.Set("Origin", "https://attacker.example.test")
			return request
		}(), want: http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request)
			if response.Code != test.want || service.statusCalls != 0 || service.replaceCalls != 0 || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d reads=%d writes=%d headers=%v body=%s", response.Code, test.want, service.statusCalls, service.replaceCalls, response.Header(), response.Body.String())
			}
		})
	}
}

func TestPhotoSurfacePreferenceRouteMapsServiceErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "unauthenticated", err: photosurfacepreferences.ErrUnauthenticated, want: http.StatusUnauthorized, code: "authentication_required"},
		{name: "generation", err: photosurfacepreferences.ErrGeneration, want: http.StatusConflict, code: "photo_surface_preferences_conflict"},
		{name: "invalid", err: photosurfacepreferences.ErrInvalidInput, want: http.StatusBadRequest, code: "invalid_photo_surface_preferences_input"},
		{name: "failure", err: errors.New("db failed"), want: http.StatusInternalServerError, code: "photo_surface_preferences_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &photoSurfacePreferenceStub{replaceErr: test.err}
			handler := New(Dependencies{Config: config.Config{}, Identity: authenticatedStub(identity.SystemRoleUser), PhotoSurfacePreferences: service, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPut, "/api/v1/preferences/photo-surface", `{"expected_generation":0,"layout":"mosaic","thumbnail_size":"comfortable","show_details":true}`, true))
			if response.Code != test.want || !strings.Contains(response.Body.String(), `"code":"`+test.code+`"`) {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
}

type photoSurfacePreferenceStub struct {
	status       photosurfacepreferences.Preferences
	statusErr    error
	replaceErr   error
	statusCalls  int
	replaceCalls int
	statusActor  photosurfacepreferences.Actor
	replaceActor photosurfacepreferences.Actor
	input        photosurfacepreferences.Input
}

func (stub *photoSurfacePreferenceStub) PreferenceStatus(_ context.Context, actor photosurfacepreferences.Actor) (photosurfacepreferences.Preferences, error) {
	stub.statusCalls++
	stub.statusActor = actor
	return stub.status, stub.statusErr
}

func (stub *photoSurfacePreferenceStub) ReplacePreference(_ context.Context, actor photosurfacepreferences.Actor, input photosurfacepreferences.Input) (photosurfacepreferences.Preferences, error) {
	stub.replaceCalls++
	stub.replaceActor, stub.input = actor, input
	return inputSnapshotForTest(input), stub.replaceErr
}

func inputSnapshotForTest(input photosurfacepreferences.Input) photosurfacepreferences.Preferences {
	return photosurfacepreferences.Preferences{Generation: input.ExpectedGeneration + 1, Layout: input.Layout, ThumbnailSize: input.ThumbnailSize, ShowDetails: input.ShowDetails}
}
