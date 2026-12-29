package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

func TestUploadRoutesListAndStreamOneBoundedFile(t *testing.T) {
	t.Parallel()

	service := &stubUploadService{
		destinations: []upload.Destination{{
			Library: authTestUUID(7),
		}},
		created: upload.Status{UploadID: authTestUUID(8), State: upload.StateInspecting, Filename: "Łąka.nef"},
	}
	handler := uploadTestHandler(authenticatedStub(identity.SystemRoleUser), service, 1024, config.Config{
		BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 2,
	})

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/uploads/destinations", nil))
	if unauthorized.Code != http.StatusUnauthorized || service.listCalls != 0 {
		t.Fatalf("unauthorized destinations status=%d calls=%d", unauthorized.Code, service.listCalls)
	}

	destinations := httptest.NewRecorder()
	handler.ServeHTTP(destinations, authenticatedRequest(http.MethodGet, "/api/v1/uploads/destinations", "", false))
	if destinations.Code != http.StatusOK || service.listCalls != 1 ||
		!strings.Contains(destinations.Body.String(), `"max_bytes":1024`) ||
		!strings.Contains(destinations.Body.String(), `"max_concurrency":2`) ||
		strings.Contains(destinations.Body.String(), "object_key") {
		t.Fatalf("destinations status=%d body=%s", destinations.Code, destinations.Body.String())
	}

	endpoint := "/api/v1/uploads?library=" + authTestUUID(7) +
		"&filename=" + url.QueryEscape("Łąka.nef")
	withoutCSRF := httptest.NewRecorder()
	handler.ServeHTTP(withoutCSRF, uploadRequest(endpoint, "raw-nef", false))
	if withoutCSRF.Code != http.StatusForbidden || service.createCalls != 0 {
		t.Fatalf("without CSRF status=%d calls=%d", withoutCSRF.Code, service.createCalls)
	}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, uploadRequest(endpoint, "raw-nef", true))
	if response.Code != http.StatusAccepted || service.createCalls != 1 || service.body != "raw-nef" ||
		service.request.DestinationID != "in "+authTestUUID(7) || service.request.Filename != "Łąka.nef" ||
		service.request.DeclaredMedia != "application/octet-stream" || service.request.RelativeChild != "/" ||
		service.request.IdempotencyKey != "browser-upload-1" || service.request.ContentLength != int64(len("raw-nef")) ||
		service.request.RequestID == "" || service.request.MaximumBytes != 1024 ||
		!strings.Contains(response.Body.String(), authTestUUID(8)) {
		t.Fatalf("create status=%d calls=%d request=%+v body=%q response=%s",
			response.Code, service.createCalls, service.request, service.body, response.Body.String())
	}
}

