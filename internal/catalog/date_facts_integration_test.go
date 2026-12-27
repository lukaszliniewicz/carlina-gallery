//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestCompleteInspectionAppendsFrozenFilenameAndSourceCandidates(t *testing.T) {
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

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.capture-candidates." + suffix
	_, err = storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		rows, err := pool.Query(cleanupCtx, `
			SELECT job_id::text FROM carlina.jobs
			WHERE state IN ('queued','waiting','running') AND job_id IN (
				SELECT inspection_job_id FROM carlina.asset_revisions
				WHERE library_id=$1::uuid AND revision_id=$2::uuid
				UNION SELECT job_id FROM carlina.derivatives
				WHERE library_id=$1::uuid AND revision_id=$2::uuid
				UNION SELECT job_id FROM carlina.derivative_operations
				WHERE library_id=$1::uuid AND revision_id=$2::uuid
			)
		`, fixture.LibraryID, fixture.SourceRevisionID)
		if err != nil {
			t.Errorf("enumerate owned date-candidate fixture jobs: %v", err)
			return
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Errorf("read owned date-candidate fixture job: %v", err)
				continue
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Errorf("iterate owned date-candidate fixture jobs: %v", err)
		}
		rows.Close()
		for _, id := range ids {
			requested, err := jobRepository.RequestCancellation(cleanupCtx, id)
			if err != nil {
				t.Errorf("cancel owned date-candidate fixture job: %v", err)
				continue
			}
			if requested.State == jobs.StateRunning {
				if _, err := jobRepository.AcknowledgeCancellation(cleanupCtx, requested.CurrentLease()); err != nil {
					t.Errorf("acknowledge owned date-candidate fixture job cancellation: %v", err)
				}
			}
		}
	})

	snapshot := time.Date(2024, time.February, 29, 23, 59, 59, 900_000_000, time.FixedZone("source", 2*60*60))
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.inspect", Payload: []byte(`{"revision_id":"` + fixture.SourceRevisionID + `"}`),
		Priority: 1000, IdempotencyKey: "capture-candidates-inspect-" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state = 'pending_metadata', inspection_job_id = $2::uuid,
			source_filename = 'private-marker_2024-02-29_23-59-59.jpg', source_modified_at = $3
		WHERE revision_id = $1::uuid`, fixture.SourceRevisionID, queued.Job.ID, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET name='private-marker_2024-02-29_23-59-59.jpg', modified_at=$2
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_materializations
		SET source_name='private-marker_2024-02-29_23-59-59.jpg', source_modified_at=$2
		WHERE materialization_id=$1::uuid`, fixture.SourceMaterializationID, snapshot); err != nil {
		t.Fatal(err)
	}
	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, queued.Job.ID, "media", "media.inspect", "capture-candidate-inspection", time.Minute)
	if err != nil {
		t.Fatalf("claim exact media.inspect fixture: %v", err)
	}
	target, err := repository.LoadInspectionTarget(ctx, claimed.CurrentLease(), fixture.SourceRevisionID)
	if err != nil {
		t.Fatal(err)
	}

	// Candidate extraction uses the frozen revision, even if a later source
	// observation changes. Actual inspection publication must reject that drift.
	mutated := snapshot.Add(72 * time.Hour)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects SET modified_at = $2, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, fixture.SourceObjectID, mutated); err != nil {
		t.Fatal(err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := appendRevisionCaptureDateCandidates(ctx, transaction, claimed.CurrentLease(), target); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := appendRevisionCaptureDateCandidates(ctx, transaction, claimed.CurrentLease(), target); err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	inspection := media.Inspection{
		Version: media.InspectionVersion, SourceWidth: 1, SourceHeight: 1, Width: 1, Height: 1, Orientation: 1,
	}
	if _, err := repository.CompleteInspection(ctx, claimed.CurrentLease(), target, inspection); !errors.Is(err, ErrSourceAuthorityLost) {
		t.Fatalf("CompleteInspection(changed source) error = %v, want ErrSourceAuthorityLost", err)
	}
	var state, jobState string
	if err := pool.QueryRow(ctx, `SELECT revision.state, job.state
		FROM carlina.asset_revisions AS revision
		JOIN carlina.jobs AS job ON job.job_id=$2::uuid
		WHERE revision.revision_id=$1::uuid`, fixture.SourceRevisionID, queued.Job.ID).Scan(&state, &jobState); err != nil ||
		state != "pending_metadata" || jobState != string(jobs.StateRunning) {
		t.Fatalf("rejected inspection state=%q job=%q error=%v", state, jobState, err)
	}
	// Restore the matching observation so the successful provenance assertion
	// goes through current source authority. Do not revoke access to suppress
	// derivatives; clean up exact owned queued jobs after the test instead.
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_objects SET modified_at=$2
		WHERE source_object_id=$1::uuid`, fixture.SourceObjectID, snapshot); err != nil {
		t.Fatal(err)
	}
	completed, err := repository.CompleteInspection(ctx, claimed.CurrentLease(), target, inspection)
	if err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("CompleteInspection() = %+v, %v", completed, err)
	}

	type fact struct {
		source, rule, status, confidence string
		local, resolved                  *time.Time
		precision                        *string
	}
	rows, err := pool.Query(ctx, `
		SELECT source, rule_version, status, confidence, captured_local, resolved_at, precision
		FROM carlina.asset_revision_date_facts
		WHERE revision_id = $1::uuid ORDER BY source`, fixture.SourceRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	facts := make([]fact, 0, 2)
	for rows.Next() {
		var value fact
		if err := rows.Scan(&value.source, &value.rule, &value.status, &value.confidence, &value.local, &value.resolved, &value.precision); err != nil {
			t.Fatal(err)
		}
		facts = append(facts, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	filenameLocal := time.Date(2024, time.February, 29, 23, 59, 59, 0, time.UTC)
	sourceResolved := snapshot.UTC().Truncate(time.Second)
	if len(facts) != 2 || facts[0].source != "filename" || facts[0].rule != "filename-date-v1" ||
		facts[0].status != "unresolved_local" || facts[0].confidence != "filename_structured" ||
		facts[0].local == nil || !facts[0].local.Equal(filenameLocal) || facts[0].resolved != nil || facts[0].precision == nil || *facts[0].precision != "second" ||
		facts[1].source != "source" || facts[1].rule != "source-modified-v1" || facts[1].status != "resolved" ||
		facts[1].confidence != "source_reported" || facts[1].local != nil || facts[1].resolved == nil || !facts[1].resolved.Equal(sourceResolved) ||
		facts[1].precision == nil || *facts[1].precision != "second" {
		t.Fatalf("candidate facts = %+v, want frozen filename/source candidates", facts)
	}
	var persistedSnapshot *time.Time
	if err := pool.QueryRow(ctx, `SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, fixture.SourceRevisionID).
		Scan(&persistedSnapshot); err != nil || persistedSnapshot == nil || !persistedSnapshot.Equal(snapshot) {
		t.Fatalf("revision source modified snapshot = %v, want %v, error=%v", persistedSnapshot, snapshot, err)
	}
	var factDocument, resultDocument string
	if err := pool.QueryRow(ctx, `
		SELECT jsonb_agg(to_jsonb(fact))::text FROM carlina.asset_revision_date_facts AS fact
		WHERE revision_id = $1::uuid`, fixture.SourceRevisionID).Scan(&factDocument); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT result::text FROM carlina.jobs WHERE job_id = $1::uuid`, queued.Job.ID).
		Scan(&resultDocument); err != nil || strings.Contains(factDocument, "private-marker") || strings.Contains(resultDocument, "private-marker") {
		t.Fatalf("candidate persistence leaked source text: facts=%q result=%q error=%v", factDocument, resultDocument, err)
	}
	var managedModifiedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, fixture.ManagedRevisionID).
		Scan(&managedModifiedAt); err != nil || managedModifiedAt != nil {
		t.Fatalf("managed revision source modified = %v, error=%v; want NULL", managedModifiedAt, err)
	}
}

func TestBrowserCatalogProjectsClosedDateFactsWithoutChangingCaptureRanges(t *testing.T) {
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

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.date-facts." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	unresolvedFixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix+"-unresolved", storeKey+"-unresolved")
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid)`, unresolvedFixture.LibraryID, fixture.UserID)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}

	local := time.Date(2026, 8, 4, 12, 34, 56, 125_000_000, time.UTC)
	resolved := time.Date(2026, 8, 4, 10, 34, 56, 125_000_000, time.UTC)
	offset := int16(120)
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.asset_revisions
		SET captured_at = $2, captured_local = $3, captured_offset_minutes = $4
		WHERE revision_id = $1::uuid`, fixture.SourceRevisionID, resolved, local, offset)
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, resolved_at, offset_minutes
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1', 'resolved',
			'camera_reported', $4, $5, $6
		)
	`, fixture.SourceRevisionID, fixture.SourceAssetID, fixture.LibraryID, local, resolved, offset)

	legacyShape, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if item := timelineItem(legacyShape, fixture.SourceAssetID); item == nil || item.CapturedLocal != "" || item.CaptureProvenance != "" {
		t.Fatalf("legacy timeline item = %+v", item)
	}

	projected, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true})
	if err != nil {
		t.Fatal(err)
	}
	item := timelineItem(projected, fixture.SourceAssetID)
	if item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(resolved) || item.DateBasis != timelineItemDateCapture ||
		item.CaptureProvenance != "exif_offset" || item.CapturedLocal != "2026-08-04T12:34:56.125" {
		t.Fatalf("projected timeline item = %+v", item)
	}

	folders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Limit: 10, CaptureFactProjection: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(folders.Entries) != 1 || folders.Entries[0].Item == nil ||
		folders.Entries[0].Item.CaptureProvenance != "exif_offset" ||
		folders.Entries[0].Item.CapturedLocal != "2026-08-04T12:34:56.125" {
		t.Fatalf("projected folders = %+v", folders)
	}

	// A timezone-less fact has a useful local projection, but it must never
	// enter the capture-range or cursor ordering path.
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.asset_revisions
		SET captured_at = NULL, captured_local = $2, captured_offset_minutes = NULL
		WHERE revision_id = $1::uuid`, unresolvedFixture.SourceRevisionID, local)
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, rejection_code
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1', 'unresolved_local',
			'camera_reported', $4, 'capture_offset_invalid'
		)
	`, unresolvedFixture.SourceRevisionID, unresolvedFixture.SourceAssetID, unresolvedFixture.LibraryID, local)
	after := resolved.Add(-time.Minute)
	before := resolved.Add(time.Minute)
	ranged, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		After: &after, Before: &before, Limit: 10, CaptureFactProjection: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if timelineItem(ranged, unresolvedFixture.SourceAssetID) != nil {
		t.Fatalf("timezone-less fact entered capture range: %+v", ranged.Items)
	}
	unresolved, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true})
	if err != nil {
		t.Fatal(err)
	}
	item = timelineItem(unresolved, unresolvedFixture.SourceAssetID)
	if item == nil || item.CapturedAt != nil || item.DateBasis != timelineItemDateImportFallback ||
		item.CaptureProvenance != "exif_local_unresolved" || item.CapturedLocal != "2026-08-04T12:34:56.125" {
		t.Fatalf("unresolved timeline item = %+v", item)
	}
	rangedFolders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		Filter: CatalogFilter{CaptureAfter: &after, CaptureBefore: &before}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("unresolved folders capture range error = %v", err)
	}
	resolvedSourceSeen, unresolvedSourceSeen := false, false
	for _, source := range rangedFolders.Sources {
		if source.ID == fixture.SourceGrantID {
			resolvedSourceSeen = true
		}
		if source.ID == unresolvedFixture.SourceGrantID {
			unresolvedSourceSeen = true
		}
	}
	if !resolvedSourceSeen || unresolvedSourceSeen {
		t.Fatalf("unresolved folders capture range source presence: resolved=%t unresolved=%t", resolvedSourceSeen, unresolvedSourceSeen)
	}

	// A frozen source instant is lower precedence than EXIF guesses, but a
	// resolved source candidate must still beat an unresolved EXIF wall time.
	// This proves unresolved local metadata cannot contaminate UTC ranges.
	sourceModified := resolved.Add(24 * time.Hour).Truncate(time.Second)
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, resolved_at, precision
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'source', 'source-modified-v1', 'resolved',
			'source_reported', $4, 'second'
		)
	`, unresolvedFixture.SourceRevisionID, unresolvedFixture.SourceAssetID, unresolvedFixture.LibraryID, sourceModified)
	withSourceFallback, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	item = timelineItem(withSourceFallback, unresolvedFixture.SourceAssetID)
	if item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(sourceModified) || item.DateBasis != timelineItemDateCapture ||
		item.CaptureProvenance != "source_modified" || item.CapturePrecision != "second" || item.CapturedLocal != "" {
		t.Fatalf("source fallback projection = %+v", item)
	}
	v1SourceFallback, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true})
	if err != nil {
		t.Fatal(err)
	}
	if item = timelineItem(v1SourceFallback, unresolvedFixture.SourceAssetID); item == nil || item.CapturedAt == nil ||
		item.CaptureProvenance != "" || item.CaptureTimezone != "" || item.CapturePrecision != "" {
		t.Fatalf("v1 source fallback projection = %+v", item)
	}
	sourceAfter := sourceModified.Add(-time.Minute)
	sourceBefore := sourceModified.Add(time.Minute)
	ranged, err = browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		After: &sourceAfter, Before: &sourceBefore, Limit: 10, CaptureFactProjection: true, CaptureFactProjectionV2: true,
	})
	if err != nil || timelineItem(ranged, unresolvedFixture.SourceAssetID) == nil {
		t.Fatalf("source fallback capture range = %+v, %v", ranged.Items, err)
	}
}

func TestCaptureTimezonePolicyFencesOwnerSessionAndProjectsOnlyWhenActive(t *testing.T) {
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

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.capture-timezone." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	local := time.Date(2026, time.August, 4, 12, 34, 56, 0, time.UTC)
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.asset_revisions
		SET captured_at = NULL, captured_local = $2, captured_offset_minutes = NULL
		WHERE revision_id = $1::uuid`, fixture.SourceRevisionID, local)
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, rejection_code
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1', 'unresolved_local',
			'camera_reported', $4, 'capture_offset_invalid'
		)
	`, fixture.SourceRevisionID, fixture.SourceAssetID, fixture.LibraryID, local)

	actor := insertCaptureTimezoneTestActor(t, ctx, pool, fixture.UserID, suffix)
	zoneBytes, err := os.ReadFile(filepath.Join("/usr/share/zoneinfo", "UTC"))
	if err != nil {
		t.Skipf("UTC TZif fixture unavailable: %v", err)
	}
	resolver, err := capturetime.NewPureResolver("test-2026a", map[string][]byte{"UTC": zoneBytes})
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	service, err := capturetime.NewRepository(pool, resolver, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	zone := "UTC"
	if _, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 0}); !errors.Is(err, capturetime.ErrAccessDenied) {
		t.Fatalf("viewer policy update error = %v, want ErrAccessDenied", err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.library_memberships SET role = 'owner'
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, fixture.UserID)
	wrongCSRF := actor
	wrongCSRF.CSRFHash = strings.Repeat("0", 64)
	if _, err := service.Status(ctx, wrongCSRF, fixture.LibraryID); !errors.Is(err, capturetime.ErrAccessDenied) {
		t.Fatalf("stale CSRF policy read error = %v, want ErrAccessDenied", err)
	}
	if _, err := service.Options(ctx, wrongCSRF, fixture.LibraryID); !errors.Is(err, capturetime.ErrAccessDenied) {
		t.Fatalf("stale CSRF policy options error = %v, want ErrAccessDenied", err)
	}
	options, err := service.Options(ctx, actor, fixture.LibraryID)
	if err != nil || options.TZDataVersion != "test-2026a" || len(options.Timezones) != 1 || options.Timezones[0] != "UTC" {
		t.Fatalf("capture timezone options = %+v, %v", options, err)
	}
	options.Timezones[0] = "mutated"
	options, err = service.Options(ctx, actor, fixture.LibraryID)
	if err != nil || len(options.Timezones) != 1 || options.Timezones[0] != "UTC" {
		t.Fatalf("defensive capture timezone options = %+v, %v", options, err)
	}

	pending, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 0})
	if err != nil || pending.Generation != 1 || pending.Active != nil || pending.Pending == nil || pending.Pending.Timezone == nil ||
		*pending.Pending.Timezone != "UTC" || pending.Progress == nil || pending.Progress.Eligible != 1 {
		t.Fatalf("pending policy status = %+v, %v", pending, err)
	}
	if _, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 0}); !errors.Is(err, capturetime.ErrGeneration) {
		t.Fatalf("stale generation update error = %v, want ErrGeneration", err)
	}
	if _, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 1}); !errors.Is(err, capturetime.ErrPending) {
		t.Fatalf("second pending update error = %v, want ErrPending", err)
	}

	job := claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-integration")
	if job.Kind != capturetime.ReprocessJobKind || job.Priority != capturetime.ReprocessJobPriority {
		t.Fatalf("capture timezone job id=%s kind=%q priority=%d, want kind=%q priority=%d", job.ID, job.Kind,
			job.Priority, capturetime.ReprocessJobKind, capturetime.ReprocessJobPriority)
	}
	state, err := service.ProcessCaptureTimezoneReprocess(ctx, job)
	if err != nil || state != jobs.StateSucceeded {
		t.Fatalf("ProcessCaptureTimezoneReprocess() = %q, %v", state, err)
	}
	active, err := service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || active.Generation != 1 || active.Pending != nil || active.Active == nil || active.Active.Timezone == nil ||
		*active.Active.Timezone != "UTC" {
		t.Fatalf("active policy status = %+v, %v", active, err)
	}

	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	projected, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	item := timelineItem(projected, fixture.SourceAssetID)
	if item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(local) || item.DateBasis != timelineItemDateCapture ||
		item.CaptureProvenance != "exif_timezone_resolved" || item.CaptureTimezone != "UTC" {
		t.Fatalf("active timezone projection = %+v", item)
	}
	v1Projected, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true})
	if err != nil {
		t.Fatal(err)
	}
	if item = timelineItem(v1Projected, fixture.SourceAssetID); item == nil || item.CapturedAt == nil ||
		item.CapturedLocal != "" || item.CaptureProvenance != "" || item.CaptureTimezone != "" || item.CapturePrecision != "" {
		t.Fatalf("v1 active timezone projection = %+v", item)
	}

	unknown, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{ExpectedGeneration: 1})
	if err != nil || unknown.Generation != 2 || unknown.Pending != nil || unknown.Active == nil || unknown.Active.Timezone != nil {
		t.Fatalf("explicit unknown status = %+v, %v", unknown, err)
	}
	unprojected, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjection: true, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	item = timelineItem(unprojected, fixture.SourceAssetID)
	if item == nil || item.CapturedAt != nil || item.CaptureProvenance != "exif_local_unresolved" || item.CaptureTimezone != "" {
		t.Fatalf("explicit unknown projection = %+v", item)
	}

	pending, err = service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 2})
	if err != nil || pending.Generation != 3 || pending.Pending == nil {
		t.Fatalf("retryable pending status = %+v, %v", pending, err)
	}
	job = claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-drift")
	driftResolver, err := capturetime.NewPureResolver("test-2026b", map[string][]byte{"UTC": zoneBytes})
	if err != nil {
		t.Fatal(err)
	}
	driftService, err := capturetime.NewRepository(pool, driftResolver, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	state, err = driftService.ProcessCaptureTimezoneReprocess(ctx, job)
	if err != nil || state != jobs.StateDead {
		t.Fatalf("tzdata drift ProcessCaptureTimezoneReprocess() = %q, %v", state, err)
	}
	retried, err := service.Retry(ctx, actor, fixture.LibraryID)
	if err != nil || retried.Generation != 3 || retried.Pending == nil || retried.Progress == nil || retried.Progress.Status != "queued" {
		t.Fatalf("retry policy status = %+v, %v", retried, err)
	}
	job = claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-retry")
	state, err = service.ProcessCaptureTimezoneReprocess(ctx, job)
	if err != nil || state != jobs.StateSucceeded {
		t.Fatalf("retried ProcessCaptureTimezoneReprocess() = %q, %v", state, err)
	}
	active, err = service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || active.Generation != 3 || active.Active == nil || active.Active.Timezone == nil || *active.Active.Timezone != "UTC" || active.Pending != nil {
		t.Fatalf("retried active policy status = %+v, %v", active, err)
	}

	cancellable, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 3})
	if err != nil || cancellable.Generation != 4 || cancellable.Pending == nil {
		t.Fatalf("cancellable pending policy status = %+v, %v", cancellable, err)
	}
	cancelled, err := service.Cancel(ctx, actor, fixture.LibraryID)
	if err != nil || cancelled.Generation != 4 || cancelled.Pending != nil || cancelled.Active == nil || cancelled.Active.Timezone == nil ||
		*cancelled.Active.Timezone != "UTC" {
		t.Fatalf("cancelled policy status = %+v, %v", cancelled, err)
	}

	orphaned, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 4})
	if err != nil || orphaned.Generation != 5 || orphaned.Pending == nil {
		t.Fatalf("generic-failure pending policy status = %+v, %v", orphaned, err)
	}
	exhaustCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, service)
	dead, err := service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || dead.Pending == nil || dead.Progress == nil || dead.Progress.Status != "dead" {
		t.Fatalf("generic exhausted policy status = %+v, %v", dead, err)
	}
	retried, err = service.Retry(ctx, actor, fixture.LibraryID)
	if err != nil || retried.Generation != 5 || retried.Pending == nil || retried.Progress == nil || retried.Progress.Status != "queued" {
		t.Fatalf("generic-failure retry status = %+v, %v", retried, err)
	}
	exhaustCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, service)
	dead, err = service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || dead.Progress == nil || dead.Progress.Status != "dead" {
		t.Fatalf("second generic exhausted policy status = %+v, %v", dead, err)
	}
	cancelled, err = service.Cancel(ctx, actor, fixture.LibraryID)
	if err != nil || cancelled.Generation != 5 || cancelled.Pending != nil || cancelled.Active == nil || cancelled.Active.Timezone == nil ||
		*cancelled.Active.Timezone != "UTC" {
		t.Fatalf("generic-failure cancel status = %+v, %v", cancelled, err)
	}

	interleaved, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 5})
	if err != nil || interleaved.Generation != 6 || interleaved.Pending == nil {
		t.Fatalf("cancel/fail interleaving pending status = %+v, %v", interleaved, err)
	}
	job = claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-cancel-fail")
	if job.Kind != capturetime.ReprocessJobKind {
		t.Fatalf("cancel/fail capture timezone job id=%s kind=%q, want %q", job.ID, job.Kind, capturetime.ReprocessJobKind)
	}
	requested, err := service.Cancel(ctx, actor, fixture.LibraryID)
	if err != nil || requested.Pending == nil || requested.Progress == nil || requested.Progress.Status != "queued" {
		t.Fatalf("cancel/fail cancellation request status = %+v, %v", requested, err)
	}
	failed, err := service.FailCaptureTimezoneReprocess(ctx, job, jobs.Failure{
		Code: "media.capture_timezone_failed", Message: "capture timezone reprocess failed", Retryable: true,
	})
	if err != nil || failed.State != jobs.StateCancelled {
		t.Fatalf("cancel/fail terminal job = %+v, %v", failed, err)
	}
	settled, err := service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || settled.Generation != 6 || settled.Pending != nil || settled.Active == nil || settled.Active.Timezone == nil ||
		*settled.Active.Timezone != "UTC" {
		t.Fatalf("cancel/fail aggregate status = %+v, %v", settled, err)
	}

	// Generic lease reaping cannot bypass the aggregate: a reaped exhausted
	// job becomes retryable on the next owner control read, and a reaped
	// cancellation clears the pending pointer just like worker acknowledgement.
	reaped, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 6})
	if err != nil || reaped.Generation != 7 || reaped.Pending == nil {
		t.Fatalf("reaped-dead pending policy status = %+v, %v", reaped, err)
	}
	job = claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-reaped-dead")
	if job.Kind != capturetime.ReprocessJobKind {
		t.Fatalf("reaped-dead capture timezone job id=%s kind=%q, want %q", job.ID, job.Kind, capturetime.ReprocessJobKind)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.jobs
		SET failure_count = max_attempts - 1, lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid`, job.ID)
	if count, err := jobRepository.ReapExpiredJobs(ctx); err != nil || count < 1 {
		t.Fatalf("reap exhausted capture timezone job count=%d err=%v", count, err)
	}
	dead, err = service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || dead.Generation != 7 || dead.Pending == nil || dead.Progress == nil || dead.Progress.Status != "dead" {
		t.Fatalf("reaped-dead aggregate status = %+v, %v", dead, err)
	}
	retried, err = service.Retry(ctx, actor, fixture.LibraryID)
	if err != nil || retried.Pending == nil || retried.Progress == nil || retried.Progress.Status != "queued" {
		t.Fatalf("reaped-dead retry status = %+v, %v", retried, err)
	}
	job = claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-reaped-cancel")
	if job.Kind != capturetime.ReprocessJobKind {
		t.Fatalf("reaped-cancel capture timezone job id=%s kind=%q, want %q", job.ID, job.Kind, capturetime.ReprocessJobKind)
	}
	requested, err = service.Cancel(ctx, actor, fixture.LibraryID)
	if err != nil || requested.Pending == nil {
		t.Fatalf("reaped-cancel request status = %+v, %v", requested, err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid`, job.ID)
	if count, err := jobRepository.ReapExpiredJobs(ctx); err != nil || count < 1 {
		t.Fatalf("reap cancelled capture timezone job count=%d err=%v", count, err)
	}
	settled, err = service.Cancel(ctx, actor, fixture.LibraryID)
	if err != nil || settled.Generation != 7 || settled.Pending != nil || settled.Active == nil || settled.Active.Timezone == nil ||
		*settled.Active.Timezone != "UTC" {
		t.Fatalf("direct reaped-cancel control status = %+v, %v", settled, err)
	}

	reaped, err = service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &zone, ExpectedGeneration: 7})
	if err != nil || reaped.Generation != 8 || reaped.Pending == nil {
		t.Fatalf("reaped-retry pending policy status = %+v, %v", reaped, err)
	}
	job = claimCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, "capture-timezone-reaped-retry")
	if job.Kind != capturetime.ReprocessJobKind {
		t.Fatalf("reaped-retry capture timezone job id=%s kind=%q, want %q", job.ID, job.Kind, capturetime.ReprocessJobKind)
	}
	if _, err := service.Cancel(ctx, actor, fixture.LibraryID); err != nil {
		t.Fatalf("request reaped-retry cancellation: %v", err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid`, job.ID)
	if count, err := jobRepository.ReapExpiredJobs(ctx); err != nil || count < 1 {
		t.Fatalf("reap retry-cancelled capture timezone job count=%d err=%v", count, err)
	}
	if _, err := service.Retry(ctx, actor, fixture.LibraryID); !errors.Is(err, capturetime.ErrNoPending) {
		t.Fatalf("direct reaped-cancel retry error = %v, want ErrNoPending", err)
	}
	settled, err = service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || settled.Generation != 8 || settled.Pending != nil || settled.Active == nil || settled.Active.Timezone == nil ||
		*settled.Active.Timezone != "UTC" {
		t.Fatalf("direct reaped-cancel retry reconciliation = %+v, %v", settled, err)
	}
}

