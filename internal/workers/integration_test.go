//go:build integration

package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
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
	derivativeStoreKey := "worker.derivatives." + suffix
	bootstrap, err := bootstrapWorkerLibraryFixture(ctx, pool, "worker.library."+suffix, "Media worker integration", storeKey, derivativeStoreKey)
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
	derivativeStore, err := storage.NewLocalStore(derivativeStoreKey, filepath.Join(t.TempDir(), "derivatives"))
	if err != nil {
		t.Fatalf("storage.NewLocalStore(derivatives) error = %v", err)
	}
	ingestor, err := catalog.NewIngestor(catalogRepository, localStore, 1<<20)
	if err != nil {
		t.Fatalf("catalog.NewIngestor() error = %v", err)
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatalf("testmedia.InspectionJPEG() error = %v", err)
	}
	ingest, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		LibraryID: bootstrap.Library.ID, IdempotencyKey: "worker:" + suffix + ":success",
		Filename: "inspection.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(fixture))
	if err != nil {
		t.Fatalf("Ingest() error = %v", err)
	}
	cleanupQueuedWorkerFixtureDerivativeJobs(t, pool, ingest.RevisionID)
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
	worker, err := NewMedia(catalogRepository, jobRepository, []storage.ObjectStore{localStore, derivativeStore}, inspector,
		MediaOptions{WorkerID: "worker-integration-" + suffix, JobTimeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("NewMedia() error = %v", err)
	}
	summary, err := worker.RunOnce(ctx, 1)
	if err != nil || summary.Claimed != 1 || summary.Succeeded != 1 {
		t.Fatalf("RunOnce() = %+v, %v", summary, err)
	}
	assertMediaSentinelUnchanged(t, ctx, pool, sentinel.ID)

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
	var eventTopic, eventPayload string
	if err := pool.QueryRow(ctx, `
		SELECT topic, payload::text FROM carlina.outbox
		WHERE idempotency_key = $1
	`, "media.inspect:"+ingest.JobID).Scan(&eventTopic, &eventPayload); err != nil {
		t.Fatalf("read asset-ready event: %v", err)
	}
	if eventTopic != "asset.ready" || strings.Contains(eventPayload, "latitude") || strings.Contains(eventPayload, "19.9375") {
		t.Fatalf("event topic=%s payload=%s", eventTopic, eventPayload)
	}
	var historicalOperations int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.derivative_operations WHERE revision_id = $1::uuid
	`, ingest.RevisionID).Scan(&historicalOperations); err != nil {
		t.Fatalf("count historical derivative operations: %v", err)
	}
	if historicalOperations != 0 {
		t.Fatalf("historical unvalidated binding scheduled %d derivative operations, want 0", historicalOperations)
	}
	activateCurrentWorkerPolicy(t, ctx, pool, bootstrap.Library.ID, suffix)

	derivativeWorker, err := NewMedia(catalogRepository, jobRepository,
		[]storage.ObjectStore{localStore, derivativeStore}, inspector,
		MediaOptions{
			WorkerID: "worker-derivatives-" + suffix, JobTimeout: 30 * time.Second,
			DerivativeTransformer: fixedDerivativeTransformer{sourceFormat: imageformat.FormatJPEG}, MaximumDerivativeBytes: 1 << 20,
		})
	if err != nil {
		t.Fatalf("NewMedia(derivatives) error = %v", err)
	}
	browserCatalog, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{localStore, derivativeStore})
	if err != nil {
		t.Fatalf("catalog.NewBrowserCatalog() error = %v", err)
	}
	// These explicit requests exercise ordinary derivative execution under the
	// current policy; the historical fixture binding above remains non-executable.
	for _, recipe := range []string{"catalogue", "dense", "tile"} {
		queued, requestErr := browserCatalog.RequestDerivatives(ctx, viewerID, ingest.AssetID, catalog.DerivativeRequest{
			Recipe: recipe, Formats: []string{"jpeg"},
		})
		if requestErr != nil || !queued.Created || len(queued.Items) != 1 ||
			queued.Items[0].State != "queued" || queued.Items[0].Derivative != nil {
			t.Fatalf("RequestDerivatives(%s) = %+v, %v", recipe, queued, requestErr)
		}
	}
	prioritizeFixtureDerivativeJobs(t, ctx, pool, ingest.RevisionID, 3)
	derivativeSummary, err := derivativeWorker.RunOnce(ctx, 3)
	if err != nil || derivativeSummary.Claimed != 3 || derivativeSummary.Succeeded != 3 {
		t.Fatalf("RunOnce(derivatives) = %+v, %v", derivativeSummary, err)
	}
	var readyDerivatives, derivativeBlobs, derivativeEvents int
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE derivative.blob_id IS NOT NULL),
			count(DISTINCT blob.blob_id),
			count(DISTINCT event.event_id)
		FROM carlina.derivatives AS derivative
		LEFT JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id AND blob.purpose = 'derivative'
		LEFT JOIN carlina.outbox AS event
		  ON event.aggregate_id = derivative.derivative_id::text
		 AND event.topic = 'derivative.ready'
		WHERE derivative.revision_id = $1::uuid
	`, ingest.RevisionID).Scan(&readyDerivatives, &derivativeBlobs, &derivativeEvents); err != nil {
		t.Fatalf("read completed derivatives: %v", err)
	}
	if readyDerivatives != 3 || derivativeBlobs != 3 || derivativeEvents != 3 {
		t.Fatalf("derivative effects ready=%d blobs=%d events=%d", readyDerivatives, derivativeBlobs, derivativeEvents)
	}
	var invalidDerivativeFacts int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		WHERE derivative.revision_id = $1::uuid
		  AND (job.state <> 'succeeded' OR derivative.encoder <> 'fixture'
		       OR derivative.color_profile_sha256 <> repeat('b', 64))
	`, ingest.RevisionID).Scan(&invalidDerivativeFacts); err != nil {
		t.Fatalf("validate derivative facts: %v", err)
	}
	if invalidDerivativeFacts != 0 {
		t.Fatalf("invalid completed derivative facts = %d", invalidDerivativeFacts)
	}
	page, err := browserCatalog.Timeline(ctx, viewerID, catalog.TimelineOptions{
		LibraryIDs: []string{bootstrap.Library.ID}, Limit: 10,
	})
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != ingest.AssetID ||
		len(page.Items[0].Derivatives) != 3 {
		t.Fatalf("Timeline() = %+v, %v", page, err)
	}
	for _, format := range []string{"jxl", "avif", "jpeg"} {
		requested, requestErr := browserCatalog.RequestDerivatives(ctx, viewerID, ingest.AssetID, catalog.DerivativeRequest{
			Recipe: "lightbox", Formats: []string{format}, ClientNegotiationVersion: derivativepolicy.Version,
		})
		if requestErr != nil || !requested.Created || len(requested.Items) != 1 || requested.Items[0].Format != format ||
			requested.Items[0].State != "queued" || requested.Items[0].Derivative != nil {
			t.Fatalf("RequestDerivatives(lightbox %s) = %+v, %v", format, requested, requestErr)
		}
	}
	prioritizeFixtureDerivativeJobs(t, ctx, pool, ingest.RevisionID, 3)
	lazySummary, err := derivativeWorker.RunOnce(ctx, 3)
	if err != nil || lazySummary.Claimed != 3 || lazySummary.Succeeded != 3 {
		t.Fatalf("RunOnce(lazy derivatives) = %+v, %v", lazySummary, err)
	}
	for _, format := range []string{"jxl", "avif", "jpeg"} {
		replayed, replayErr := browserCatalog.RequestDerivatives(ctx, viewerID, ingest.AssetID, catalog.DerivativeRequest{
			Recipe: "lightbox", Formats: []string{format}, ClientNegotiationVersion: derivativepolicy.Version,
		})
		if replayErr != nil || replayed.Created || len(replayed.Items) != 1 || replayed.Items[0].Format != format ||
			replayed.Items[0].State != "ready" || replayed.Items[0].Derivative == nil ||
			replayed.Items[0].Derivative.Recipe != "lightbox" {
			t.Fatalf("RequestDerivatives(lightbox replay %s) = %+v, %v", format, replayed, replayErr)
		}
	}
	page, err = browserCatalog.Timeline(ctx, viewerID, catalog.TimelineOptions{
		LibraryIDs: []string{bootstrap.Library.ID}, Limit: 10,
	})
	if err != nil || len(page.Items) != 1 || len(page.Items[0].Derivatives) != 6 {
		t.Fatalf("Timeline(after lazy generation) = %+v, %v", page, err)
	}
	derivativeAuthorization, err := browserCatalog.AuthorizeDerivative(ctx, viewerID,
		page.Items[0].Derivatives[0].ID, catalog.ByteRange{Present: true, Start: 0, End: 3})
	if err != nil {
		t.Fatalf("AuthorizeDerivative() error = %v", err)
	}
	derivativeDelivery, err := browserCatalog.OpenDerivative(ctx, derivativeAuthorization)
	if err != nil {
		t.Fatalf("OpenDerivative() error = %v", err)
	}
	derivativeBytes, readErr := io.ReadAll(derivativeDelivery.Reader)
	closeErr := derivativeDelivery.Reader.Close()
	if readErr != nil || closeErr != nil || derivativeDelivery.Offset != 0 ||
		derivativeDelivery.Length != 4 || len(derivativeBytes) != 4 {
		t.Fatalf("derivative delivery = %+v bytes=%d read=%v close=%v",
			derivativeDelivery, len(derivativeBytes), readErr, closeErr)
	}
	originalDelivery, err := browserCatalog.OpenOriginal(ctx, viewerID, ingest.AssetID,
		catalog.ByteRange{Present: true, Start: 5, End: -1, Suffix: true})
	if err != nil {
		t.Fatalf("OpenOriginal() error = %v", err)
	}
	originalBytes, readErr := io.ReadAll(originalDelivery.Reader)
	closeErr = originalDelivery.Reader.Close()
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
	if authorization, err := browserCatalog.AuthorizeDerivative(ctx, viewerID,
		page.Items[0].Derivatives[0].ID, catalog.ByteRange{}); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("AuthorizeDerivative(after revoke) error = %v", err)
	} else if _, err := browserCatalog.OpenDerivative(ctx, authorization); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("OpenDerivative(after revoke) error = %v", err)
	}

	failureIngest, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		LibraryID: bootstrap.Library.ID, IdempotencyKey: "worker:" + suffix + ":failure",
		Filename: "failure.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(fixture))
	if err != nil {
		t.Fatalf("Ingest(failure) error = %v", err)
	}
	prioritizeFixtureMediaJob(t, ctx, pool, failureIngest.JobID)
	failingWorker, err := NewMedia(catalogRepository, jobRepository, []storage.ObjectStore{localStore, derivativeStore}, fixedInspector{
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

func TestMediaWorkerCancelsDerivativeAfterSourceAuthorityLoss(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	sentinel := enqueueMediaSentinel(t, ctx, pool, jobRepository, suffix)
	originalStoreKey := "worker.authority.originals." + suffix
	derivativeStoreKey := "worker.authority.derivatives." + suffix
	bootstrap, err := bootstrapWorkerLibraryFixture(ctx, pool, "worker.authority."+suffix, "Worker source authority", originalStoreKey, derivativeStoreKey)
	if err != nil {
		t.Fatal(err)
	}
	var viewerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, 'Worker authority viewer') RETURNING user_id::text
	`, "worker.authority.viewer."+suffix).Scan(&viewerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid)
	`, bootstrap.Library.ID, viewerID); err != nil {
		t.Fatal(err)
	}
	originalStore, err := storage.NewLocalStore(originalStoreKey, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatal(err)
	}
	derivativeStore, err := storage.NewLocalStore(derivativeStoreKey, filepath.Join(t.TempDir(), "derivatives"))
	if err != nil {
		t.Fatal(err)
	}
	ingestor, err := catalog.NewIngestor(repository, originalStore, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := testmedia.InspectionJPEG()
	if err != nil {
		t.Fatal(err)
	}
	ingest, err := ingestor.Ingest(ctx, catalog.UploadRequest{
		LibraryID: bootstrap.Library.ID, IdempotencyKey: "worker-authority-" + suffix,
		Filename: "authority.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	cleanupQueuedWorkerFixtureDerivativeJobs(t, pool, ingest.RevisionID)
	prioritizeFixtureMediaJob(t, ctx, pool, ingest.JobID)
	inspectionWorker, err := NewMedia(repository, jobRepository, []storage.ObjectStore{originalStore, derivativeStore}, fixedInspector{
		result: media.Inspection{
			Version: media.InspectionVersion, SourceWidth: 24, SourceHeight: 16,
			Width: 16, Height: 24, Orientation: 6, Warnings: []string{},
		},
	}, MediaOptions{WorkerID: "worker-authority-inspection", JobTimeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if summary, err := inspectionWorker.RunOnce(ctx, 1); err != nil || summary.Succeeded != 1 {
		t.Fatalf("RunOnce(inspection) = %+v, %v", summary, err)
	}
	assertMediaSentinelUnchanged(t, ctx, pool, sentinel.ID)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET state = 'cancelled', cancel_requested_at = clock_timestamp(),
			finished_at = clock_timestamp(), updated_at = clock_timestamp()
		FROM carlina.derivatives AS derivative
		WHERE derivative.job_id = job.job_id AND derivative.revision_id = $1::uuid
		  AND job.state = 'queued'
	`, ingest.RevisionID); err != nil {
		t.Fatal(err)
	}
	authority := attachWorkerSourceAuthority(t, ctx, pool, bootstrap.Library.ID, ingest.AssetID, suffix)
	activateCurrentWorkerPolicy(t, ctx, pool, bootstrap.Library.ID, suffix)
	browser, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{originalStore, derivativeStore})
	if err != nil {
		t.Fatal(err)
	}
	request := catalog.DerivativeRequest{Recipe: "lightbox", Formats: []string{"jpeg"}}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid
	`, authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	// RequestDerivatives itself must refuse while authority is revoked.
	if _, err := browser.RequestDerivatives(ctx, viewerID, ingest.AssetID, request); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("RequestDerivatives(revoked) error = %v, want ErrNotFound", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_grants SET state = 'active', revoked_at = NULL
		WHERE source_grant_id = $1::uuid
	`, authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	requested, err := browser.RequestDerivatives(ctx, viewerID, ingest.AssetID, request)
	if err != nil || !requested.Created || len(requested.Items) != 1 || requested.Items[0].State != "queued" {
		t.Fatalf("RequestDerivatives(live) = %+v, %v", requested, err)
	}
	prioritizeFixtureDerivativeJobs(t, ctx, pool, ingest.RevisionID, 1)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid
	`, authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	loadWorker, err := NewMedia(repository, jobRepository, []storage.ObjectStore{originalStore, derivativeStore}, fixedInspector{}, MediaOptions{
		WorkerID: "worker-authority-load", JobTimeout: 30 * time.Second, DerivativeTransformer: fixedDerivativeTransformer{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary, err := loadWorker.RunOnce(ctx, 1); err != nil || summary.Cancelled != 1 || summary.Dead != 0 || summary.UnreferencedDerivativeArtifacts != 0 {
		t.Fatalf("RunOnce(authority loss at load) = %+v, %v", summary, err)
	}
	assertLatestWorkerDerivativeUnpublished(t, ctx, pool, ingest.RevisionID, "lightbox", "jpeg")

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_grants SET state = 'active', revoked_at = NULL
		WHERE source_grant_id = $1::uuid
	`, authority.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	requested, err = browser.RequestDerivatives(ctx, viewerID, ingest.AssetID, request)
	if err != nil || !requested.Created || len(requested.Items) != 1 || requested.Items[0].State != "queued" {
		t.Fatalf("RequestDerivatives(reauthorized) = %+v, %v", requested, err)
	}
	prioritizeFixtureDerivativeJobs(t, ctx, pool, ingest.RevisionID, 1)
	publicationWorker, err := NewMedia(repository, jobRepository, []storage.ObjectStore{originalStore, derivativeStore}, fixedInspector{}, MediaOptions{
		WorkerID: "worker-authority-publication", JobTimeout: 30 * time.Second,
		DerivativeTransformer: revokingDerivativeTransformer{revoke: func() error {
			_, revokeErr := pool.Exec(ctx, `
				UPDATE carlina.source_grants SET state = 'revoked', revoked_at = clock_timestamp()
				WHERE source_grant_id = $1::uuid
			`, authority.SourceGrantID)
			return revokeErr
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary, err := publicationWorker.RunOnce(ctx, 1); err != nil || summary.Cancelled != 1 || summary.Dead != 0 || summary.UnreferencedDerivativeArtifacts != 1 {
		t.Fatalf("RunOnce(authority loss at publication) = %+v, %v", summary, err)
	}
	assertLatestWorkerDerivativeUnpublished(t, ctx, pool, ingest.RevisionID, "lightbox", "jpeg")
	assertMediaSentinelUnchanged(t, ctx, pool, sentinel.ID)
}

type workerSourceAuthority struct {
	SourceGrantID string
}

func activateCurrentWorkerPolicy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, suffix string) {
	t.Helper()
	if _, err := testsupport.EnsureSchema54Runtime(ctx, pool, "worker-policy-"+suffix); err != nil {
		t.Fatalf("ensure executable media runtime: %v", err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, 'Worker policy owner', 'user')
		RETURNING user_id::text
	`, "worker.policy.owner."+suffix).Scan(&userID); err != nil {
		t.Fatalf("create worker policy owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships
			(library_id, user_id, role, state, location_precision, membership_revision, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', 'active', 'exact', 1, $2::uuid)
	`, libraryID, userID); err != nil {
		t.Fatalf("create worker policy owner membership: %v", err)
	}
	csrfDigest := sha256.Sum256([]byte("worker-policy-csrf-" + suffix))
	csrfHash := hex.EncodeToString(csrfDigest[:])
	tokenDigest := sha256.Sum256([]byte("worker-policy-token-" + suffix))
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, $2, $3, auth_revision,
			clock_timestamp() + interval '1 hour', clock_timestamp() + interval '2 hours'
		FROM carlina.users WHERE user_id = $1::uuid
		RETURNING session_id::text
	`, userID, hex.EncodeToString(tokenDigest[:]), csrfHash).Scan(&sessionID); err != nil {
		t.Fatalf("create worker policy owner session: %v", err)
	}
	repository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatalf("create derivative policy repository: %v", err)
	}
	status, err := repository.Activate(ctx, derivativepolicy.Actor{
		UserID: userID, SessionID: sessionID, CSRFHash: csrfHash,
		RequestID: "worker-policy-activate-" + suffix,
	}, derivativepolicy.ActivationInput{
		LibraryID: libraryID, ExpectedGeneration: 1,
		Selection: derivativepolicy.Selection{
			Mode: derivativepolicy.SelectionAdvanced, PreferredFormat: derivativepolicy.FormatJPEG,
			JPEGCompatibility: derivativepolicy.JPEGCatalogue,
			FallbackFormats:   []derivativepolicy.OutputFormat{derivativepolicy.FormatJXL, derivativepolicy.FormatAVIF},
			Quality:           derivativepolicy.QualityBalanced,
		},
		IdempotencyKey: "worker-policy-idempotency-" + suffix,
	})
	if err != nil {
		t.Fatalf("activate current worker derivative policy: %v", err)
	}
	if status.State != derivativepolicy.StateActive || status.Generation != 2 || status.Selection == nil ||
		status.Selection.Mode != derivativepolicy.SelectionAdvanced ||
		status.Selection.PreferredFormat != derivativepolicy.FormatJPEG ||
		status.Selection.JPEGCompatibility != derivativepolicy.JPEGCatalogue ||
		len(status.Selection.FallbackFormats) != 2 ||
		status.Selection.FallbackFormats[0] != derivativepolicy.FormatJXL ||
		status.Selection.FallbackFormats[1] != derivativepolicy.FormatAVIF ||
		status.Selection.Quality != derivativepolicy.QualityBalanced {
		t.Fatalf("activated worker derivative policy = %+v", status)
	}
}

const workerIntegrationCredentialKeyID = "worker-test-key"

func attachWorkerSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, assetID, suffix string,
) workerSourceAuthority {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureWorkerCredentialAuthority(t, ctx, transaction)
	result := workerSourceAuthority{}
	var sourceOwnerID, connectorAccountID, scanID, sourceObjectID string
	var revisionID, blobID, inspectionJobID, materializationJobID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, 'Worker source owner') RETURNING user_id::text
	`, "worker.authority.owner."+suffix).Scan(&sourceOwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)
	`, libraryID, sourceOwnerID); err != nil {
		t.Fatal(err)
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, "https://cloud.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (user_id, provider, server_url, origin_revision_id, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.test', $2::uuid, $3, $3)
		RETURNING connector_account_id::text
	`, sourceOwnerID, originRevisionID, "worker-authority-"+suffix).Scan(&connectorAccountID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
	`, connectorAccountID, workerIntegrationCredentialKeyID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text
	`, connectorAccountID, libraryID).Scan(&result.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			pending_paths, started_by, state, completed_at
		) VALUES ($1::uuid, 1, $1::uuid, 1, ARRAY[]::text[], $2::uuid, 'completed', clock_timestamp())
		RETURNING scan_id::text
	`, result.SourceGrantID, sourceOwnerID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_grant_id, source_binding_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, media_type, etag, content_length, seen_scan_id
		) VALUES (
			$1::uuid, $1::uuid, $2::uuid, $3::uuid, $4, 'fileid', '/Photos/authority.jpg', 'authority.jpg',
			false, 'image/jpeg', '"worker-v1"', 128, $5::uuid
		) RETURNING source_object_id::text
	`, result.SourceGrantID, connectorAccountID, libraryID, "worker-source-"+suffix, scanID).Scan(&sourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_grant_id, source_binding_id, connector_account_id, library_id, asset_id
		) VALUES ($1::uuid, $2::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)
	`, sourceObjectID, result.SourceGrantID, connectorAccountID, libraryID, assetID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.blob_id::text,
			revision.inspection_job_id::text
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		WHERE asset.asset_id = $1::uuid
	`, assetID).Scan(&revisionID, &blobID, &inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
		VALUES ('source', 'source.materialize', 'succeeded', '{}'::jsonb, clock_timestamp())
		RETURNING job_id::text
	`).Scan(&materializationJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length,
			source_media_type, state, cache_blob_id, revision_id,
			inspection_job_id, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, source_name, source_modified_at,
			completed_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid,
			$5::uuid, '"worker-v1"', 128,
			'image/jpeg', 'cached', $6::uuid, $7::uuid,
			$8::uuid,
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),
			(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),
			(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),
			clock_timestamp()
		)
	`, sourceObjectID, assetID, libraryID, sourceOwnerID, materializationJobID,
		blobID, revisionID, inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupWorkerSourceCredentials(t, pool, connectorAccountID)
	return result
}