func TestUploadRouteStrictBoundsBusyTimeoutAndErrors(t *testing.T) {
	t.Parallel()

	for _, path := range []string{
		"/api/v1/uploads?filename=a.jpg",
		"/api/v1/uploads?library=x&filename=a.jpg&unknown=x",
		"/api/v1/uploads?library=x&library=y&filename=a.jpg",
	} {
		service := &stubUploadService{}
		response := httptest.NewRecorder()
		uploadTestHandler(authenticatedStub(identity.SystemRoleUser), service, 4, config.Config{
			BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 1,
		}).ServeHTTP(response, uploadRequest(path, "12345", true))
		if response.Code != http.StatusBadRequest || service.createCalls != 0 {
			t.Errorf("strict path %q status=%d calls=%d body=%s", path, response.Code, service.createCalls, response.Body.String())
		}
	}

	service := &stubUploadService{}
	handler := uploadTestHandler(authenticatedStub(identity.SystemRoleUser), service, 4, config.Config{
		BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 1,
	})
	tooLarge := httptest.NewRecorder()
	handler.ServeHTTP(tooLarge, uploadRequest("/api/v1/uploads?library=x&filename=a.jpg", "12345", true))
	if tooLarge.Code != http.StatusRequestEntityTooLarge || service.createCalls != 0 {
		t.Fatalf("too-large status=%d calls=%d body=%s", tooLarge.Code, service.createCalls, tooLarge.Body.String())
	}

	blocked := make(chan struct{})
	entered := make(chan struct{})
	busyService := &stubUploadService{createFunc: func(ctx context.Context, _ identity.Session,
		_ upload.CreateManagedRequest, source io.Reader) (upload.Status, error) {
		close(entered)
		select {
		case <-blocked:
			return upload.Status{UploadID: authTestUUID(8), State: upload.StateInspecting, Filename: "a.jpg"}, nil
		case <-ctx.Done():
			return upload.Status{}, ctx.Err()
		}
	}}
	busyHandler := uploadTestHandler(authenticatedStub(identity.SystemRoleUser), busyService, 16, config.Config{
		BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 1,
	})
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		busyHandler.ServeHTTP(response, uploadRequest("/api/v1/uploads?library=x&filename=a.jpg", "one", true))
		firstDone <- response
	}()
	<-entered
	busy := httptest.NewRecorder()
	busyHandler.ServeHTTP(busy, uploadRequest("/api/v1/uploads?library=x&filename=b.jpg", "two", true))
	if busy.Code != http.StatusTooManyRequests || busy.Header().Get("Retry-After") != "2" {
		t.Fatalf("busy status=%d headers=%v body=%s", busy.Code, busy.Header(), busy.Body.String())
	}
	close(blocked)
	if first := <-firstDone; first.Code != http.StatusAccepted {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}

	timeoutService := &stubUploadService{createFunc: func(ctx context.Context, _ identity.Session,
		_ upload.CreateManagedRequest, _ io.Reader) (upload.Status, error) {
		<-ctx.Done()
		return upload.Status{}, ctx.Err()
	}}
	timeoutHandler := uploadTestHandler(authenticatedStub(identity.SystemRoleUser), timeoutService, 16, config.Config{
		BrowserUploadTimeout: time.Millisecond, BrowserUploadConcurrency: 1,
	})
	timedOut := httptest.NewRecorder()
	timeoutHandler.ServeHTTP(timedOut, uploadRequest("/api/v1/uploads?library=x&filename=a.jpg", "one", true))
	if timedOut.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout status=%d body=%s", timedOut.Code, timedOut.Body.String())
	}

	for _, test := range []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{upload.ErrInvalidContent, http.StatusUnprocessableEntity, "invalid_upload_content"},
		{upload.ErrTooLarge, http.StatusRequestEntityTooLarge, "upload_too_large"},
		{upload.ErrForbidden, http.StatusForbidden, "upload_forbidden"},
		{upload.ErrConflict, http.StatusConflict, "upload_conflict"},
		{upload.ErrFailed, http.StatusInternalServerError, "upload_failed"},
	} {
		failedService := &stubUploadService{createErr: test.err}
		response := httptest.NewRecorder()
		uploadTestHandler(authenticatedStub(identity.SystemRoleUser), failedService, 16, config.Config{
			BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 1,
		}).ServeHTTP(response, uploadRequest("/api/v1/uploads?library=x&filename=a.jpg", "one", true))
		if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), test.wantCode) {
			t.Errorf("error %v status=%d body=%s", test.err, response.Code, response.Body.String())
		}
	}
}

func TestTheLogSaysWhyAnUploadFailed(t *testing.T) {
	t.Parallel()
	full := &fs.PathError{Op: "write", Path: "/originals/anna/half", Err: errors.New("no space left on device")}
	for name, test := range map[string]struct {
		err    error
		status int
		logged string
	}{
		"a full disk":           {fmt.Errorf("%w: %w", upload.ErrFailed, full), http.StatusInternalServerError, "no space left on device"},
		"a slow server":         {fmt.Errorf("%w: %w", upload.ErrFailed, context.DeadlineExceeded), http.StatusInternalServerError, "deadline exceeded"},
		"the browser is closed": {upload.ErrInterrupted, http.StatusServiceUnavailable, ""},
	} {
		var log strings.Builder
		response := httptest.NewRecorder()
		New(Dependencies{Config: config.Config{BrowserUploadTimeout: time.Minute}, Identity: authenticatedStub(identity.SystemRoleUser),
			Uploads: &stubUploadService{createErr: test.err}, Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn})),
			ImportSettings: &stubImportSettings{limits: importsettings.Limits{LargestFileBytes: 16}},
		}).ServeHTTP(response, uploadRequest("/api/v1/uploads?library=x&filename=a.jpg", "one", true))
		if response.Code != test.status || strings.Contains(response.Body.String(), "device") {
			t.Errorf("%s: status %d, %s", name, response.Code, response.Body)
		}
		if line := log.String(); (line == "") != (test.logged == "") || !strings.Contains(line, test.logged) || strings.Contains(line, "anna") {
			t.Errorf("%s: the log says %q, want %q", name, line, test.logged)
		}
	}
}

