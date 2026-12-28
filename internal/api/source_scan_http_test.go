package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestSourceScanHTTPResponseSurvivesSocketDeadline(t *testing.T) {
	for _, extended := range []bool{false, true} {
		name := "old handler loses response after commit"
		if extended {
			name = "production handler returns committed result"
		}
		t.Run(name, func(t *testing.T) {
			var committed atomic.Bool
			deadlines := make(chan time.Duration, 1)
			want := source.Scan{ID: authTestUUID(11), SourceBindingID: authTestUUID(9), State: "completed", ObjectsSeen: 3}
			service := &httpScanSourceService{reconcile: func(ctx context.Context) (source.Scan, error) {
				deadline, bounded := ctx.Deadline()
				if bounded {
					deadlines <- time.Until(deadline)
				}
				select {
				case <-time.After(200 * time.Millisecond):
					// This witness models the durable commit before the HTTP response.
					committed.Store(true)
					return want, nil
				case <-ctx.Done():
					return source.Scan{}, ctx.Err()
				}
			}}
			dependencies := httpScanDependencies(service)
			handler := sourceTestHandler(dependencies.Identity, service)
			if !extended {
				mux := http.NewServeMux()
				mux.HandleFunc("POST /api/v1/sources/{sourceID}/scan", oldHTTPScanHandler(dependencies))
				handler = httpScanMiddleware(dependencies, mux)
			}
			server := httpScanServer(t, handler)
			response, err := server.Client().Do(httpScanRequest(t, server.URL, http.MethodPost, "/api/v1/sources/"+authTestUUID(9)+"/scan"))
			if response != nil {
				defer response.Body.Close()
			}
			if !committed.Load() {
				t.Fatal("source did not reach its commit witness")
			}
			if !extended {
				if err == nil {
					t.Fatalf("old handler returned response %d after socket deadline", response.StatusCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("scan HTTP response lost: %v", err)
			}
			var got source.Scan
			if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
				t.Fatalf("decode scan response: %v", err)
			}
			if response.StatusCode != http.StatusOK || got.ID != want.ID || got.State != want.State || got.ObjectsSeen != want.ObjectsSeen {
				t.Fatalf("scan response status=%d scan=%+v", response.StatusCode, got)
			}
			if response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("X-Request-ID") == "" || response.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("missing middleware or cache headers: %v", response.Header)
			}
			select {
			case remaining := <-deadlines:
				if remaining < nextcloud.DAVListingTimeout || remaining > nextcloud.DAVListingTimeout+time.Minute {
					t.Fatalf("production work deadline remaining = %s", remaining)
				}
			default:
				t.Fatal("scan service received no work deadline")
			}
		})
	}
}

func TestSourceScanHTTPWorkDeadlineAllowsCleanupAndTimeoutResponse(t *testing.T) {
	deadlines := make(chan time.Duration, 1)
	var cleanupFinished atomic.Bool
	service := &httpScanSourceService{reconcile: func(ctx context.Context) (source.Scan, error) {
		deadline, bounded := ctx.Deadline()
		if bounded {
			deadlines <- time.Until(deadline)
		}
		<-ctx.Done()
		time.Sleep(75 * time.Millisecond) // Model bounded cleanup after work cancellation.
		cleanupFinished.Store(true)
		return source.Scan{}, ctx.Err()
	}}
	dependencies := httpScanDependencies(service)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/sources/{sourceID}/scan", sourceScanHandler(dependencies, 50*time.Millisecond))
	server := httpScanServer(t, httpScanMiddleware(dependencies, mux))
	started := time.Now()
	response, err := server.Client().Do(httpScanRequest(t, server.URL, http.MethodPost, "/api/v1/sources/"+authTestUUID(9)+"/scan"))
	if err != nil {
		t.Fatalf("timeout HTTP response lost: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read timeout response: %v", err)
	}
	if response.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(body), `"code":"source_timeout"`) {
		t.Fatalf("timeout response status=%d body=%s", response.StatusCode, body)
	}
	if !cleanupFinished.Load() || time.Since(started) > 2*time.Second {
		t.Fatalf("bounded cleanup finished=%t elapsed=%s", cleanupFinished.Load(), time.Since(started))
	}
	select {
	case remaining := <-deadlines:
		if remaining <= 0 || remaining > 50*time.Millisecond {
			t.Fatalf("shortened work deadline remaining = %s", remaining)
		}
	default:
		t.Fatal("scan service received no finite work deadline")
	}
}

func TestSourceScanHTTPDoesNotExtendObjectsSocketDeadline(t *testing.T) {
	var finished atomic.Bool
	service := &httpScanSourceService{listObjects: func(context.Context) ([]source.Object, error) {
		time.Sleep(200 * time.Millisecond)
		finished.Store(true)
		return []source.Object{}, nil
	}}
	server := httpScanServer(t, sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service))
	response, err := server.Client().Do(httpScanRequest(t, server.URL, http.MethodGet, "/api/v1/sources/"+authTestUUID(9)+"/objects"))
	if response != nil {
		defer response.Body.Close()
	}
	if !finished.Load() || err == nil {
		t.Fatalf("objects finished=%t response=%v error=%v; want lost response after unchanged socket deadline", finished.Load(), response, err)
	}
}

