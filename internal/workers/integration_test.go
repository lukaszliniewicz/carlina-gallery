//go:build integration

package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestMediaWorkerCommitsInspectionLocationAndJobAtomically(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatalf("catalog.New() error = %v", err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatalf("jobs.New() error = %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	sentinel := enqueueMediaSentinel(t, ctx, pool, jobRepository, suffix)
	storeKey := "worker.originals." + suffix
	previewStoreKey := "worker.previews." + suffix
	bootstrap, err := bootstrapWorkerLibraryFixture(ctx, pool, "worker.library."+suffix, "Media worker integration", storeKey, previewStoreKey)
	if err != nil {
		t.Fatalf("insert worker library fixture: %v", err)
	}
	var viewerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, 'Gallery integration viewer', 'user')
		RETURNING user_id::text
	`, "viewer."+suffix).Scan(&viewerID); err != nil {
		t.Fatalf("create gallery integration viewer: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships
			(library_id, user_id, role, state, location_precision, membership_revision, created_by)
		VALUES ($1::uuid, $2::uuid, 'viewer', 'active', 'exact', 1, $2::uuid)
	`, bootstrap.Library.ID, viewerID); err != nil {
		t.Fatalf("create gallery integration membership: %v", err)
	}
	localStore, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatalf("storage.NewLocalStore() error = %v", err)
	}
	previewStore, err := storage.NewLocalStore(previewStoreKey, filepath.Join(t.TempDir(), "previews"))
	if err != nil {
		t.Fatalf("storage.NewLocalStore(previews) error = %v", err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepository, localStore)
	if err != nil {
		t.Fatalf("catalog.NewIngestor() error = %v", err)
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("testmedia.InspectionJPEG() error = %v", err)
	}
	ingest, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		MaximumBytes: 1 << 20,
		LibraryID:    bootstrap.Library.ID, IdempotencyKey: "worker:" + suffix + ":success",
		Filename: "inspection.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(fixture))
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	prioritizeFixtureMediaJob(t, ctx, pool, ingest.JobID)
	capturedLocal := time.Date(2026, 8, 4, 12, 34, 56, 125_000_000, time.UTC)
	capturedAt := time.Date(2026, 8, 4, 10, 34, 56, 125_000_000, time.UTC)
	offset := int16(120)
	altitude, direction, accuracy := 250.3, 123.4, 3.5
	inspector := fixedInspector{sourceFormat: imageformat.FormatJPEG, result: media.Inspection{
		Version:     media.InspectionVersion,
		SourceWidth: 24, SourceHeight: 16, Width: 16, Height: 24, Orientation: 6,
		CapturedAt: &capturedAt, CapturedLocal: &capturedLocal, CapturedOffsetMinutes: &offset,
		Warnings: []string{"test_warning"},
		Location: &media.Location{
			Latitude: 50.05833333333333, Longitude: 19.9375,
			AltitudeMeters: &altitude, DirectionDeg: &direction, AccuracyMeters: &accuracy,
		},
	}}
	worker, err := NewMedia(catalogRepository, jobRepository, []storage.ObjectStore{localStore, previewStore}, inspector,
		MediaOptions{WorkerID: "worker-integration-" + suffix, JobTimeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("NewMedia() error = %v", err)
	}
	summary, err := worker.RunOnce(ctx, 1)
	if err != nil || summary.Claimed != 1 || summary.Succeeded != 1 {
		t.Fatalf("RunOnce() = %+v, %v", summary, err)
	}
	assertMediaSentinelUnchanged(t, ctx, pool, sentinel.ID)
	discardPreviewJobs(t, pool)

	var revisionState, inspectionVersion string
	var sourceWidth, sourceHeight, width, height, orientation int
	var storedCapturedAt time.Time
	var storedCapturedLocal time.Time
	var storedOffset int16
	var warnings []string
	if err := pool.QueryRow(ctx, `
		SELECT state, source_width, source_height, width, height, orientation,
			captured_at, captured_local, captured_offset_minutes,
			inspection_version, inspection_warnings
		FROM carlina.asset_revisions WHERE revision_id = $1::uuid
	`, ingest.RevisionID).Scan(
		&revisionState, &sourceWidth, &sourceHeight, &width, &height, &orientation,
		&storedCapturedAt, &storedCapturedLocal, &storedOffset, &inspectionVersion, &warnings,
	); err != nil {
		t.Fatalf("read completed revision: %v", err)
	}
	if revisionState != "ready" || sourceWidth != 24 || sourceHeight != 16 || width != 16 || height != 24 ||
		orientation != 6 || inspectionVersion != media.InspectionVersion || storedOffset != 120 ||
		!storedCapturedAt.Equal(capturedAt) || !storedCapturedLocal.Equal(capturedLocal) ||
		len(warnings) != 1 || warnings[0] != "test_warning" {
		t.Fatalf("revision facts state=%s source=%dx%d display=%dx%d orientation=%d captured=%v/%v offset=%d version=%s warnings=%v",
			revisionState, sourceWidth, sourceHeight, width, height, orientation,
			storedCapturedAt, storedCapturedLocal, storedOffset, inspectionVersion, warnings)
	}
	var sourceLongitude, sourceLatitude float64
	if err := pool.QueryRow(ctx, `
		SELECT ST_X(point), ST_Y(point)
		FROM carlina.asset_revision_location_facts WHERE revision_id = $1::uuid
	`, ingest.RevisionID).Scan(&sourceLongitude, &sourceLatitude); err != nil {
		t.Fatalf("read immutable normalized location fact: %v", err)
	}
	if !near(sourceLatitude, 50.05833333333333) || !near(sourceLongitude, 19.9375) {
		t.Fatalf("immutable location fact = %f,%f", sourceLatitude, sourceLongitude)
	}
	var longitude, latitude float64
	var normalizedPointOnly bool
	if err := pool.QueryRow(ctx, `
		SELECT ST_X(point), ST_Y(point),
			altitude_m IS NULL AND direction_deg IS NULL AND accuracy_m IS NULL
		FROM carlina.asset_locations WHERE revision_id = $1::uuid
	`, ingest.RevisionID).Scan(&longitude, &latitude, &normalizedPointOnly); err != nil {
		t.Fatalf("read normalized location: %v", err)
	}
	if !near(latitude, 50.05833333333333) || !near(longitude, 19.9375) || !normalizedPointOnly {
		t.Fatalf("effective location = %f,%f normalized_point_only=%v", latitude, longitude, normalizedPointOnly)
	}
	var jobState, resultDocument string
	if err := pool.QueryRow(ctx, `
		SELECT state, result::text FROM carlina.jobs WHERE job_id = $1::uuid
	`, ingest.JobID).Scan(&jobState, &resultDocument); err != nil {
		t.Fatalf("read completed job: %v", err)
	}
	if jobState != "succeeded" || strings.Contains(resultDocument, "latitude") || strings.Contains(resultDocument, "19.9375") {
		t.Fatalf("job state=%s result=%s", jobState, resultDocument)
	}
	browserCatalog, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{localStore, previewStore})
	if err != nil {
		t.Fatalf("catalog.NewBrowserCatalog() error = %v", err)
	}
	originalDelivery, err := browserCatalog.OpenOriginal(ctx, viewerID, ingest.AssetID,
		catalog.ByteRange{Present: true, Start: 5, End: -1, Suffix: true})
	if err != nil {
		t.Fatalf("OpenOriginal() error = %v", err)
	}
	originalBytes, readErr := io.ReadAll(originalDelivery.Reader)
	closeErr := originalDelivery.Reader.Close()
	if readErr != nil || closeErr != nil || !originalDelivery.Original || len(originalBytes) != 5 {
		t.Fatalf("original delivery = %+v bytes=%d read=%v close=%v",
			originalDelivery, len(originalBytes), readErr, closeErr)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.library_memberships
		SET state = 'revoked', revoked_at = clock_timestamp(),
			membership_revision = membership_revision + 1, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND user_id = $2::uuid
	`, bootstrap.Library.ID, viewerID); err != nil {
		t.Fatalf("revoke gallery integration membership: %v", err)
	}
	if _, err := browserCatalog.Timeline(ctx, viewerID, catalog.TimelineOptions{
		LibraryIDs: []string{bootstrap.Library.ID}, Limit: 10,
	}); !errors.Is(err, catalog.ErrAccessDenied) {
		t.Fatalf("Timeline(after revoke) error = %v", err)
	}
	if _, err := browserCatalog.OpenOriginal(ctx, viewerID, ingest.AssetID, catalog.ByteRange{}); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("OpenOriginal(after revoke) error = %v", err)
	}

	failureIngest, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		MaximumBytes: 1 << 20,
		LibraryID:    bootstrap.Library.ID, IdempotencyKey: "worker:" + suffix + ":failure",
		Filename: "failure.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(fixture))
	if err != nil {
		t.Fatalf("Ingest(failure) error = %v", err)
	}
	prioritizeFixtureMediaJob(t, ctx, pool, failureIngest.JobID)
	failingWorker, err := NewMedia(catalogRepository, jobRepository, []storage.ObjectStore{localStore, previewStore}, fixedInspector{
		err: &media.InspectionError{Code: "media.decode_failed", Message: "media could not be decoded completely", Retryable: false},
	}, MediaOptions{WorkerID: "worker-failure-" + suffix, JobTimeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("NewMedia(failure) error = %v", err)
	}
	failureSummary, err := failingWorker.RunOnce(ctx, 1)
	if err != nil || failureSummary.Dead != 1 {
		t.Fatalf("RunOnce(failure) = %+v, %v", failureSummary, err)
	}
	var failedRevisionState, failedCode, failedJobState string
	if err := pool.QueryRow(ctx, `
		SELECT r.state, r.inspection_error_code, j.state
		FROM carlina.asset_revisions AS r
		JOIN carlina.jobs AS j ON j.job_id = r.inspection_job_id
		WHERE r.revision_id = $1::uuid
	`, failureIngest.RevisionID).Scan(&failedRevisionState, &failedCode, &failedJobState); err != nil {
		t.Fatalf("read terminal inspection failure: %v", err)
	}
	if failedRevisionState != "failed" || failedCode != "media.decode_failed" || failedJobState != "dead" {
		t.Fatalf("terminal failure revision=%s code=%s job=%s", failedRevisionState, failedCode, failedJobState)
	}
	assertMediaSentinelUnchanged(t, ctx, pool, sentinel.ID)
}

const workerIntegrationCleanupTimeout = 5 * time.Second

// discardPreviewJobs removes the preview jobs that an inspection leaves. A worker
// would take them before the next inspection.
func discardPreviewJobs(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `DELETE FROM carlina.jobs WHERE kind = 'media.preview'`); err != nil {
		t.Fatal(err)
	}
}

func enqueueMediaSentinel(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	repository *jobs.Repository, suffix string,
) jobs.Job {
	t.Helper()
	// Keep a supported, low-priority inspection job as an unconsumed canary for
	// limited worker runs that may borrow inspection work.
	result, err := repository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.inspect", Payload: json.RawMessage(`{}`), Priority: -100,
		IdempotencyKey: "media-sentinel-" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	sentinelID := result.Job.ID
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), workerIntegrationCleanupTimeout)
		defer cancel()
		state, attempts, failures, stateErr := mediaSentinelState(cleanupContext, pool, sentinelID)
		if stateErr != nil {
			t.Errorf("read unrelated media sentinel %s before cleanup: %v", sentinelID, stateErr)
		} else if state != string(jobs.StateQueued) || attempts != 0 || failures != 0 {
			t.Errorf("unrelated media sentinel state=%s attempts=%d failures=%d, want queued/0/0",
				state, attempts, failures)
		}
		if _, cancelErr := repository.RequestCancellation(cleanupContext, sentinelID); cancelErr != nil {
			t.Errorf("cleanup unrelated media sentinel %s: %v", sentinelID, cancelErr)
		}
	})
	return result.Job
}

func prioritizeFixtureMediaJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	command, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET priority = 32767, available_at = to_timestamp(0), updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'queued'
	`, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if command.RowsAffected() != 1 {
		t.Fatalf("prioritize fixture media job updated %d rows, want 1", command.RowsAffected())
	}
}

func assertMediaSentinelUnchanged(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) {
	t.Helper()
	state, attempts, failures, err := mediaSentinelState(ctx, pool, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if state != string(jobs.StateQueued) || attempts != 0 || failures != 0 {
		t.Fatalf("unrelated media sentinel state=%s attempts=%d failures=%d, want queued/0/0", state, attempts, failures)
	}
}

func mediaSentinelState(ctx context.Context, pool *pgxpool.Pool, jobID string) (string, int32, int16, error) {
	var state string
	var attempts int32
	var failures int16
	err := pool.QueryRow(ctx, `
		SELECT state, attempt_count, failure_count FROM carlina.jobs WHERE job_id = $1::uuid
	`, jobID).Scan(&state, &attempts, &failures)
	return state, attempts, failures, err
}

type fixedInspector struct {
	result       media.Inspection
	err          error
	sourceFormat imageformat.Format
}

func (inspector fixedInspector) Inspect(_ context.Context, source media.InspectionSource) (media.Inspection, error) {
	if inspector.sourceFormat != imageformat.FormatUnknown && source.Format != inspector.sourceFormat {
		return media.Inspection{}, &media.InspectionError{
			Code: "media.source_facts", Message: "media source facts are invalid", Retryable: false,
		}
	}
	if inspector.err == nil && source.Then != nil {
		source.Then(media.Original{Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256,
			Width: inspector.result.Width, Height: inspector.result.Height, Format: source.Format})
	}
	return inspector.result, inspector.err
}

func near(first, second float64) bool {
	difference := first - second
	if difference < 0 {
		difference = -difference
	}
	return difference < 1e-9
}

// bootstrapWorkerLibraryFixture represents pre-schema-52 integration data
// while preserving the exact immutable migration binding/head shape. Worker
// tests need only local stores and a catalog library, not onboarding command
// authority, so they intentionally use the shared historical fixture helper.
type workerLibraryFixture struct {
	Library catalog.Library
}

func bootstrapWorkerLibraryFixture(
	ctx context.Context,
	pool *pgxpool.Pool,
	libraryKey, name, originalStoreKey, previewStoreKey string,
) (workerLibraryFixture, error) {
	var originalStoreID, previewStoreID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, originalStoreKey).Scan(&originalStoreID); err != nil {
		return workerLibraryFixture{}, err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, previewStoreKey).Scan(&previewStoreID); err != nil {
		return workerLibraryFixture{}, err
	}
	libraryID, err := testsupport.InsertLibrary(ctx, pool, libraryKey, name, originalStoreID, previewStoreID)
	if err != nil {
		return workerLibraryFixture{}, err
	}
	return workerLibraryFixture{Library: catalog.Library{
		ID: libraryID, Key: libraryKey, Name: name, OriginalStoreKey: originalStoreKey, PreviewStoreKey: previewStoreKey,
	}}, nil
}
