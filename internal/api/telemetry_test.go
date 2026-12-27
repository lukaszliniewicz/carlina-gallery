package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/deliverytelemetry"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestDerivativeDeliveryTelemetryAdminProjectionIsClosedAndNoStore(t *testing.T) {
	t.Parallel()

	registry := deliverytelemetry.New(func() time.Time { return time.Date(2026, time.August, 22, 20, 0, 0, 0, time.UTC) })
	cache, err := derivativecache.New(64, 16)
	if err != nil {
		t.Fatal(err)
	}
	cacheKey := derivativecache.Key{BackendKey: "derivatives", ObjectKey: "opaque/object", SHA256: sha256.Sum256([]byte("cached")), Bytes: 6}
	fill, err := cache.BeginFill(cacheKey, derivativecache.Ordinary)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fill.Write([]byte("cached")); err != nil {
		t.Fatal(err)
	}
	if err := fill.Commit(); err != nil {
		t.Fatal(err)
	}
	registry.Observe(deliverytelemetry.Observation{
		Recipe: deliverytelemetry.RecipeScreen, Format: deliverytelemetry.FormatJPEG,
		Range: deliverytelemetry.RangeFull, Source: deliverytelemetry.SourcePersistentStore,
		Outcome: deliverytelemetry.OutcomeSuccess, Authorization: time.Millisecond,
		SourceOpen: 2 * time.Millisecond, SourceOpenObserved: true,
		SourceRead: 3 * time.Millisecond, SourceReadObserved: true,
		Stream: 4 * time.Millisecond, Total: 5 * time.Millisecond, BytesWritten: 12,
	})
	registry.Observe(deliverytelemetry.Observation{
		Recipe: deliverytelemetry.RecipeScreen, Format: deliverytelemetry.FormatJPEG,
		Range: deliverytelemetry.RangeFull, Source: deliverytelemetry.SourcePersistentStore,
		Outcome: deliverytelemetry.OutcomeOpenFailure,
	})
	handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleAdmin), DeliveryTelemetry: registry, DerivativeCache: cache})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/telemetry/derivative-delivery", "", false))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	var projection map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &projection); err != nil {
		t.Fatal(err)
	}
	if len(projection) != 3 {
		t.Fatalf("top-level keys=%v, want exactly window, cohorts and cache", projection)
	}
	for _, key := range []string{"window", "cohorts", "cache"} {
		if _, ok := projection[key]; !ok {
			t.Fatalf("top-level keys=%v, missing %q", projection, key)
		}
	}
	var cacheProjection map[string]json.RawMessage
	if err := json.Unmarshal(projection["cache"], &cacheProjection); err != nil {
		t.Fatal(err)
	}
	if len(cacheProjection) != 25 {
		t.Fatalf("cache projection keys=%v, want fixed aggregate shape", cacheProjection)
	}
	var enabled bool
	if err := json.Unmarshal(cacheProjection["enabled"], &enabled); err != nil {
		t.Fatal(err)
	}
	var residentBytes int64
	if err := json.Unmarshal(cacheProjection["resident_bytes"], &residentBytes); err != nil {
		t.Fatal(err)
	}
	if !enabled || residentBytes != 6 || strings.Contains(response.Body.String(), "opaque/object") ||
		strings.Contains(response.Body.String(), "derivatives") {
		t.Fatalf("cache projection leaked private key or omitted aggregate state: %s", response.Body.String())
	}
	var window map[string]json.RawMessage
	if err := json.Unmarshal(projection["window"], &window); err != nil {
		t.Fatal(err)
	}
	if len(window) != 2 {
		t.Fatalf("window keys=%v, want exactly reset-window facts", window)
	}
	for _, key := range []string{"started_at", "snapshot_at"} {
		if _, ok := window[key]; !ok {
			t.Errorf("window omitted %q", key)
		}
	}
	var cohorts []map[string]json.RawMessage
	if err := json.Unmarshal(projection["cohorts"], &cohorts); err != nil {
		t.Fatal(err)
	}
	if len(cohorts) != 8*4*2*2 {
		t.Fatalf("cohort count=%d, want 128", len(cohorts))
	}
	for _, cohort := range cohorts {
		if len(cohort) != 14 {
			t.Fatalf("cohort keys=%v", cohort)
		}
		for _, key := range []string{"recipe", "format", "range", "source", "success_count", "open_failure_count", "stream_failure_count", "bytes_written", "authorization", "cache_lookup", "source_open", "source_read", "stream", "total"} {
			if _, ok := cohort[key]; !ok {
				t.Errorf("cohort omitted %q", key)
			}
		}
		for _, key := range []string{"authorization", "cache_lookup", "source_open", "source_read", "stream", "total"} {
			var histogram map[string]json.RawMessage
			if err := json.Unmarshal(cohort[key], &histogram); err != nil {
				t.Fatal(err)
			}
			if len(histogram) != 3 {
				t.Errorf("histogram %q keys=%v", key, histogram)
			}
			for _, histogramKey := range []string{"count", "sum_nanoseconds", "buckets"} {
				if _, ok := histogram[histogramKey]; !ok {
					t.Errorf("histogram %q omitted %q", key, histogramKey)
				}
			}
			var buckets []map[string]json.RawMessage
			if err := json.Unmarshal(histogram["buckets"], &buckets); err != nil {
				t.Fatal(err)
			}
			if len(buckets) == 0 || string(buckets[len(buckets)-1]["unbounded"]) != "true" {
				t.Errorf("histogram %q final bucket=%v, want explicit unbounded bucket", key, buckets)
			}
			if len(buckets) > 0 && len(buckets[0]) != 3 {
				t.Errorf("histogram %q bucket keys=%v", key, buckets[0])
			}
		}
	}
	var observedCohort map[string]json.RawMessage
	for _, cohort := range cohorts {
		var recipe string
		if err := json.Unmarshal(cohort["recipe"], &recipe); err != nil {
			t.Fatal(err)
		}
		var format string
		if err := json.Unmarshal(cohort["format"], &format); err != nil {
			t.Fatal(err)
		}
		var byteRange string
		if err := json.Unmarshal(cohort["range"], &byteRange); err != nil {
			t.Fatal(err)
		}
		if recipe == deliverytelemetry.RecipeScreen && format == deliverytelemetry.FormatJPEG && byteRange == deliverytelemetry.RangeFull {
			observedCohort = cohort
			break
		}
	}
	if observedCohort == nil {
		t.Fatal("observed cohort missing from admin projection")
	}
	var openFailures uint64
	if err := json.Unmarshal(observedCohort["open_failure_count"], &openFailures); err != nil {
		t.Fatal(err)
	}
	if openFailures != 1 {
		t.Fatalf("projected open failures=%d, want 1", openFailures)
	}
	if strings.Contains(response.Body.String(), "object_key") || strings.Contains(response.Body.String(), "request_id") ||
		strings.Contains(response.Body.String(), "user_agent") || strings.Contains(response.Body.String(), "private") {
		t.Fatalf("telemetry projection leaked private detail: %s", response.Body.String())
	}
}