func TestUploadStatusAndCancelAreScopedAndCSRFProtected(t *testing.T) {
	t.Parallel()

	service := &stubUploadService{status: upload.Status{
		UploadID: authTestUUID(8), State: upload.StateReady, Filename: "ready.jpg",
	}}
	handler := uploadTestHandler(authenticatedStub(identity.SystemRoleUser), service, 16, config.Config{
		BrowserUploadTimeout: time.Minute, BrowserUploadConcurrency: 1,
	})
	statusPath := "/api/v1/uploads/" + authTestUUID(8)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, statusPath, "", false))
	if response.Code != http.StatusOK || service.getCalls != 1 || !strings.Contains(response.Body.String(), `"state":"ready"`) {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, service.getCalls, response.Body.String())
	}

	cancelPath := statusPath + "/cancel"
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, authenticatedRequest(http.MethodPost, cancelPath, "", false))
	if denied.Code != http.StatusForbidden || service.cancelCalls != 0 {
		t.Fatalf("cancel denied status=%d calls=%d", denied.Code, service.cancelCalls)
	}
	service.cancelErr = upload.ErrUnsupported
	conflict := httptest.NewRecorder()
	handler.ServeHTTP(conflict, authenticatedRequest(http.MethodPost, cancelPath, "", true))
	if conflict.Code != http.StatusConflict || service.cancelCalls != 1 ||
		!strings.Contains(conflict.Body.String(), "upload_not_cancellable") {
		t.Fatalf("cancel status=%d calls=%d body=%s", conflict.Code, service.cancelCalls, conflict.Body.String())
	}
	chunked := authenticatedRequest(http.MethodPost, cancelPath, "", true)
	chunked.Body = io.NopCloser(strings.NewReader("unexpected"))
	chunked.ContentLength = -1
	chunked.TransferEncoding = []string{"chunked"}
	rejected := httptest.NewRecorder()
	handler.ServeHTTP(rejected, chunked)
	if rejected.Code != http.StatusBadRequest || service.cancelCalls != 1 {
		t.Fatalf("chunked cancel status=%d calls=%d body=%s", rejected.Code, service.cancelCalls, rejected.Body.String())
	}
}

func TestUploadsGoToAFolderOfTheGallery(t *testing.T) {
	for query, want := range map[string]struct {
		status             int
		destination, below string
	}{
		"library=l&filename=a.jpg":                {http.StatusAccepted, "in l", "/"},
		"library=l&folder=f&filename=a.jpg":       {http.StatusAccepted, "in l", "/f"},
		"library=l&folder=missing&filename=a.jpg": {http.StatusForbidden, "", ""},
		"folder=f&filename=a.jpg":                 {http.StatusBadRequest, "", ""},
	} {
		service := &stubUploadService{}
		response := httptest.NewRecorder()
		uploadTestHandler(authenticatedStub(identity.SystemRoleUser), service, 1024, config.Config{BrowserUploadConcurrency: 1}).
			ServeHTTP(response, uploadRequest("/api/v1/uploads?"+query, "photo", true))
		if response.Code != want.status || service.request.DestinationID != want.destination || service.request.RelativeChild != want.below {
			t.Errorf("%s: status %d, upload to %q below %q", query, response.Code, service.request.DestinationID, service.request.RelativeChild)
		}
	}
}

func uploadRequest(path, body string, withCSRF bool) *http.Request {
	request := authenticatedRequest(http.MethodPost, path, "", withCSRF)
	request.Body = io.NopCloser(strings.NewReader(body))
	request.ContentLength = int64(len(body))
	request.Header.Set(uploadIdempotencyHeader, "browser-upload-1")
	request.Header.Set("Content-Type", "application/octet-stream")
	return request
}

func uploadTestHandler(identityService identity.Service, service upload.Service, largestFile int64,
	cfg config.Config,
) http.Handler {
	return New(Dependencies{Config: cfg, Identity: identityService, Uploads: service,
		ImportSettings: &stubImportSettings{limits: importsettings.Limits{LargestFileBytes: largestFile}}})
}

type stubUploadService struct {
	mu           sync.Mutex
	destinations []upload.Destination
	created      upload.Status
	status       upload.Status
	request      upload.CreateRequest
	body         string
	createErr    error
	cancelErr    error
	createFunc   func(context.Context, identity.Session, upload.CreateRequest, io.Reader) (upload.Status, error)
	listCalls    int
	createCalls  int
	getCalls     int
	cancelCalls  int
}

func (service *stubUploadService) ListDestinations(context.Context, identity.Session) ([]upload.Destination, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.listCalls++
	return append([]upload.Destination(nil), service.destinations...), nil
}

func (service *stubUploadService) Locate(_ context.Context, _ identity.Session, libraryID, folderID string) (destinationID, relativeChild string, err error) {
	if folderID == "missing" {
		return "", "", upload.ErrForbidden
	}
	return "in " + libraryID, "/" + folderID, nil
}

func (service *stubUploadService) Create(ctx context.Context, session identity.Session,
	request upload.CreateRequest, source io.Reader) (upload.Status, error) {
	service.mu.Lock()
	service.createCalls++
	callback := service.createFunc
	service.mu.Unlock()
	if callback != nil {
		return callback(ctx, session, request, source)
	}
	body, err := io.ReadAll(source)
	if err != nil {
		return upload.Status{}, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	service.request = request
	service.body = string(body)
	return service.created, service.createErr
}

func (service *stubUploadService) Get(context.Context, identity.Session, string) (upload.Status, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.getCalls++
	return service.status, nil
}

func (service *stubUploadService) Cancel(context.Context, identity.Session, string, string) (upload.Status, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	service.cancelCalls++
	return service.status, service.cancelErr
}

var _ upload.Service = (*stubUploadService)(nil)
