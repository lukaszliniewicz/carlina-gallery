//go:build integration

package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestDeepZoomPrepareRecoversPartialPyramidAndClosesRevokedAuthority(t *testing.T) {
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
	storeKey := "deep.zoom." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "deep.zoom."+suffix, storeKey)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var beforeDeepZoomJobs int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM carlina.jobs WHERE kind = 'media.deep_zoom_pyramid'
	`).Scan(&beforeDeepZoomJobs); err != nil {
		t.Fatal(err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.asset_revisions
		SET width = 16000, height = 16000
		WHERE revision_id = $1::uuid
	`, fixture.SourceRevisionID)
	if _, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID); !errors.Is(err, ErrUnsupportedDeepZoom) {
		t.Fatalf("PrepareDeepZoom(over output budget) error = %v, want ErrUnsupportedDeepZoom", err)
	}
	var afterDeepZoomJobs int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM carlina.jobs WHERE kind = 'media.deep_zoom_pyramid'
	`).Scan(&afterDeepZoomJobs); err != nil || afterDeepZoomJobs != beforeDeepZoomJobs {
		t.Fatalf("over-budget PrepareDeepZoom jobs = %d, %v; want unchanged %d", afterDeepZoomJobs, err, beforeDeepZoomJobs)
	}
	// Use enough inspected pixels to exercise multiple coordinates and a
	// durable partial-resume path, while preserving the fixture's source facts.
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.asset_revisions
		SET width = 1025, height = 513
		WHERE revision_id = $1::uuid
	`, fixture.SourceRevisionID)
	first, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || !first.Created || first.State != "queued" || first.Protocol != "http://iiif.io/api/image" || first.Profile != "level0" ||
		first.Width != 1025 || first.Height != 513 || first.TilesTotal != 9 || len(first.Tiles) != 1 ||
		len(first.Tiles[0].ScaleFactors) != 3 {
		t.Fatalf("PrepareDeepZoom(first) = %+v, %v", first, err)
	}
	serialized, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "/Photos/") || strings.Contains(string(serialized), "object_key") ||
		strings.Contains(string(serialized), "backend_key") || strings.Contains(string(serialized), "job_id") {
		t.Fatalf("deep zoom descriptor leaked source/storage facts: %s", serialized)
	}
	reused, err := browser.PrepareDeepZoom(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || reused.Created || reused.RevisionID != first.RevisionID || reused.TilesTotal != first.TilesTotal {
		t.Fatalf("PrepareDeepZoom(reuse) = %+v, %v", reused, err)
	}

	var pyramidID, jobID string
	var priority int16
	if err := pool.QueryRow(ctx, `
		SELECT pyramid_id::text, job_id::text
		FROM carlina.deep_zoom_pyramids
		WHERE revision_id = $1::uuid
		ORDER BY generation DESC LIMIT 1
	`, fixture.SourceRevisionID).Scan(&pyramidID, &jobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT priority FROM carlina.jobs WHERE job_id = $1::uuid`, jobID).Scan(&priority); err != nil || priority != deepZoomJobPriority {
		t.Fatalf("deep zoom job priority = %d, %v, want %d", priority, err, deepZoomJobPriority)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{
		LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobRepository.ClaimKind(ctx, "media", deepZoomJobKind, "deep-zoom-first")
	if err != nil || !found || claimed.ID != jobID {
		t.Fatalf("ClaimKind() = %+v, found=%t, err=%v; want %s", claimed, found, err, jobID)
	}
	var payload struct {
		PyramidID string `json:"pyramid_id"`
	}
	if err := json.Unmarshal(claimed.Payload, &payload); err != nil || payload.PyramidID != pyramidID || len(payload.PyramidID) == 0 {
		t.Fatalf("deep zoom job payload = %s, %v", claimed.Payload, err)
	}
	target, err := repository.LoadDeepZoomPyramidTarget(ctx, claimed.CurrentLease(), pyramidID)
	if err != nil || target.TotalTiles != 9 || target.CompletedTiles != 0 || len(target.Tiles) != 9 ||
		target.Plan.Contract != DeepZoomRepresentationContract || target.Plan.RenderContract != DeepZoomRenderContract {
		t.Fatalf("LoadDeepZoomPyramidTarget() = %+v, %v", target, err)
	}
	firstTile, secondTile := deepZoomTilesWithMatchingOutput(t, target)
	identicalBytes := []byte("deep zoom identical cache artifact")
	firstArtifact := deepZoomFixtureArtifactBytes(t, ctx, store, target, firstTile, identicalBytes)
	firstPublication, err := repository.PublishDeepZoomTile(ctx, claimed.CurrentLease(), target, firstTile, firstArtifact)
	if err != nil || firstPublication.RetainedObjectKey != firstArtifact.ObjectKey {
		t.Fatalf("first PublishDeepZoomTile() = %+v, %v; want retained %q", firstPublication, err, firstArtifact.ObjectKey)
	}
	// A retry of a successful publish is safe and reports the existing durable
	// key without creating another cache-blob record.
	replayPublication, err := repository.PublishDeepZoomTile(ctx, claimed.CurrentLease(), target, firstTile, firstArtifact)
	if err != nil || replayPublication.RetainedObjectKey != firstArtifact.ObjectKey {
		t.Fatalf("replay PublishDeepZoomTile() = %+v, %v; want retained %q", replayPublication, err, firstArtifact.ObjectKey)
	}
	secondArtifact := deepZoomFixtureArtifactBytes(t, ctx, store, target, secondTile, identicalBytes)
	secondPublication, err := repository.PublishDeepZoomTile(ctx, claimed.CurrentLease(), target, secondTile, secondArtifact)
	if err != nil || secondPublication.RetainedObjectKey != firstArtifact.ObjectKey ||
		secondPublication.RetainedObjectKey == secondArtifact.ObjectKey {
		t.Fatalf("duplicate PublishDeepZoomTile() = %+v, %v; want first retained key %q", secondPublication, err, firstArtifact.ObjectKey)
	}
	var cacheBlobCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM carlina.blobs
		WHERE library_id = $1::uuid AND purpose = 'cache' AND sha256 = $2
	`, target.LibraryID, firstArtifact.SHA256).Scan(&cacheBlobCount); err != nil || cacheBlobCount != 1 {
		t.Fatalf("identical deep zoom cache blobs = %d, %v; want 1", cacheBlobCount, err)
	}
	for _, tile := range []DeepZoomTileTarget{firstTile, secondTile} {
		var recordedKey, blobKey string
		if err := pool.QueryRow(ctx, `
			SELECT tile.object_key, blob.object_key
			FROM carlina.deep_zoom_tiles AS tile
			JOIN carlina.blobs AS blob ON blob.blob_id = tile.blob_id AND blob.library_id = tile.library_id
			WHERE tile.tile_id = $1::uuid AND tile.pyramid_id = $2::uuid
		`, tile.TileID, target.PyramidID).Scan(&recordedKey, &blobKey); err != nil ||
			recordedKey != firstArtifact.ObjectKey || blobKey != firstArtifact.ObjectKey {
			t.Fatalf("duplicate deep zoom tile %s retained=(%q,%q), %v; want %q", tile.TileID, recordedKey, blobKey, err, firstArtifact.ObjectKey)
		}
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid AND state = 'running'
	`, claimed.ID); err != nil {
		t.Fatal(err)
	}
	unpublishedTile := deepZoomUnpublishedTile(t, target, firstTile, secondTile)
	if _, err := repository.PublishDeepZoomTile(ctx, claimed.CurrentLease(), target, unpublishedTile,
		deepZoomUncommittedFixtureArtifact(target, unpublishedTile, 2)); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("expired PublishDeepZoomTile() error = %v, want ErrLeaseLost", err)
	}
	if recovered, err := jobRepository.ReapExpiredJobs(ctx); err != nil || recovered < 1 {
		t.Fatalf("ReapExpiredJobs() = %d, %v", recovered, err)
	}
	time.Sleep(5 * time.Millisecond)
	reclaimed, found, err := jobRepository.ClaimKind(ctx, "media", deepZoomJobKind, "deep-zoom-second")
	if err != nil || !found || reclaimed.ID != claimed.ID {
		t.Fatalf("reclaimed ClaimKind() = %+v, found=%t, err=%v", reclaimed, found, err)
	}
	resumed, err := repository.LoadDeepZoomPyramidTarget(ctx, reclaimed.CurrentLease(), pyramidID)
	if err != nil || resumed.CompletedTiles != 2 || len(resumed.Tiles) != 7 {
		t.Fatalf("resumed deep zoom target = %+v, %v", resumed, err)
	}
	for index, tile := range resumed.Tiles {
		if _, err := repository.PublishDeepZoomTile(ctx, reclaimed.CurrentLease(), resumed, tile,
			deepZoomFixtureArtifact(t, ctx, store, resumed, tile, index+3)); err != nil {
			t.Fatal(err)
		}
	}
	completed, err := repository.CompleteDeepZoomPyramid(ctx, reclaimed.CurrentLease(), resumed)
	if err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("CompleteDeepZoomPyramid() = %+v, %v", completed, err)
	}
	info, err := browser.DeepZoomInfo(ctx, fixture.UserID, fixture.SourceAssetID)
	if err != nil || info.Protocol != "http://iiif.io/api/image" || info.State != "ready" || info.TilesReady != info.TilesTotal || info.TilesReady != 9 {
		t.Fatalf("DeepZoomInfo(ready) = %+v, %v", info, err)
	}
	declaredPlan, err := PlanDeepZoom(1025, 513)
	if err != nil || len(declaredPlan.Tiles) != info.TilesTotal {
		t.Fatalf("PlanDeepZoom() = %+v, %v", declaredPlan, err)
	}
	var duplicateRoutes int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM (
			SELECT region_x, region_y, region_width, region_height, output_width, output_height
			FROM carlina.deep_zoom_tiles
			WHERE pyramid_id = $1::uuid
			GROUP BY region_x, region_y, region_width, region_height, output_width, output_height
			HAVING COUNT(*) > 1
		) AS duplicates
	`, target.PyramidID).Scan(&duplicateRoutes); err != nil || duplicateRoutes != 0 {
		t.Fatalf("duplicate canonical tile routes = %d, %v; want 0", duplicateRoutes, err)
	}
	// This covers every route implied by the descriptor's scale factors,
	// including the exact IIIF3 right-edge pair `1,257` and the coarsest `full`
	// request. QueryRow therefore never observes multiple matching durable rows.
	for _, declared := range deepZoomDeclaredTiles(t, declaredPlan) {
		declaredRequest := deepZoomDeclaredRequest(declaredPlan, declared)
		declaredDelivery, err := browser.OpenDeepZoomTile(ctx, fixture.UserID, fixture.SourceAssetID, declaredRequest)
		if err != nil {
			t.Fatalf("OpenDeepZoomTile(%s/%s) error = %v", declaredPlan.CanonicalRegion(declared), declared.CanonicalSize(), err)
		}
		declaredData, declaredReadErr := io.ReadAll(declaredDelivery.Reader)
		declaredCloseErr := declaredDelivery.Reader.Close()
		if declaredReadErr != nil || declaredCloseErr != nil || len(declaredData) == 0 {
			t.Fatalf("OpenDeepZoomTile(%s/%s) bytes=%q read=%v close=%v", declaredPlan.CanonicalRegion(declared), declared.CanonicalSize(), declaredData, declaredReadErr, declaredCloseErr)
		}
	}
	representative := declaredPlan.Tiles[0]
	request, err := ParseDeepZoomIIIFRequest(
		declaredPlan.CanonicalRegion(representative), representative.CanonicalSize(),
	)
	if err != nil {
		t.Fatal(err)
	}
	delivery, err := browser.OpenDeepZoomTile(ctx, fixture.UserID, fixture.SourceAssetID, request)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(delivery.Reader)
	closeErr := delivery.Reader.Close()
	if readErr != nil || closeErr != nil || len(data) == 0 || delivery.MediaType != "image/jpeg" {
		t.Fatalf("OpenDeepZoomTile() bytes=%q delivery=%+v read=%v close=%v", data, delivery, readErr, closeErr)
	}
	assertReadsDoNotWait(t, ctx, pool, browser, fixture.UserID, fixture.SourceAssetID, request)
	// A later preview-store selection does not strand already-published
	// tiles: delivery is always resolved from the tile blob's own store.
	var replacementStoreID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local')
		RETURNING store_id::text
	`, storeKey+".replacement").Scan(&replacementStoreID); err != nil {
		t.Fatal(err)
	}
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.libraries SET preview_store_id = $2::uuid WHERE library_id = $1::uuid
	`, fixture.LibraryID, replacementStoreID)
	priorStoreDelivery, err := browser.OpenDeepZoomTile(ctx, fixture.UserID, fixture.SourceAssetID, request)
	if err != nil {
		t.Fatalf("OpenDeepZoomTile(prior tile store) error = %v", err)
	}
	priorStoreData, priorStoreReadErr := io.ReadAll(priorStoreDelivery.Reader)
	priorStoreCloseErr := priorStoreDelivery.Reader.Close()
	if priorStoreReadErr != nil || priorStoreCloseErr != nil || string(priorStoreData) != string(data) {
		t.Fatalf("OpenDeepZoomTile(prior tile store) bytes=%q read=%v close=%v; want %q", priorStoreData, priorStoreReadErr, priorStoreCloseErr, data)
	}
	// The static route is not an arbitrary IIIF image proxy: both output
	// dimensions must exactly match a precomputed canonical tile, including
	// the coarsest full-region request.
	for _, arbitrary := range []DeepZoomIIIFRequest{
		{RegionX: 1024, RegionY: 0, RegionWidth: 1, RegionHeight: 513, OutputWidth: 1, OutputHeight: 258},
		{Full: true, OutputWidth: 257, OutputHeight: 130},
		{Full: true, Max: true},
	} {
		if _, err := browser.OpenDeepZoomTile(ctx, fixture.UserID, fixture.SourceAssetID, arbitrary); !errors.Is(err, ErrNotFound) {
			t.Fatalf("OpenDeepZoomTile(arbitrary %+v) error = %v, want ErrNotFound", arbitrary, err)
		}
	}

	// A source visibility withdrawal closes both metadata and static bytes even
	// after a pyramid has finished; neither route may reveal its prior state.
	mustCatalogVisibilityExec(t, ctx, pool, `
		UPDATE carlina.source_objects SET state = 'missing', missing_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID)
	if _, err := browser.DeepZoomInfo(ctx, fixture.UserID, fixture.SourceAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeepZoomInfo(revoked) error = %v, want ErrNotFound", err)
	}
	if _, err := browser.OpenDeepZoomTile(ctx, fixture.UserID, fixture.SourceAssetID, request); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenDeepZoomTile(revoked) error = %v, want ErrNotFound", err)
	}
}

// deepZoomUncommittedFixtureArtifact models the narrow catalog call after a
// worker has lost its lease but before it can attach anything. It deliberately
// does not commit a coordinate key, so the recovered attempt can own that
// exact immutable namespace without a synthetic storage conflict.
func deepZoomUncommittedFixtureArtifact(target DeepZoomPyramidTarget, tile DeepZoomTileTarget, ordinal int) DeepZoomTileArtifact {
	return DeepZoomTileArtifact{
		BackendKey: target.DestinationBackendKey, ObjectKey: tile.ObjectKey,
		SHA256: fmt.Sprintf("%064x", ordinal), Bytes: int64(100 + ordinal), MediaType: "image/jpeg",
		Width: tile.OutputWidth, Height: tile.OutputHeight,
	}
}

func deepZoomTilesWithMatchingOutput(t *testing.T, target DeepZoomPyramidTarget) (DeepZoomTileTarget, DeepZoomTileTarget) {
	t.Helper()
	for first := range target.Tiles {
		for second := first + 1; second < len(target.Tiles); second++ {
			if target.Tiles[first].OutputWidth == target.Tiles[second].OutputWidth &&
				target.Tiles[first].OutputHeight == target.Tiles[second].OutputHeight {
				return target.Tiles[first], target.Tiles[second]
			}
		}
	}
	t.Fatal("deep zoom fixture needs two equal-size coordinates")
	return DeepZoomTileTarget{}, DeepZoomTileTarget{}
}

// assertReadsDoNotWait holds the photo as a worker does that publishes tiles. A
// read that waited for it, with other rows locked already, would stop both.
func assertReadsDoNotWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, browser *BrowserCatalog,
	userID, assetID string, tile DeepZoomIIIFRequest,
) {
	t.Helper()
	worker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := worker.Exec(ctx, `
		SELECT FROM carlina.assets WHERE asset_id = $1::uuid FOR UPDATE`, assetID); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	if _, err := browser.DeepZoomInfo(ctx, userID, assetID); err != nil {
		t.Errorf("DeepZoomInfo() while a worker holds the photo: %v", err)
	}
	if _, err := browser.OpenOriginal(ctx, userID, assetID, ByteRange{Present: true, Start: 1 << 40, End: -1}); !errors.Is(err, storage.ErrRangeNotSatisfiable) {
		t.Errorf("OpenOriginal() while a worker holds the photo: %v", err)
	}
	delivery, err := browser.OpenDeepZoomTile(ctx, userID, assetID, tile)
	if err != nil {
		t.Fatalf("OpenDeepZoomTile() while a worker holds the photo: %v", err)
	}
	_ = delivery.Reader.Close()
}

func deepZoomDeclaredRequest(plan DeepZoomPlan, tile DeepZoomTile) DeepZoomIIIFRequest {
	request := DeepZoomIIIFRequest{OutputWidth: tile.OutputWidth, OutputHeight: tile.OutputHeight}
	if plan.isFullRegion(tile) {
		request.Full = true
		return request
	}
	request.RegionX, request.RegionY = tile.RegionX, tile.RegionY
	request.RegionWidth, request.RegionHeight = tile.RegionWidth, tile.RegionHeight
	return request
}

func deepZoomUnpublishedTile(t *testing.T, target DeepZoomPyramidTarget, published ...DeepZoomTileTarget) DeepZoomTileTarget {
	t.Helper()
	publishedIDs := make(map[string]struct{}, len(published))
	for _, tile := range published {
		publishedIDs[tile.TileID] = struct{}{}
	}
	for _, tile := range target.Tiles {
		if _, exists := publishedIDs[tile.TileID]; !exists {
			return tile
		}
	}
	t.Fatal("deep zoom fixture needs an unpublished coordinate")
	return DeepZoomTileTarget{}
}

func deepZoomFixtureArtifact(t *testing.T, ctx context.Context, store storage.ObjectStore, target DeepZoomPyramidTarget,
	tile DeepZoomTileTarget, ordinal int,
) DeepZoomTileArtifact {
	t.Helper()
	bytesValue := []byte(fmt.Sprintf("deep zoom fixture %d %s", ordinal, tile.ObjectKey))
	return deepZoomFixtureArtifactBytes(t, ctx, store, target, tile, bytesValue)
}

func deepZoomFixtureArtifactBytes(t *testing.T, ctx context.Context, store storage.ObjectStore, target DeepZoomPyramidTarget,
	tile DeepZoomTileTarget, bytesValue []byte,
) DeepZoomTileArtifact {
	t.Helper()
	staged, err := store.Stage(ctx, bytes.NewReader(bytesValue), int64(len(bytesValue)))
	if err != nil {
		t.Fatal(err)
	}
	committed, err := store.Commit(ctx, staged, tile.ObjectKey)
	if abortErr := store.Abort(ctx, staged); err == nil && abortErr != nil {
		err = abortErr
	}
	if err != nil {
		t.Fatal(err)
	}
	return DeepZoomTileArtifact{
		BackendKey: target.DestinationBackendKey, ObjectKey: committed.Key, SHA256: staged.SHA256,
		Bytes: staged.Bytes, MediaType: "image/jpeg", Width: tile.OutputWidth, Height: tile.OutputHeight,
	}
}