func ensureWorkerCredentialAuthority(t *testing.T, ctx context.Context, transaction pgx.Tx) {
	t.Helper()
	var generation int64
	var activeKeyID *string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&generation, &activeKeyID); err != nil {
		t.Fatal(err)
	}
	switch {
	case generation == 0 && activeKeyID == nil:
		result, err := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton`, workerIntegrationCredentialKeyID)
		if err != nil {
			t.Fatal(err)
		}
		if result.RowsAffected() != 1 {
			t.Fatalf("initialize worker test credential authority affected %d rows, want 1", result.RowsAffected())
		}
	case generation == 1 && activeKeyID != nil && *activeKeyID == workerIntegrationCredentialKeyID:
	default:
		t.Fatalf("unexpected worker test credential authority state: generation=%d key-present=%t", generation, activeKeyID != nil)
	}
	var initializedGeneration int64
	var initializedKeyID string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton`).Scan(&initializedGeneration, &initializedKeyID); err != nil {
		t.Fatal(err)
	}
	if initializedGeneration != 1 || initializedKeyID != workerIntegrationCredentialKeyID {
		t.Fatalf("worker test credential authority was not initialized at generation one with the configured key")
	}
}

func cleanupWorkerSourceCredentials(t *testing.T, pool *pgxpool.Pool, connectorAccountID string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), workerIntegrationCleanupTimeout)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			DELETE FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid`, connectorAccountID); err != nil {
			t.Errorf("cleanup worker source credentials: %v", err)
		}
	})
}

func assertLatestWorkerDerivativeUnpublished(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	revisionID, recipeKey, formatKey string,
) {
	t.Helper()
	var state string
	var hasBlob bool
	var eventCount int
	var failureCount int16
	if err := pool.QueryRow(ctx, `
		SELECT job.state, derivative.blob_id IS NOT NULL,
			count(event.event_id), job.failure_count
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		LEFT JOIN carlina.outbox AS event
		  ON event.aggregate_id = derivative.derivative_id::text AND event.topic = 'derivative.ready'
		WHERE derivative.revision_id = $1::uuid AND recipe.recipe_key = $2 AND format.format_key = $3
		GROUP BY derivative.derivative_id, job.state, derivative.blob_id, job.failure_count
		ORDER BY derivative.generation DESC LIMIT 1
	`, revisionID, recipeKey, formatKey).Scan(&state, &hasBlob, &eventCount, &failureCount); err != nil {
		t.Fatal(err)
	}
	if state != string(jobs.StateCancelled) || hasBlob || eventCount != 0 || failureCount != 0 {
		t.Fatalf("latest derivative state=%s blob=%t events=%d failure_count=%d, want cancelled/unpublished/no-dead-letter",
			state, hasBlob, eventCount, failureCount)
	}
}

const workerIntegrationCleanupTimeout = 5 * time.Second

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

// cleanupQueuedWorkerFixtureDerivativeJobs cancels only jobs belonging to the
// supplied test revision. A zero affected-row count is expected after a fully
// successful worker run.
func cleanupQueuedWorkerFixtureDerivativeJobs(t *testing.T, pool *pgxpool.Pool, revisionIDs ...string) {
	t.Helper()
	ownedRevisionIDs := append([]string(nil), revisionIDs...)
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), workerIntegrationCleanupTimeout)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			UPDATE carlina.jobs AS job
			SET state = 'cancelled', cancel_requested_at = clock_timestamp(),
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			FROM carlina.derivatives AS derivative
			WHERE derivative.job_id = job.job_id
			  AND derivative.revision_id = ANY($1::uuid[])
			  AND job.queue = 'media' AND job.kind = 'media.derivative'
			  AND job.state = 'queued'
		`, ownedRevisionIDs); err != nil {
			t.Errorf("cleanup queued worker fixture derivative jobs: %v", err)
		}
	})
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

