//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestCaptureDateCorrectionSelectorProjectionAndCursorFencesPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.capture-correction." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}

	exifLocal := time.Date(2026, 8, 4, 12, 34, 56, 0, time.UTC)
	exifResolved := time.Date(2026, 8, 4, 10, 34, 56, 0, time.UTC)
	mustCatalogVisibilityExec(t, ctx, pool, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, resolved_at, offset_minutes
		) VALUES ($1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1',
			'resolved', 'camera_reported', $4, $5, 120)`,
		fixture.SourceRevisionID, fixture.SourceAssetID, fixture.LibraryID, exifLocal, exifResolved)

	before, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		Limit: 1, CaptureFactProjectionV3: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if before.NextCursor == "" {
		t.Fatalf("pre-correction timeline did not produce a page-two cursor: %+v", before)
	}
	beforeSource := timelineItem(before, fixture.SourceAssetID)
	if beforeSource != nil && (beforeSource.CaptureProvenance != "exif_offset" || beforeSource.CaptureOffsetMinutes == nil || *beforeSource.CaptureOffsetMinutes != 120) {
		t.Fatalf("pre-correction v3 source projection = %+v", beforeSource)
	}

	oldFolderCursor := captureCorrectionFolderCursor(t, ctx, pool, fixture)
	if _, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Limit: 10, Cursor: oldFolderCursor,
	}); err != nil {
		t.Fatalf("pre-correction folder cursor is invalid: %v", err)
	}

	correctedLocal := time.Date(2014, 7, 6, 5, 4, 3, 0, time.UTC)
	correctedAt := time.Date(2014, 7, 6, 9, 4, 3, 0, time.UTC)
	correctionID := appendCatalogCorrection(t, ctx, pool, fixture, suffix, 1, "set", correctedLocal, correctedAt, -240, "")

	if _, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 1, Cursor: before.NextCursor}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("pre-correction timeline cursor error = %v, want ErrInvalidTimelineQuery", err)
	}
	if _, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Limit: 10, Cursor: oldFolderCursor,
	}); !errors.Is(err, ErrInvalidFolderQuery) {
		t.Fatalf("pre-correction folder cursor error = %v, want ErrInvalidFolderQuery", err)
	}

	for _, projection := range []struct {
		name    string
		options TimelineOptions
	}{
		{name: "absent", options: TimelineOptions{Limit: 10}},
		{name: "v1", options: TimelineOptions{Limit: 10, CaptureFactProjection: true}},
		{name: "v2", options: TimelineOptions{Limit: 10, CaptureFactProjectionV2: true}},
	} {
		t.Run(projection.name, func(t *testing.T) {
			page, queryErr := browser.Timeline(ctx, fixture.UserID, projection.options)
			if queryErr != nil {
				t.Fatal(queryErr)
			}
			item := timelineItem(page, fixture.SourceAssetID)
			if item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(correctedAt) ||
				item.CapturedLocal != "" || item.CaptureProvenance != "" || item.CaptureTimezone != "" ||
				item.CapturePrecision != "" || item.CaptureOffsetMinutes != nil {
				t.Fatalf("%s correction projection = %+v", projection.name, item)
			}
		})
	}

	v3, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjectionV3: true})
	if err != nil {
		t.Fatal(err)
	}
	assertCatalogCorrectionProjection(t, timelineItem(v3, fixture.SourceAssetID), correctedAt, "2014-07-06T05:04:03", -240)
	boundedAfter, boundedBefore := correctedAt.Add(-time.Second), correctedAt.Add(time.Second)
	bounded, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{
		Limit: 10, After: &boundedAfter, Before: &boundedBefore, CaptureFactProjectionV3: true,
	})
	if err != nil || timelineItem(bounded, fixture.SourceAssetID) == nil {
		t.Fatalf("corrected UTC range = %+v, %v", bounded.Items, err)
	}

	v3Folders, err := browser.Folders(ctx, fixture.UserID, FolderOptions{
		SourceID: fixture.SourceGrantID, Path: "/", Limit: 10, CaptureFactProjectionV3: true,
	})
	if err != nil || len(v3Folders.Entries) != 1 {
		t.Fatalf("v3 correction folders = %+v, %v", v3Folders, err)
	}
	assertCatalogCorrectionProjection(t, v3Folders.Entries[0].Item, correctedAt, "2014-07-06T05:04:03", -240)

	appendCatalogCorrection(t, ctx, pool, fixture, suffix, 2, "clear", time.Time{}, time.Time{}, 0, correctionID)
	cleared, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10, CaptureFactProjectionV3: true})
	if err != nil {
		t.Fatal(err)
	}
	clearedItem := timelineItem(cleared, fixture.SourceAssetID)
	if clearedItem == nil || clearedItem.CapturedAt == nil || !clearedItem.CapturedAt.Equal(exifResolved) ||
		clearedItem.CaptureProvenance != "exif_offset" {
		t.Fatalf("cleared correction did not restore immutable selector precedence: %+v", clearedItem)
	}
}

func captureCorrectionFolderCursor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture) string {
	t.Helper()
	transaction, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	scope, err := captureDateScopeDigest(ctx, transaction, fixture.UserID, []string{fixture.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	digest := folderQueryDigest([]string{fixture.LibraryID}, fixture.SourceGrantID, "/", "entries", scope)
	return encodeFolderCursor(folderCursor{Digest: digest, Mode: "entries", Rank: 1, Name: "source.jpg", AssetID: fixture.SourceAssetID})
}

func appendCatalogCorrection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture,
	suffix string, generation int64, operation string, local, resolved time.Time, offset int16, supersedes string,
) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var sessionID string
	tokenHash := fmt.Sprintf("%x", sha256.Sum256([]byte("capture-correction-session-"+suffix)))
	csrfHash := fmt.Sprintf("%x", sha256.Sum256([]byte("capture-correction-csrf-"+suffix)))
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label,
			created_at, last_seen_at, rotated_at, idle_expires_at, absolute_expires_at
		) VALUES ($1::uuid, $2, $3, 1, 'catalog-correction-test', clock_timestamp(),
			clock_timestamp(), clock_timestamp(), clock_timestamp() + interval '1 hour',
			clock_timestamp() + interval '1 hour')
		ON CONFLICT (token_hash) DO UPDATE SET last_seen_at = EXCLUDED.last_seen_at
		RETURNING session_id::text`, fixture.UserID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_date_correction_library_states (library_id, generation)
		VALUES ($1::uuid, 0) ON CONFLICT (library_id) DO NOTHING`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	var localValue, resolvedValue, offsetValue any
	if operation != "clear" {
		localValue, resolvedValue, offsetValue = local, resolved, offset
	}
	var predecessor any
	if supersedes != "" {
		predecessor = supersedes
	}
	var correctionID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.capture_date_correction_revisions (
			asset_id, library_id, generation, operation, observed_revision_id,
			captured_local, resolved_at, offset_minutes, supersedes_revision_id,
			created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256
		) VALUES ($1::uuid, $2::uuid, $3, $4, $5::uuid, $6::timestamp, $7::timestamptz,
			$8, $9::uuid, $10::uuid, $11::uuid, $12, $13, $14)
		RETURNING correction_revision_id::text`, fixture.SourceAssetID, fixture.LibraryID, generation,
		operation, fixture.SourceRevisionID, localValue, resolvedValue, offsetValue, predecessor,
		fixture.UserID, sessionID, "catalog-correction-"+suffix, fmt.Sprintf("catalog-correction-%s-%d", suffix, generation),
		fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("catalog-correction-%s-%d", suffix, generation))))).Scan(&correctionID); err != nil {
		t.Fatal(err)
	}
	var active any
	if operation != "clear" {
		active = correctionID
	}
	if generation == 1 {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.capture_date_correction_states (
				asset_id, library_id, generation, head_correction_revision_id, active_correction_revision_id
			) VALUES ($1::uuid, $2::uuid, $3, $4::uuid, $5::uuid)`, fixture.SourceAssetID, fixture.LibraryID, generation, correctionID, active); err != nil {
			t.Fatal(err)
		}
	} else if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_date_correction_states
		SET generation = $3, head_correction_revision_id = $4::uuid,
			active_correction_revision_id = $5::uuid, updated_at = clock_timestamp()
		WHERE asset_id = $1::uuid AND library_id = $2::uuid AND generation = $6`,
		fixture.SourceAssetID, fixture.LibraryID, generation, correctionID, active, generation-1); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_date_correction_library_states
		SET generation = generation + 1, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return correctionID
}

func assertCatalogCorrectionProjection(t *testing.T, item *TimelineItem, capturedAt time.Time, local string, offset int16) {
	t.Helper()
	if item == nil || item.CapturedAt == nil || !item.CapturedAt.Equal(capturedAt) || item.CapturedLocal != local ||
		item.CaptureProvenance != "user_correction" || item.CapturePrecision != "second" ||
		item.CaptureTimezone != "" || item.CaptureOffsetMinutes == nil || *item.CaptureOffsetMinutes != offset {
		t.Fatalf("v3 correction projection = %+v", item)
	}
}