func TestDerivativeDeliveryTelemetryRecordsFullAndRangeSuccessOnly(t *testing.T) {
	t.Parallel()

	registry := deliverytelemetry.New(nil)
	gallery := &stubGalleryService{body: []byte("0123456789")}
	handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), Gallery: gallery, DeliveryTelemetry: registry})
	full := httptest.NewRecorder()
	handler.ServeHTTP(full, authenticatedRequest(http.MethodGet, "/api/v1/gallery/derivatives/"+authTestUUID(11), "", false))
	rangeRequest := authenticatedRequest(http.MethodGet, "/api/v1/gallery/derivatives/"+authTestUUID(11), "", false)
	rangeRequest.Header.Set("Range", "bytes=2-5")
	ranged := httptest.NewRecorder()
	handler.ServeHTTP(ranged, rangeRequest)
	if full.Code != http.StatusOK || full.Body.String() != "0123456789" || ranged.Code != http.StatusPartialContent || ranged.Body.String() != "2345" {
		t.Fatalf("full=(%d,%q) range=(%d,%q)", full.Code, full.Body.String(), ranged.Code, ranged.Body.String())
	}
	snapshot := registry.Snapshot()
	var fullSuccess, rangeSuccess, fullBytes, rangeBytes uint64
	for _, cohort := range snapshot.Cohorts {
		if cohort.Recipe != deliverytelemetry.RecipeOther || cohort.Format != deliverytelemetry.FormatOther || cohort.Source != deliverytelemetry.SourcePersistentStore {
			continue
		}
		switch cohort.Range {
		case deliverytelemetry.RangeFull:
			fullSuccess = cohort.SuccessCount
			fullBytes = cohort.BytesWritten
		case deliverytelemetry.RangeRange:
			rangeSuccess = cohort.SuccessCount
			rangeBytes = cohort.BytesWritten
		}
	}
	if fullSuccess != 1 || rangeSuccess != 1 || fullBytes != 10 || rangeBytes != 4 {
		t.Fatalf("success cohorts full=%d bytes=%d range=%d bytes=%d", fullSuccess, fullBytes, rangeSuccess, rangeBytes)
	}
}