func prioritizeFixtureDerivativeJobs(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	revisionID string, want int64,
) {
	t.Helper()
	command, err := pool.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET priority = 32767, available_at = to_timestamp(0), updated_at = clock_timestamp()
		FROM carlina.derivatives AS derivative
		WHERE derivative.job_id = job.job_id AND derivative.revision_id = $1::uuid
		  AND job.state = 'queued'
	`, revisionID)
	if err != nil {
		t.Fatal(err)
	}
	if command.RowsAffected() != want {
		t.Fatalf("prioritize fixture derivative jobs updated %d rows, want %d", command.RowsAffected(), want)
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

type revokingDerivativeTransformer struct {
	revoke func() error
}

func (transformer revokingDerivativeTransformer) BeginBatch(_ context.Context, source media.DerivativeSource, _ []media.DerivativeBatchTarget) (media.DerivativeBatch, error) {
	return workerTestDerivativeBatch{source: source, transformer: transformer}, nil
}

func (transformer revokingDerivativeTransformer) Transform(ctx context.Context, request media.DerivativeRequest) (media.DerivativeOutput, error) {
	if err := transformer.revoke(); err != nil {
		return media.DerivativeOutput{}, err
	}
	return fixedDerivativeTransformer{}.Transform(ctx, request)
}

type fixedInspector struct {
	result       media.Inspection
	err          error
	sourceFormat imageformat.Format
}

type fixedDerivativeTransformer struct {
	sourceFormat imageformat.Format
}

func (transformer fixedDerivativeTransformer) BeginBatch(_ context.Context, source media.DerivativeSource, _ []media.DerivativeBatchTarget) (media.DerivativeBatch, error) {
	return workerTestDerivativeBatch{source: source, transformer: transformer}, nil
}

type workerTestDerivativeBatch struct {
	source      media.DerivativeSource
	transformer DerivativeTransformer
}

func (batch workerTestDerivativeBatch) Transform(ctx context.Context, target media.DerivativeBatchTarget) (media.DerivativeOutput, error) {
	return batch.transformer.Transform(ctx, media.DerivativeRequest{
		Source: batch.source, Recipe: target.Recipe, Format: target.Format, Focal: target.Focal,
	})
}

func (workerTestDerivativeBatch) Close() error { return nil }

func (transformer fixedDerivativeTransformer) Transform(_ context.Context, request media.DerivativeRequest) (media.DerivativeOutput, error) {
	if transformer.sourceFormat != imageformat.FormatUnknown && request.Source.Format != transformer.sourceFormat {
		return media.DerivativeOutput{}, &media.DerivativeError{
			Code: "media.source_facts", Message: "media derivative source facts are invalid", Retryable: false,
		}
	}
	width := min(request.Source.Width, request.Recipe.Width)
	height := min(request.Source.Height, request.Recipe.Height)
	if request.Recipe.Fit == "cover" {
		side := min(width, height)
		width, height = side, side
	}
	contents := request.Recipe.Key + ":" + request.Format.Key
	return media.DerivativeOutput{
		Reader: io.NopCloser(strings.NewReader(contents)), Width: width, Height: height,
		MediaType: request.Format.MediaType, Extension: request.Format.Extension,
		Encoder: "fixture", EncoderVersion: "fixture-v1", ProfileSHA256: strings.Repeat("b", 64),
	}, nil
}

func (inspector fixedInspector) Inspect(_ context.Context, source media.InspectionSource) (media.Inspection, error) {
	if inspector.sourceFormat != imageformat.FormatUnknown && source.Format != inspector.sourceFormat {
		return media.Inspection{}, &media.InspectionError{
			Code: "media.source_facts", Message: "media source facts are invalid", Retryable: false,
		}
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
	libraryKey, name, originalStoreKey, derivativeStoreKey string,
) (workerLibraryFixture, error) {
	var originalStoreID, derivativeStoreID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, originalStoreKey).Scan(&originalStoreID); err != nil {
		return workerLibraryFixture{}, err
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, derivativeStoreKey).Scan(&derivativeStoreID); err != nil {
		return workerLibraryFixture{}, err
	}
	libraryID, err := testsupport.InsertLibraryWithMigrationBinding(ctx, pool, libraryKey, name, originalStoreID, derivativeStoreID, "")
	if err != nil {
		return workerLibraryFixture{}, err
	}
	return workerLibraryFixture{Library: catalog.Library{
		ID: libraryID, Key: libraryKey, Name: name, OriginalStoreKey: originalStoreKey, DerivativeStoreKey: derivativeStoreKey,
	}}, nil
}
