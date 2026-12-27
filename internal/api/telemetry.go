package api

import (
	"io"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/deliverytelemetry"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
)

const deliveryTelemetryCopyBufferSize = 32 * 1024

type derivativeDeliveryTelemetryResponse struct {
	Window  derivativeDeliveryTelemetryWindow   `json:"window"`
	Cohorts []derivativeDeliveryTelemetryCohort `json:"cohorts"`
	Cache   derivativeCacheProjection           `json:"cache"`
}

type derivativeDeliveryTelemetryWindow struct {
	StartedAt  time.Time `json:"started_at"`
	SnapshotAt time.Time `json:"snapshot_at"`
}

type derivativeDeliveryTelemetryCohort struct {
	Recipe             string                               `json:"recipe"`
	Format             string                               `json:"format"`
	Range              string                               `json:"range"`
	Source             string                               `json:"source"`
	SuccessCount       uint64                               `json:"success_count"`
	OpenFailureCount   uint64                               `json:"open_failure_count"`
	StreamFailureCount uint64                               `json:"stream_failure_count"`
	BytesWritten       uint64                               `json:"bytes_written"`
	Authorization      derivativeDeliveryTelemetryHistogram `json:"authorization"`
	CacheLookup        derivativeDeliveryTelemetryHistogram `json:"cache_lookup"`
	SourceOpen         derivativeDeliveryTelemetryHistogram `json:"source_open"`
	SourceRead         derivativeDeliveryTelemetryHistogram `json:"source_read"`
	Stream             derivativeDeliveryTelemetryHistogram `json:"stream"`
	Total              derivativeDeliveryTelemetryHistogram `json:"total"`
}

type derivativeCacheProjection struct {
	Enabled                       bool   `json:"enabled"`
	Capacity                      int64  `json:"capacity"`
	MaxEntry                      int64  `json:"max_entry"`
	Hits                          uint64 `json:"hits"`
	Misses                        uint64 `json:"misses"`
	FillStarted                   uint64 `json:"fill_started"`
	FillCommitted                 uint64 `json:"fill_committed"`
	FillAborted                   uint64 `json:"fill_aborted"`
	FillRejected                  uint64 `json:"fill_rejected"`
	Evictions                     uint64 `json:"evictions"`
	ResidentBytes                 int64  `json:"resident_bytes"`
	Entries                       int64  `json:"entries"`
	OrdinaryBytes                 int64  `json:"ordinary_bytes"`
	OrdinaryEntries               int64  `json:"ordinary_entries"`
	CurationSmallBytes            int64  `json:"curation_small_bytes"`
	CurationSmallEntries          int64  `json:"curation_small_entries"`
	CurationLightboxBytes         int64  `json:"curation_lightbox_bytes"`
	CurationLightboxEntries       int64  `json:"curation_lightbox_entries"`
	CurationSmallTarget           int64  `json:"curation_small_target"`
	CurationLightboxTarget        int64  `json:"curation_lightbox_target"`
	ReservedBytes                 int64  `json:"reserved_bytes"`
	ReservedOrdinaryBytes         int64  `json:"reserved_ordinary_bytes"`
	ReservedCurationSmallBytes    int64  `json:"reserved_curation_small_bytes"`
	ReservedCurationLightboxBytes int64  `json:"reserved_curation_lightbox_bytes"`
	InFlightFills                 int64  `json:"inflight_fills"`
}

type derivativeDeliveryTelemetryHistogram struct {
	Count          uint64                              `json:"count"`
	SumNanoseconds uint64                              `json:"sum_nanoseconds"`
	Buckets        []derivativeDeliveryTelemetryBucket `json:"buckets"`
}

type derivativeDeliveryTelemetryBucket struct {
	UpperBoundNanoseconds int64  `json:"upper_bound_nanoseconds"`
	Count                 uint64 `json:"count"`
	Unbounded             bool   `json:"unbounded"`
}

func registerDeliveryTelemetryRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/admin/telemetry/derivative-delivery", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		if request.URL.RawQuery != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
			writeError(writer, request, http.StatusBadRequest, "invalid_telemetry_request", "the telemetry request must be bodyless")
			return
		}
		if dependencies.DeliveryTelemetry == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "telemetry_unavailable", "delivery telemetry is not configured")
			return
		}
		writeJSON(writer, http.StatusOK, projectDerivativeDeliveryTelemetry(dependencies.DeliveryTelemetry.Snapshot(), dependencies.DerivativeCache))
	})
}

func projectDerivativeDeliveryTelemetry(snapshot deliverytelemetry.Snapshot, cache *derivativecache.Cache) derivativeDeliveryTelemetryResponse {
	cohorts := make([]derivativeDeliveryTelemetryCohort, 0, len(snapshot.Cohorts))
	for _, cohort := range snapshot.Cohorts {
		cohorts = append(cohorts, derivativeDeliveryTelemetryCohort{
			Recipe:             cohort.Recipe,
			Format:             cohort.Format,
			Range:              cohort.Range,
			Source:             cohort.Source,
			SuccessCount:       cohort.SuccessCount,
			OpenFailureCount:   cohort.OpenFailureCount,
			StreamFailureCount: cohort.StreamFailureCount,
			BytesWritten:       cohort.BytesWritten,
			Authorization:      projectDerivativeDeliveryTelemetryHistogram(cohort.Authorization),
			CacheLookup:        projectDerivativeDeliveryTelemetryHistogram(cohort.CacheLookup),
			SourceOpen:         projectDerivativeDeliveryTelemetryHistogram(cohort.SourceOpen),
			SourceRead:         projectDerivativeDeliveryTelemetryHistogram(cohort.SourceRead),
			Stream:             projectDerivativeDeliveryTelemetryHistogram(cohort.Stream),
			Total:              projectDerivativeDeliveryTelemetryHistogram(cohort.Total),
		})
	}
	return derivativeDeliveryTelemetryResponse{
		Window:  derivativeDeliveryTelemetryWindow{StartedAt: snapshot.StartedAt, SnapshotAt: snapshot.SnapshotAt},
		Cohorts: cohorts,
		Cache:   projectDerivativeCache(cache),
	}
}

func projectDerivativeCache(cache *derivativecache.Cache) derivativeCacheProjection {
	stats := cache.Stats()
	return derivativeCacheProjection{
		Enabled: stats.Enabled, Capacity: stats.Capacity, MaxEntry: stats.MaxEntry,
		Hits: stats.Hits, Misses: stats.Misses, FillStarted: stats.FillStarted,
		FillCommitted: stats.FillCommitted, FillAborted: stats.FillAborted, FillRejected: stats.FillRejected,
		Evictions: stats.Evictions, ResidentBytes: stats.ResidentBytes, Entries: stats.Entries,
		OrdinaryBytes: stats.OrdinaryBytes, OrdinaryEntries: stats.OrdinaryEntries,
		CurationSmallBytes: stats.CurationSmallBytes, CurationSmallEntries: stats.CurationSmallEntries,
		CurationLightboxBytes: stats.CurationLightboxBytes, CurationLightboxEntries: stats.CurationLightboxEntries,
		CurationSmallTarget: stats.CurationSmallTarget, CurationLightboxTarget: stats.CurationLightboxTarget,
		ReservedBytes: stats.ReservedBytes, ReservedOrdinaryBytes: stats.ReservedOrdinaryBytes,
		ReservedCurationSmallBytes:    stats.ReservedCurationSmallBytes,
		ReservedCurationLightboxBytes: stats.ReservedCurationLightboxBytes,
		InFlightFills:                 stats.InFlightFills,
	}
}

func projectDerivativeDeliveryTelemetryHistogram(histogram deliverytelemetry.Histogram) derivativeDeliveryTelemetryHistogram {
	buckets := make([]derivativeDeliveryTelemetryBucket, 0, len(histogram.Buckets))
	for _, bucket := range histogram.Buckets {
		buckets = append(buckets, derivativeDeliveryTelemetryBucket{
			UpperBoundNanoseconds: int64(bucket.UpperBound),
			Count:                 bucket.Count,
			Unbounded:             bucket.Unbounded,
		})
	}
	return derivativeDeliveryTelemetryHistogram{
		Count: histogram.Count, SumNanoseconds: histogram.SumNanoseconds, Buckets: buckets,
	}
}