func TestDerivativeDeliveryTelemetryAdminProjectionReportsDisabledNilCache(t *testing.T) {
	t.Parallel()

	handler := New(Dependencies{
		Identity:          authenticatedStub(identity.SystemRoleAdmin),
		DeliveryTelemetry: deliverytelemetry.New(nil),
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/admin/telemetry/derivative-delivery", "", false))
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	var projection struct {
		Cache derivativeCacheProjection `json:"cache"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &projection); err != nil {
		t.Fatal(err)
	}
	if projection.Cache.Enabled || projection.Cache.Capacity != 0 || projection.Cache.MaxEntry != 0 ||
		projection.Cache.Hits != 0 || projection.Cache.ResidentBytes != 0 || projection.Cache.InFlightFills != 0 {
		t.Fatalf("nil cache projection is not disabled and zeroed: %+v", projection.Cache)
	}
}

func TestDerivativeDeliveryTelemetryExcludesAuthorizationHead304OriginalAndDeepZoom(t *testing.T) {
	t.Parallel()

	registry := deliverytelemetry.New(nil)
	gallery := &stubGalleryService{body: []byte("0123456789"), deepZoomInfo: catalog.DeepZoomInfo{State: "ready"}}
	handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), Gallery: gallery, DeliveryTelemetry: registry})
	path := "/api/v1/gallery/derivatives/" + authTestUUID(11)
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, path, nil))
	head := httptest.NewRecorder()
	handler.ServeHTTP(head, authenticatedRequest(http.MethodHead, path, "", false))
	conditional := authenticatedRequest(http.MethodGet, path, "", false)
	conditional.Header.Set("If-None-Match", `"sha256-`+strings.Repeat("a", 64)+`"`)
	notModified := httptest.NewRecorder()
	handler.ServeHTTP(notModified, conditional)
	original := httptest.NewRecorder()
	handler.ServeHTTP(original, authenticatedRequest(http.MethodGet, "/api/v1/gallery/assets/"+authTestUUID(12)+"/original", "", false))
	tile := httptest.NewRecorder()
	handler.ServeHTTP(tile, authenticatedRequest(http.MethodGet, "/api/v1/gallery/assets/"+authTestUUID(12)+"/deep-zoom/full/max/0/default.jpg", "", false))
	if unauthorized.Code != http.StatusUnauthorized || head.Code != http.StatusOK || notModified.Code != http.StatusNotModified ||
		original.Code != http.StatusOK || tile.Code != http.StatusOK {
		t.Fatalf("statuses unauthorized=%d head=%d 304=%d original=%d tile=%d", unauthorized.Code, head.Code, notModified.Code, original.Code, tile.Code)
	}
	for _, cohort := range registry.Snapshot().Cohorts {
		if cohort.SuccessCount != 0 || cohort.OpenFailureCount != 0 || cohort.StreamFailureCount != 0 || cohort.BytesWritten != 0 {
			t.Fatalf("excluded request was observed: %+v", cohort)
		}
	}
}

func TestDerivativeDeliveryTelemetryRecordsClosedStreamFailureAndReaderClose(t *testing.T) {
	t.Parallel()

	registry := deliverytelemetry.New(nil)
	reader := &failingReadCloser{payload: []byte("partial")}
	gallery := &telemetryFailureGalleryService{
		stubGalleryService: &stubGalleryService{body: []byte("partial!")}, reader: reader,
		telemetry: catalog.DeliveryTelemetry{Recipe: deliverytelemetry.RecipeScreen, Format: deliverytelemetry.FormatJPEG},
	}
	handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), Gallery: gallery, DeliveryTelemetry: registry})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(http.MethodGet, "/api/v1/gallery/derivatives/"+authTestUUID(11), "", false))
	if response.Code != http.StatusOK || response.Body.String() != "partial" || !reader.closed {
		t.Fatalf("stream response status=%d body=%q closed=%t", response.Code, response.Body.String(), reader.closed)
	}
	var failure deliverytelemetry.Cohort
	for _, cohort := range registry.Snapshot().Cohorts {
		if cohort.Recipe == deliverytelemetry.RecipeScreen && cohort.Format == deliverytelemetry.FormatJPEG && cohort.Range == deliverytelemetry.RangeFull {
			failure = cohort
			break
		}
	}
	if failure.StreamFailureCount != 1 || failure.SuccessCount != 0 || failure.BytesWritten != 0 {
		t.Fatalf("stream failure cohort=%+v", failure)
	}
}

func TestDerivativeDeliveryTelemetryRecordsSafeOpenFailure(t *testing.T) {
	t.Parallel()

	registry := deliverytelemetry.New(nil)
	observeDerivativeDeliveryFailure(registry, catalog.DeliveryTelemetry{
		Recipe: deliverytelemetry.RecipeCatalogue, Format: deliverytelemetry.FormatJPEG,
		AuthorizationDuration: time.Millisecond, SourceOpenDuration: 2 * time.Millisecond,
	}, false, deliverytelemetry.OutcomeOpenFailure)
	cohort := findDeliveryTelemetryCohort(registry.Snapshot(), deliverytelemetry.RecipeCatalogue, deliverytelemetry.FormatJPEG, deliverytelemetry.RangeFull)
	if cohort.OpenFailureCount != 1 || cohort.SuccessCount != 0 || cohort.StreamFailureCount != 0 || cohort.BytesWritten != 0 {
		t.Fatalf("open failure cohort=%+v", cohort)
	}
	if cohort.Authorization.Count != 0 || cohort.SourceOpen.Count != 0 {
		t.Fatalf("open failure polluted success histograms=%+v", cohort)
	}
}

func TestDerivativeDeliveryTelemetryRecordsWriterDisconnectAndReaderClose(t *testing.T) {
	t.Parallel()

	registry := deliverytelemetry.New(nil)
	reader := &trackingReadCloser{reader: strings.NewReader("disconnect")}
	gallery := &telemetryFailureGalleryService{
		stubGalleryService: &stubGalleryService{body: []byte("disconnect")}, reader: reader,
		telemetry: catalog.DeliveryTelemetry{Recipe: deliverytelemetry.RecipeScreen, Format: deliverytelemetry.FormatJPEG},
	}
	request := authenticatedRequest(http.MethodGet, "/api/v1/gallery/derivatives/"+authTestUUID(11), "", false)
	request.SetPathValue("derivativeID", authTestUUID(11))
	writer := &disconnectResponseWriter{}
	deliverGalleryObject(writer, request, Dependencies{
		Identity: authenticatedStub(identity.SystemRoleUser), Gallery: gallery, DeliveryTelemetry: registry,
	}, false)
	if !reader.closed {
		t.Fatal("reader was not closed after writer disconnect")
	}
	cohort := findDeliveryTelemetryCohort(registry.Snapshot(), deliverytelemetry.RecipeScreen, deliverytelemetry.FormatJPEG, deliverytelemetry.RangeFull)
	if cohort.StreamFailureCount != 1 || cohort.SuccessCount != 0 || cohort.BytesWritten != 0 {
		t.Fatalf("writer disconnect cohort=%+v", cohort)
	}
}

func TestDerivativeDeliveryTelemetryAdminRouteAuthorizationAndShape(t *testing.T) {
	t.Parallel()
	path := "/api/v1/admin/telemetry/derivative-delivery"
	for _, test := range []struct {
		name     string
		identity string
		request  *http.Request
		want     int
	}{
		{name: "non-admin", identity: identity.SystemRoleUser, request: authenticatedRequest(http.MethodGet, path, "", false), want: http.StatusForbidden},
		{name: "malformed query", identity: identity.SystemRoleAdmin, request: authenticatedRequest(http.MethodGet, path+"?debug=1", "", false), want: http.StatusBadRequest},
		{name: "malformed body", identity: identity.SystemRoleAdmin, request: authenticatedRequest(http.MethodGet, path, "unexpected", false), want: http.StatusBadRequest},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			handler := New(Dependencies{Identity: authenticatedStub(test.identity), DeliveryTelemetry: deliverytelemetry.New(nil)})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, test.request)
			if response.Code != test.want || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
			}
		})
	}
	unauthenticated := httptest.NewRecorder()
	New(Dependencies{Identity: authenticatedStub(identity.SystemRoleAdmin), DeliveryTelemetry: deliverytelemetry.New(nil)}).ServeHTTP(
		unauthenticated, httptest.NewRequest(http.MethodGet, path, nil))
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d body=%s", unauthenticated.Code, unauthenticated.Body.String())
	}
	nilRegistry := httptest.NewRecorder()
	New(Dependencies{Identity: authenticatedStub(identity.SystemRoleAdmin)}).ServeHTTP(
		nilRegistry, authenticatedRequest(http.MethodGet, path, "", false))
	if nilRegistry.Code != http.StatusServiceUnavailable || !strings.Contains(nilRegistry.Body.String(), "telemetry_unavailable") {
		t.Fatalf("nil registry status=%d body=%s", nilRegistry.Code, nilRegistry.Body.String())
	}
}

func TestDerivativeDeliveryTelemetryWriterPreservesReaderFromAndFallback(t *testing.T) {
	t.Parallel()

	fast := &readerFromResponseWriter{}
	fastWriter := &derivativeDeliveryTelemetryWriter{ResponseWriter: fast}
	if written, err := fastWriter.ReadFrom(strings.NewReader("fast path")); err != nil || written != 9 || fast.readFromCalls != 1 || fastWriter.accepted != 9 {
		t.Fatalf("fast ReadFrom written=%d err=%v calls=%d accepted=%d", written, err, fast.readFromCalls, fastWriter.accepted)
	}

	fallbackRecorder := httptest.NewRecorder()
	fallbackWriter := &derivativeDeliveryTelemetryWriter{ResponseWriter: fallbackRecorder}
	if written, err := fallbackWriter.ReadFrom(strings.NewReader("fallback")); err != nil || written != 8 || fallbackWriter.accepted != 8 || fallbackRecorder.Body.String() != "fallback" {
		t.Fatalf("fallback ReadFrom written=%d err=%v accepted=%d body=%q", written, err, fallbackWriter.accepted, fallbackRecorder.Body.String())
	}

	reader := &derivativeDeliveryTelemetryReader{reader: bytes.NewReader([]byte("read"))}
	buffer := make([]byte, 4)
	if _, err := reader.Read(buffer); err != nil && err != io.EOF {
		t.Fatalf("timed reader error=%v", err)
	}
	if reader.elapsed < 0 {
		t.Fatalf("timed reader elapsed=%s", reader.elapsed)
	}
}

func findDeliveryTelemetryCohort(snapshot deliverytelemetry.Snapshot, recipe, format, byteRange string) deliverytelemetry.Cohort {
	for _, cohort := range snapshot.Cohorts {
		if cohort.Recipe == recipe && cohort.Format == format && cohort.Range == byteRange && cohort.Source == deliverytelemetry.SourcePersistentStore {
			return cohort
		}
	}
	return deliverytelemetry.Cohort{}
}

type readerFromResponseWriter struct {
	header        http.Header
	readFromCalls int
	bytes.Buffer
}

type telemetryFailureGalleryService struct {
	*stubGalleryService
	reader    io.ReadCloser
	telemetry catalog.DeliveryTelemetry
}

func (service *telemetryFailureGalleryService) OpenDerivative(_ context.Context, authorization catalog.DerivativeAuthorization) (catalog.Delivery, error) {
	delivery := service.stubGalleryService.delivery(catalog.ByteRange{}, false)
	delivery.Reader = service.reader
	delivery.Offset = authorization.Offset
	delivery.Length = authorization.Length
	delivery.Bytes = authorization.Bytes
	delivery.SHA256 = authorization.SHA256
	delivery.MediaType = authorization.MediaType
	delivery.Telemetry = service.telemetry
	return delivery, nil
}

type failingReadCloser struct {
	payload []byte
	read    bool
	closed  bool
}

type trackingReadCloser struct {
	reader io.Reader
	closed bool
}

func (reader *trackingReadCloser) Read(buffer []byte) (int, error) {
	return reader.reader.Read(buffer)
}

func (reader *trackingReadCloser) Close() error {
	reader.closed = true
	return nil
}

type disconnectResponseWriter struct {
	header http.Header
}

func (writer *disconnectResponseWriter) Header() http.Header {
	if writer.header == nil {
		writer.header = make(http.Header)
	}
	return writer.header
}

func (writer *disconnectResponseWriter) WriteHeader(_ int) {}

func (writer *disconnectResponseWriter) Write(_ []byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func (reader *failingReadCloser) Read(buffer []byte) (int, error) {
	if reader.read {
		return 0, errors.New("stream failure")
	}
	reader.read = true
	return copy(buffer, reader.payload), errors.New("stream failure")
}

func (reader *failingReadCloser) Close() error {
	reader.closed = true
	return nil
}

func (writer *readerFromResponseWriter) Header() http.Header {
	if writer.header == nil {
		writer.header = make(http.Header)
	}
	return writer.header
}

func (writer *readerFromResponseWriter) WriteHeader(_ int) {}

func (writer *readerFromResponseWriter) ReadFrom(reader io.Reader) (int64, error) {
	writer.readFromCalls++
	return io.Copy(&writer.Buffer, reader)
}