func TestCaptureTimezoneFrozenWorksetPublishesActiveAndPendingResults(t *testing.T) {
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

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.capture-timezone-workset." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.library_memberships SET role = 'owner'
		WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, fixture.UserID)

	firstLocal := time.Date(2026, time.August, 4, 12, 34, 0, 0, time.UTC)
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, rejection_code
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1', 'unresolved_local',
			'camera_reported', $4, 'capture_offset_invalid'
		)
	`, fixture.SourceRevisionID, fixture.SourceAssetID, fixture.LibraryID, firstLocal)
	// v2 freezes both eligible facts even when they share a revision. This is
	// the regression shape that used to collide in the revision-only key/cursor.
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, precision
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'filename', 'filename-date-v1', 'unresolved_local',
			'filename_structured', $4, 'second'
		)
	`, fixture.SourceRevisionID, fixture.SourceAssetID, fixture.LibraryID, firstLocal)
	actor := insertCaptureTimezoneTestActor(t, ctx, pool, fixture.UserID, suffix)
	utcBytes, err := os.ReadFile(filepath.Join("/usr/share/zoneinfo", "UTC"))
	if err != nil {
		t.Skipf("UTC TZif fixture unavailable: %v", err)
	}
	warsawBytes, err := os.ReadFile(filepath.Join("/usr/share/zoneinfo", "Europe", "Warsaw"))
	if err != nil {
		t.Skipf("Warsaw TZif fixture unavailable: %v", err)
	}
	resolver, err := capturetime.NewPureResolver("test-2026a", map[string][]byte{
		"UTC": utcBytes, "Europe/Warsaw": warsawBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{RetryBase: time.Millisecond, RetryMax: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	service, err := capturetime.NewRepository(pool, resolver, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	utc := "UTC"
	if pending, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &utc, ExpectedGeneration: 0}); err != nil || pending.Progress == nil || pending.Progress.Eligible != 2 {
		t.Fatalf("initial UTC policy status = %+v, %v", pending, err)
	}
	var initialRunID string
	if err := pool.QueryRow(ctx, `SELECT pending_run_id::text FROM carlina.capture_timezone_policy_states WHERE library_id = $1::uuid`, fixture.LibraryID).Scan(&initialRunID); err != nil {
		t.Fatal(err)
	}
	var initialWorkItems int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.capture_timezone_reprocess_work_items
		WHERE run_id = $1::uuid AND fact_revision_id = $2::uuid
		  AND (source, rule_version) IN (('exif', 'exif-original-v1'), ('filename', 'filename-date-v1'))`, initialRunID, fixture.SourceRevisionID).Scan(&initialWorkItems); err != nil {
		t.Fatal(err)
	}
	if initialWorkItems != 2 {
		t.Fatalf("initial v2 same-revision work items = %d, want 2", initialWorkItems)
	}
	processCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, service, "capture-timezone-workset-utc")

	warsaw := "Europe/Warsaw"
	pending, err := service.Update(ctx, actor, fixture.LibraryID, capturetime.UpdateInput{Timezone: &warsaw, ExpectedGeneration: 1})
	if err != nil || pending.Generation != 2 || pending.Pending == nil || pending.Progress == nil || pending.Progress.Eligible != 2 {
		t.Fatalf("Warsaw pending policy status = %+v, %v", pending, err)
	}
	var pendingPolicyID, pendingRunID string
	if err := pool.QueryRow(ctx, `
		SELECT pending_policy_revision_id::text, pending_run_id::text
		FROM carlina.capture_timezone_policy_states WHERE library_id = $1::uuid`, fixture.LibraryID).Scan(&pendingPolicyID, &pendingRunID); err != nil {
		t.Fatal(err)
	}

	// This fact is published after Warsaw's workset was frozen. Publication
	// must attach both the still-active UTC interpretation and the pending
	// Warsaw interpretation without changing the pending aggregate counts.
	lateLocal := time.Date(2026, time.August, 5, 12, 34, 0, 0, time.UTC)
	publishUnresolvedCaptureFact(t, ctx, pool, service, fixture.ManagedRevisionID, fixture.ManagedAssetID, fixture.LibraryID, lateLocal)
	var frozenLateItems, pendingLateResults int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.capture_timezone_reprocess_work_items
		WHERE run_id = $1::uuid AND fact_revision_id = $2::uuid`, pendingRunID, fixture.ManagedRevisionID).Scan(&frozenLateItems); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.capture_timezone_policy_results
		WHERE policy_revision_id = $1::uuid AND fact_revision_id = $2::uuid`, pendingPolicyID, fixture.ManagedRevisionID).Scan(&pendingLateResults); err != nil {
		t.Fatal(err)
	}
	if frozenLateItems != 0 || pendingLateResults != 1 {
		t.Fatalf("late fact frozen items=%d pending results=%d, want 0 and 1", frozenLateItems, pendingLateResults)
	}
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	beforeActivation, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 20, CaptureFactProjection: true, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	if item := timelineItem(beforeActivation, fixture.ManagedAssetID); item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(lateLocal) ||
		item.CaptureTimezone != "UTC" || item.CaptureProvenance != "exif_timezone_resolved" {
		t.Fatalf("late fact before pending activation = %+v", item)
	}

	processCaptureTimezoneJob(t, ctx, pool, fixture.LibraryID, jobRepository, service, "capture-timezone-workset-warsaw")
	active, err := service.Status(ctx, actor, fixture.LibraryID)
	if err != nil || active.Generation != 2 || active.Pending != nil || active.Active == nil || active.Active.Timezone == nil ||
		*active.Active.Timezone != warsaw || active.Progress != nil {
		t.Fatalf("Warsaw active policy status = %+v, %v", active, err)
	}
	var completed, eligible int64
	if err := pool.QueryRow(ctx, `
		SELECT completed_count, eligible_count
		FROM carlina.capture_timezone_reprocess_runs WHERE run_id = $1::uuid`, pendingRunID).Scan(&completed, &eligible); err != nil {
		t.Fatal(err)
	}
	if completed != 2 || eligible != 2 {
		t.Fatalf("frozen pending run counts = completed %d eligible %d, want 2/2", completed, eligible)
	}
	afterActivation, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 20, CaptureFactProjection: true, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	lateResolved := lateLocal.Add(-2 * time.Hour)
	if item := timelineItem(afterActivation, fixture.ManagedAssetID); item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(lateResolved) ||
		item.CaptureTimezone != warsaw || item.CaptureProvenance != "exif_timezone_resolved" {
		t.Fatalf("late fact after pending activation = %+v", item)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var storeID string
	if err := transaction.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id = $1::uuid`, fixture.LibraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	gapAssetID := insertCatalogVisibilityAsset(t, ctx, transaction, fixture.LibraryID, storeID, "original", "gap-"+suffix, "gap.jpg")
	ambiguityAssetID := insertCatalogVisibilityAsset(t, ctx, transaction, fixture.LibraryID, storeID, "original", "overlap-"+suffix, "overlap.jpg")
	var gapRevisionID, ambiguityRevisionID string
	if err := transaction.QueryRow(ctx, `SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id = $1::uuid`, gapAssetID).Scan(&gapRevisionID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id = $1::uuid`, ambiguityAssetID).Scan(&ambiguityRevisionID); err != nil {
		t.Fatal(err)
	}
	insertAndPublishUnresolvedCaptureFact(t, ctx, transaction, service, gapRevisionID, gapAssetID, fixture.LibraryID,
		time.Date(2026, time.March, 29, 2, 30, 0, 0, time.UTC))
	insertAndPublishUnresolvedCaptureFact(t, ctx, transaction, service, ambiguityRevisionID, ambiguityAssetID, fixture.LibraryID,
		time.Date(2026, time.October, 25, 2, 30, 0, 0, time.UTC))
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	postPublication, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 20, CaptureFactProjection: true, CaptureFactProjectionV2: true})
	if err != nil {
		t.Fatal(err)
	}
	if item := timelineItem(postPublication, gapAssetID); item == nil || item.CapturedAt != nil || item.CaptureTimezone != warsaw ||
		item.CaptureProvenance != "exif_timezone_nonexistent" {
		t.Fatalf("post-activation gap projection = %+v", item)
	}
	if item := timelineItem(postPublication, ambiguityAssetID); item == nil || item.CapturedAt != nil || item.CaptureTimezone != warsaw ||
		item.CaptureProvenance != "exif_timezone_ambiguous" {
		t.Fatalf("post-activation overlap projection = %+v", item)
	}

	// A routine tzdata revision cannot roll an unrelated inspection back. The
	// immutable fact stays published and the owner sees the safe rebuild flag;
	// no result is fabricated under rules different from the active revision.
	driftResolver, err := capturetime.NewPureResolver("test-2026b", map[string][]byte{
		"UTC": utcBytes, "Europe/Warsaw": warsawBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	driftService, err := capturetime.NewRepository(pool, driftResolver, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	transaction, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	driftAssetID := insertCatalogVisibilityAsset(t, ctx, transaction, fixture.LibraryID, storeID, "original", "drift-"+suffix, "drift.jpg")
	var driftRevisionID string
	if err := transaction.QueryRow(ctx, `SELECT revision_id::text FROM carlina.asset_revisions WHERE asset_id = $1::uuid`, driftAssetID).Scan(&driftRevisionID); err != nil {
		t.Fatal(err)
	}
	insertAndPublishUnresolvedCaptureFact(t, ctx, transaction, driftService, driftRevisionID, driftAssetID, fixture.LibraryID,
		time.Date(2026, time.August, 6, 12, 34, 0, 0, time.UTC))
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var driftState string
	var driftFacts, driftResults int
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, driftRevisionID).Scan(&driftState); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_revision_date_facts WHERE revision_id = $1::uuid`, driftRevisionID).Scan(&driftFacts); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.capture_timezone_policy_results
		WHERE policy_revision_id = $1::uuid AND fact_revision_id = $2::uuid`, pendingPolicyID, driftRevisionID).Scan(&driftResults); err != nil {
		t.Fatal(err)
	}
	if driftState != "ready" || driftFacts != 1 || driftResults != 0 {
		t.Fatalf("tzdata-drift publication state=%q facts=%d results=%d, want ready/1/0", driftState, driftFacts, driftResults)
	}
	driftStatus, err := driftService.Status(ctx, actor, fixture.LibraryID)
	if err != nil || driftStatus.Active == nil || !driftStatus.Active.RebuildRequired || driftStatus.Active.Timezone == nil ||
		*driftStatus.Active.Timezone != warsaw {
		t.Fatalf("tzdata-drift policy status = %+v, %v", driftStatus, err)
	}
}

func processCaptureTimezoneJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string,
	jobRepository *jobs.Repository, service *capturetime.Repository, workerID string,
) {
	t.Helper()
	job := claimCaptureTimezoneJob(t, ctx, pool, libraryID, jobRepository, workerID)
	if job.Kind != capturetime.ReprocessJobKind {
		t.Fatalf("capture timezone job id=%s kind=%q, want %q", job.ID, job.Kind, capturetime.ReprocessJobKind)
	}
	state, err := service.ProcessCaptureTimezoneReprocess(ctx, job)
	if err != nil || state != jobs.StateSucceeded {
		t.Fatalf("process capture timezone job = %q, %v", state, err)
	}
}

func claimCaptureTimezoneJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string,
	jobRepository *jobs.Repository, workerID string,
) jobs.Job {
	t.Helper()
	var jobID string
	if err := pool.QueryRow(ctx, `
		SELECT run.root_job_id::text
		FROM carlina.capture_timezone_policy_states AS policy
		JOIN carlina.capture_timezone_reprocess_runs AS run ON run.run_id=policy.pending_run_id
		WHERE policy.library_id=$1::uuid`, libraryID).Scan(&jobID); err != nil {
		t.Fatalf("load pending capture timezone root job for library %s: %v", libraryID, err)
	}
	job, err := claimCatalogJobByID(ctx, pool, jobRepository, jobID, "media", capturetime.ReprocessJobKind, workerID, 30*time.Second)
	if err != nil {
		t.Fatalf("claim capture timezone job id=%s kind=%s: %v", jobID, capturetime.ReprocessJobKind, err)
	}
	return job
}

func publishUnresolvedCaptureFact(t *testing.T, ctx context.Context, pool *pgxpool.Pool, service *capturetime.Repository,
	revisionID, assetID, libraryID string, local time.Time,
) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	insertAndPublishUnresolvedCaptureFact(t, ctx, transaction, service, revisionID, assetID, libraryID, local)
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func insertAndPublishUnresolvedCaptureFact(t *testing.T, ctx context.Context, transaction pgx.Tx, service *capturetime.Repository,
	revisionID, assetID, libraryID string, local time.Time,
) {
	t.Helper()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, rejection_code
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1', 'unresolved_local',
			'camera_reported', $4, 'capture_offset_invalid'
		)
	`, revisionID, assetID, libraryID, local); err != nil {
		t.Fatal(err)
	}
	if _, err := service.PublishActiveCaptureFact(ctx, transaction, capturetime.ActiveFactInput{
		RevisionID: revisionID, AssetID: assetID, LibraryID: libraryID,
	}); err != nil {
		t.Fatal(err)
	}
}