type derivativeDeliveryTelemetryReader struct {
	reader  io.Reader
	elapsed time.Duration
}

func (reader *derivativeDeliveryTelemetryReader) Read(buffer []byte) (int, error) {
	started := time.Now()
	read, err := reader.reader.Read(buffer)
	reader.elapsed += time.Since(started)
	return read, err
}

type derivativeDeliveryTelemetryWriter struct {
	http.ResponseWriter
	accepted int64
}

// Unwrap lets http.ResponseController reach the connection.
func (writer *derivativeDeliveryTelemetryWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func (writer *derivativeDeliveryTelemetryWriter) Write(buffer []byte) (int, error) {
	written, err := writer.ResponseWriter.Write(buffer)
	if written > 0 {
		writer.accepted += int64(written)
	}
	return written, err
}

// ReadFrom preserves the underlying writer's optimized path where it has one.
// The fallback is intentionally manual: calling io.Copy with this wrapper
// would rediscover ReadFrom and recurse forever.
func (writer *derivativeDeliveryTelemetryWriter) ReadFrom(reader io.Reader) (int64, error) {
	if readerFrom, ok := writer.ResponseWriter.(io.ReaderFrom); ok {
		written, err := readerFrom.ReadFrom(reader)
		if written > 0 {
			writer.accepted += written
		}
		return written, err
	}

	buffer := make([]byte, deliveryTelemetryCopyBufferSize)
	var total int64
	for {
		read, readErr := reader.Read(buffer)
		if read > 0 {
			if read > len(buffer) {
				return total, io.ErrShortBuffer
			}
			written, writeErr := writer.Write(buffer[:read])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
			if written != read {
				return total, io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			return total, readErr
		}
	}
}

func observeDerivativeDeliverySuccess(registry *deliverytelemetry.Registry, telemetry catalog.DeliveryTelemetry,
	requestedRange bool, readerDuration, streamDuration, totalDuration time.Duration, bytesWritten int64) {
	if registry == nil {
		return
	}
	source := telemetry.Source
	if source == "" {
		source = deliverytelemetry.SourcePersistentStore
	}
	registry.Observe(deliverytelemetry.Observation{
		Recipe: telemetry.Recipe, Format: telemetry.Format,
		Range: deliveryTelemetryRange(requestedRange), Source: source,
		Outcome:       deliverytelemetry.OutcomeSuccess,
		Authorization: telemetry.AuthorizationDuration,
		CacheLookup:   telemetry.CacheLookupDuration, CacheLookupObserved: telemetry.CacheLookupObserved,
		SourceOpen: telemetry.SourceOpenDuration, SourceOpenObserved: telemetry.SourceOpenObserved,
		SourceRead: readerDuration, SourceReadObserved: true,
		Stream: streamDuration, Total: totalDuration,
		BytesWritten: bytesWritten,
	})
}

func observeDerivativeDeliveryFailure(registry *deliverytelemetry.Registry, telemetry catalog.DeliveryTelemetry,
	requestedRange bool, outcome string) {
	if registry == nil {
		return
	}
	source := telemetry.Source
	if source == "" {
		source = deliverytelemetry.SourcePersistentStore
	}
	registry.Observe(deliverytelemetry.Observation{
		Recipe: telemetry.Recipe, Format: telemetry.Format,
		Range: deliveryTelemetryRange(requestedRange), Source: source,
		Outcome:       outcome,
		Authorization: telemetry.AuthorizationDuration,
		CacheLookup:   telemetry.CacheLookupDuration, CacheLookupObserved: telemetry.CacheLookupObserved,
		SourceOpen: telemetry.SourceOpenDuration, SourceOpenObserved: telemetry.SourceOpenObserved,
	})
}

func deliveryTelemetryRange(requested bool) string {
	if requested {
		return deliverytelemetry.RangeRange
	}
	return deliverytelemetry.RangeFull
}