func TestSourceScanHTTPDeadlineSetupFailureStopsService(t *testing.T) {
	service := &stubSourceService{}
	dependencies := httpScanDependencies(service)
	response := &httpScanDeadlineErrorWriter{ResponseRecorder: httptest.NewRecorder()}
	httpScanMiddleware(dependencies, sourceScanHandler(dependencies, 60*time.Second)).ServeHTTP(response,
		authenticatedRequest(http.MethodPost, "/api/v1/sources/"+authTestUUID(9)+"/scan", "", true))
	if response.Code != http.StatusInternalServerError || service.scanCalls != 0 ||
		!strings.Contains(response.Body.String(), `"code":"source_operation_failed"`) || strings.Contains(response.Body.String(), "private socket detail") {
		t.Fatalf("deadline failure status=%d calls=%d body=%s", response.Code, service.scanCalls, response.Body.String())
	}
}

func TestSourceScanHTTPWorkContextCoversAuthenticationAndIsCanceled(t *testing.T) {
	var serviceContext context.Context
	service := &httpScanSourceService{reconcile: func(ctx context.Context) (source.Scan, error) {
		serviceContext = ctx
		return source.Scan{State: "completed"}, nil
	}}
	dependencies := httpScanDependencies(service)
	identityService := &httpScanContextIdentityService{Service: dependencies.Identity}
	dependencies.Identity = identityService
	response := httptest.NewRecorder()
	httpScanMiddleware(dependencies, sourceScanHandler(dependencies, time.Second)).ServeHTTP(response,
		authenticatedRequest(http.MethodPost, "/api/v1/sources/"+authTestUUID(9)+"/scan", "", true))
	if response.Code != http.StatusOK || identityService.observed == nil || serviceContext == nil {
		t.Fatalf("status=%d authentication context=%v service context=%v", response.Code, identityService.observed, serviceContext)
	}
	authDeadline, authBounded := identityService.observed.Deadline()
	serviceDeadline, serviceBounded := serviceContext.Deadline()
	if !authBounded || !serviceBounded || !authDeadline.Equal(serviceDeadline) || !errors.Is(serviceContext.Err(), context.Canceled) {
		t.Fatalf("authentication and scan must share a bounded context canceled on return: auth bounded=%t scan bounded=%t scan error=%v", authBounded, serviceBounded, serviceContext.Err())
	}
}

type httpScanSourceService struct {
	source.Service
	reconcile   func(context.Context) (source.Scan, error)
	listObjects func(context.Context) ([]source.Object, error)
}

func (service *httpScanSourceService) ReconcileBatch(ctx context.Context, _ identity.Session, _, _ string) (source.Scan, error) {
	return service.reconcile(ctx)
}

func (service *httpScanSourceService) ListObjects(ctx context.Context, _ identity.Session, _ string, _ int) ([]source.Object, error) {
	return service.listObjects(ctx)
}

func httpScanDependencies(service source.Service) Dependencies {
	return Dependencies{Config: config.Config{Environment: "test"}, Identity: authenticatedStub(identity.SystemRoleUser), Sources: service,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow }}
}

func httpScanServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = 50 * time.Millisecond
	server.Start()
	server.Client().Timeout = 2 * time.Second
	t.Cleanup(server.Close)
	return server
}

func httpScanRequest(t *testing.T, serverURL, method, path string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(method, serverURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture := authenticatedRequest(method, path, "", method == http.MethodPost)
	request.Header = fixture.Header.Clone()
	return request
}

func httpScanMiddleware(dependencies Dependencies, handler http.Handler) http.Handler {
	return requestIDs(recoverPanics(dependencies.Logger, accessLog(dependencies.Logger, securityHeaders(handler))))
}

// Keep the previous route behavior as the regression control, without changing
// production registration or adding a way to disable its deadline extension.
func oldHTTPScanHandler(dependencies Dependencies) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		scan, err := dependencies.Sources.ReconcileBatch(request.Context(), session, request.PathValue("sourceID"), requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "reconcile source", err)
			return
		}
		writeJSON(writer, http.StatusOK, scan)
	}
}

type httpScanDeadlineErrorWriter struct {
	*httptest.ResponseRecorder
}

func (*httpScanDeadlineErrorWriter) SetWriteDeadline(time.Time) error {
	return errors.New("private socket detail")
}

type httpScanContextIdentityService struct {
	identity.Service
	observed context.Context
}

func (service *httpScanContextIdentityService) ResolveSession(ctx context.Context, token string) (identity.Session, error) {
	service.observed = ctx
	return service.Service.ResolveSession(ctx, token)
}