func exhaustCaptureTimezoneJob(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string,
	jobRepository *jobs.Repository, service *capturetime.Repository,
) {
	t.Helper()
	for attempt := 0; attempt < 6; attempt++ {
		job := claimCaptureTimezoneJob(t, ctx, pool, libraryID, jobRepository, "capture-timezone-generic-failure")
		if job.Kind != capturetime.ReprocessJobKind {
			t.Fatalf("generic-failure capture timezone job id=%s kind=%q, want %q", job.ID, job.Kind, capturetime.ReprocessJobKind)
		}
		failed, err := service.FailCaptureTimezoneReprocess(ctx, job, jobs.Failure{
			Code: "media.capture_timezone_failed", Message: "capture timezone reprocess failed", Retryable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if failed.State == jobs.StateDead {
			return
		}
		if failed.State != jobs.StateQueued {
			t.Fatalf("generic-failure job state = %q", failed.State)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET available_at = clock_timestamp() WHERE job_id = $1::uuid`, failed.ID); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("capture timezone generic failure did not exhaust its retry budget")
}

func insertCaptureTimezoneTestActor(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, userID, suffix string) capturetime.Actor {
	t.Helper()
	tokenDigest := sha256.Sum256([]byte("capture-timezone-token-" + suffix))
	csrfDigest := sha256.Sum256([]byte("capture-timezone-csrf-" + suffix))
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label,
			idle_expires_at, absolute_expires_at
		)
		SELECT user_id, $2, $3, auth_revision, 'capture timezone integration',
			clock_timestamp() + interval '5 minutes', clock_timestamp() + interval '10 minutes'
		FROM carlina.users
		WHERE user_id = $1::uuid
		RETURNING session_id::text
	`, userID, hex.EncodeToString(tokenDigest[:]), hex.EncodeToString(csrfDigest[:])).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return capturetime.Actor{
		UserID: userID, SessionID: sessionID, CSRFHash: hex.EncodeToString(csrfDigest[:]), RequestID: "capture-timezone-integration",
	}
}

func timelineItem(page TimelinePage, assetID string) *TimelineItem {
	for index := range page.Items {
		if page.Items[index].AssetID == assetID {
			return &page.Items[index]
		}
	}
	return nil
}
