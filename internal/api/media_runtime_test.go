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
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
)

func TestMediaRuntimeStatusRouteProjectsActiveSafeStatus(t *testing.T) {
	t.Parallel()

	service := &stubMediaRuntimeStatusService{status: mediaruntime.Status{
		State:                "active",
		ActivationGeneration: 7,
		ValidationContract:   mediaruntime.ValidationContract,
		Limits: &mediaruntime.Limits{
			MaximumInspectionSourceBytes: 2 << 30,
			MaximumSourcePixels:          250_000_000,
			MaximumSourceDimension:       65_535,
			MaximumDerivativeBytes:       512 << 20,
			MaximumDecodeBytes:           4 << 30,
			MaximumActiveMediaJobs:       2,
			MaximumNativeThreadsPerJob:   1,
		},
		Capabilities: &mediaruntime.CapabilityFacts{
			ReleaseSuiteSuccess: true,
			JPEGQualified:       true,
			WebPQualified:       true,
			AVIFQualified:       true,
			JPEGXLQualified:     true,
			ICCQualified:        true,
			RAWQualified:        true,
		},
		RestartRequired: true,
	}}
	handler := mediaRuntimeTestHandler(authenticatedStub(identity.SystemRoleAdmin), service)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/media-runtime", "", false))

	want := "{\"state\":\"active\",\"activation_generation\":7,\"validation_contract\":\"media-doctor-release-v3\",\"limits\":{\"maximum_inspection_source_bytes\":2147483648,\"maximum_source_pixels\":250000000,\"maximum_source_dimension\":65535,\"maximum_derivative_bytes\":536870912,\"maximum_decode_bytes\":4294967296,\"maximum_active_media_jobs\":2,\"maximum_native_threads_per_job\":1},\"capabilities\":{\"release_suite_success\":true,\"jpeg_qualified\":true,\"webp_qualified\":true,\"avif_qualified\":true,\"jpeg_xl_qualified\":true,\"icc_qualified\":true,\"raw_qualified\":true},\"restart_required\":true}\n"
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Body.String() != want {
		t.Fatalf("status=%d cache=%q body=%q", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func TestMediaRuntimeStatusRouteProjectsInactiveWithoutPrivateFacts(t *testing.T) {
	t.Parallel()

	handler := mediaRuntimeTestHandler(authenticatedStub(identity.SystemRoleAdmin), &stubMediaRuntimeStatusService{
		status: mediaruntime.Status{State: "inactive", RestartRequired: true},
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/media-runtime", "", false))

	want := "{\"state\":\"inactive\",\"restart_required\":true}\n"
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Body.String() != want {
		t.Fatalf("status=%d cache=%q body=%q", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
}

func TestMediaRuntimeStatusRouteRequiresAdministratorAndNoStore(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/settings/media-runtime"
	for _, test := range []struct {
		name     string
		identity *stubIdentityService
		request  *http.Request
		want     int
	}{
		{name: "unauthenticated", identity: &stubIdentityService{resolveErr: identity.ErrUnauthenticated}, request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusUnauthorized},
		{name: "ordinary user", identity: authenticatedStub(identity.SystemRoleUser), request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusForbidden},
		{name: "unknown method", identity: authenticatedStub(identity.SystemRoleAdmin), request: authenticatedRequest(http.MethodPost, path, "", false), want: http.StatusMethodNotAllowed},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			mediaRuntimeTestHandler(test.identity, &stubMediaRuntimeStatusService{}).ServeHTTP(response, test.request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func TestMediaRuntimeStatusRouteRedactsServiceFailures(t *testing.T) {
	t.Parallel()
	secret := "/var/private/media-stack/profile-secret"
	for _, test := range []struct {
		name string
		err  error
		want int
		code string
	}{
		{name: "unavailable", err: mediaruntime.ErrUnavailable, want: http.StatusServiceUnavailable, code: "media_runtime_unavailable"},
		{name: "generic", err: errors.New("database " + secret + " digest=0123456789abcdef"), want: http.StatusInternalServerError, code: "media_runtime_failed"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			mediaRuntimeTestHandler(authenticatedStub(identity.SystemRoleAdmin), &stubMediaRuntimeStatusService{err: test.err}).ServeHTTP(response,
				authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/media-runtime", "", false))
			body := response.Body.String()
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" || !strings.Contains(body, `"code":"`+test.code+`"`) {
				t.Fatalf("status=%d want=%d cache=%q body=%s", response.Code, test.want, response.Header().Get("Cache-Control"), body)
			}
			if strings.Contains(body, secret) || strings.Contains(body, "digest=0123456789abcdef") {
				t.Fatalf("private service error leaked: %s", body)
			}
		})
	}
}

func TestMediaRuntimeStatusRouteMissingServiceIsUnavailable(t *testing.T) {
	t.Parallel()
	response := httptest.NewRecorder()
	mediaRuntimeTestHandler(authenticatedStub(identity.SystemRoleAdmin), nil).ServeHTTP(response,
		authenticatedRequest(http.MethodGet, "/api/v1/admin/settings/media-runtime", "", false))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
}

type stubMediaRuntimeStatusService struct {
	status mediaruntime.Status
	err    error
}

func (service *stubMediaRuntimeStatusService) Status(context.Context) (mediaruntime.Status, error) {
	return service.status, service.err
}

func mediaRuntimeTestHandler(identityService identity.Service, service MediaRuntimeStatusService) http.Handler {
	return New(Dependencies{
		Config:       config.Config{Environment: "test"},
		Identity:     identityService,
		MediaRuntime: service,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}
