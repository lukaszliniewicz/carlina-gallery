package workers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestDecodeDeepZoomPyramidPayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeDeepZoomPyramidPayload(json.RawMessage(`{"pyramid_id":"00000000-0000-4000-8000-000000000001"}`))
	if err != nil || payload.PyramidID == "" {
		t.Fatalf("decodeDeepZoomPyramidPayload() = %#v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"pyramid_id":"","extra":true}`,
		`{"pyramid_id":"x","extra":true}`,
		`{"pyramid_id":"x"}{"pyramid_id":"y"}`,
		`[]`,
	} {
		if _, err := decodeDeepZoomPyramidPayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeDeepZoomPyramidPayload(%s) error = nil", document)
		}
	}
}

func TestValidateDeepZoomWorkerTargetAcceptsOnlyMissingCoordinatesAndExactKeys(t *testing.T) {
	t.Parallel()

	plan, err := media.DeepZoomPlanForDimensions(1025, 769)
	if err != nil {
		t.Fatal(err)
	}
	tiles, err := deepZoomWorkerPlanTiles(plan)
	if err != nil {
		t.Fatal(err)
	}
	const libraryID = "00000000-0000-4000-8000-000000000001"
	const pyramidID = "00000000-0000-4000-8000-000000000002"
	missing := make([]catalog.DeepZoomTileTarget, 0, 2)
	for index, tile := range []media.DeepZoomTile{tiles[len(tiles)-1], tiles[0]} {
		span := tile.ScaleFactor * media.DeepZoomTileSize
		key, keyErr := storage.DeepZoomTileObjectKey(libraryID, pyramidID, 3, tile.ScaleFactor, tile.X, tile.Y)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		missing = append(missing, catalog.DeepZoomTileTarget{
			TileID: "tile-" + strconv.Itoa(index), ScaleFactor: tile.ScaleFactor, X: tile.X, Y: tile.Y,
			RegionX: tile.X * span, RegionY: tile.Y * span,
			RegionWidth: min(span, plan.Width-tile.X*span), RegionHeight: min(span, plan.Height-tile.Y*span),
			OutputWidth: tile.Width, OutputHeight: tile.Height, ObjectKey: key,
		})
	}
	target := catalog.DeepZoomPyramidTarget{
		LibraryID: libraryID, PyramidID: pyramidID, Generation: 3,
		SourceWidth: plan.Width, SourceHeight: plan.Height, Plan: plan,
		TotalTiles: plan.TileCount, CompletedTiles: plan.TileCount - len(missing), Tiles: missing,
	}
	gotPlan, byCoordinate, err := validateDeepZoomWorkerTarget(target)
	if err != nil || !equalDeepZoomWorkerPlans(gotPlan, plan) || len(byCoordinate) != plan.TileCount {
		t.Fatalf("validateDeepZoomWorkerTarget() = %#v coordinates=%d err=%v", gotPlan, len(byCoordinate), err)
	}
	for _, tile := range missing {
		if err := validateDeepZoomWorkerTileKey(target, tile); err != nil {
			t.Fatalf("validateDeepZoomWorkerTileKey(%#v) = %v", tile, err)
		}
	}

	wrongKey := target
	wrongKey.Tiles = append([]catalog.DeepZoomTileTarget(nil), target.Tiles...)
	wrongKey.Tiles[0].ObjectKey = "libraries/not-the-server-key.jpg"
	if err := validateDeepZoomWorkerTileKey(wrongKey, wrongKey.Tiles[0]); err == nil {
		t.Fatal("validateDeepZoomWorkerTileKey(wrong) error = nil")
	}
	if _, _, err := validateDeepZoomWorkerTarget(wrongKey); err == nil {
		t.Fatal("validateDeepZoomWorkerTarget(wrong key) error = nil")
	}
	wrongGeometry := target
	wrongGeometry.Tiles = append([]catalog.DeepZoomTileTarget(nil), target.Tiles...)
	wrongGeometry.Tiles[0].OutputWidth++
	if _, _, err := validateDeepZoomWorkerTarget(wrongGeometry); err == nil {
		t.Fatal("validateDeepZoomWorkerTarget(wrong geometry) error = nil")
	}
	wrongOrder := target
	wrongOrder.Tiles = append([]catalog.DeepZoomTileTarget(nil), target.Tiles...)
	wrongOrder.Tiles[0], wrongOrder.Tiles[1] = wrongOrder.Tiles[1], wrongOrder.Tiles[0]
	if _, _, err := validateDeepZoomWorkerTarget(wrongOrder); err == nil {
		t.Fatal("validateDeepZoomWorkerTarget(wrong ordering) error = nil")
	}
}

func TestValidDeepZoomWorkerPyramidRequiresCompleteOrderedInventory(t *testing.T) {
	t.Parallel()

	plan, err := media.DeepZoomPlanForDimensions(1025, 769)
	if err != nil {
		t.Fatal(err)
	}
	tiles, err := deepZoomWorkerPlanTiles(plan)
	if err != nil {
		t.Fatal(err)
	}
	pyramid := fakeWorkerDeepZoomPyramid{plan: plan, tiles: tiles, version: "vips-8.17.0"}
	if !validDeepZoomWorkerPyramid(pyramid, plan) {
		t.Fatal("validDeepZoomWorkerPyramid(valid) = false")
	}
	pyramid.tiles[0], pyramid.tiles[1] = pyramid.tiles[1], pyramid.tiles[0]
	if validDeepZoomWorkerPyramid(pyramid, plan) {
		t.Fatal("validDeepZoomWorkerPyramid(unordered) = true")
	}
}

func TestDeepZoomWorkerPlanTilesMatchesCanonicalRemainderDeduplication(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name                 string
		width, height, count int
		kept, dropped        []string
	}{
		{name: "two axis remainder", width: 1025, height: 1025, count: 13, kept: []string{"1:2:2"}, dropped: []string{"2:1:1"}},
		{name: "one axis explicit sizes remain distinct", width: 1025, height: 512, count: 6, kept: []string{"1:2:0", "2:1:0"}},
		{name: "thin edge", width: 1025, height: 1, count: 5, kept: []string{"1:2:0"}, dropped: []string{"2:1:0"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			plan, err := media.DeepZoomPlanForDimensions(testCase.width, testCase.height)
			if err != nil {
				t.Fatal(err)
			}
			tiles, err := deepZoomWorkerPlanTiles(plan)
			if err != nil {
				t.Fatal(err)
			}
			if len(tiles) != testCase.count || len(tiles) != plan.TileCount {
				t.Fatalf("worker tiles=%#v, want %d and plan count %d", tiles, testCase.count, plan.TileCount)
			}
			coordinates := make(map[string]struct{}, len(tiles))
			for _, tile := range tiles {
				coordinates[deepZoomWorkerCoordinate(tile.ScaleFactor, tile.X, tile.Y)] = struct{}{}
			}
			for _, kept := range testCase.kept {
				if _, exists := coordinates[kept]; !exists {
					t.Fatalf("canonical coordinate %q is missing from %#v", kept, tiles)
				}
			}
			for _, dropped := range testCase.dropped {
				if _, exists := coordinates[dropped]; exists {
					t.Fatalf("duplicate higher-scale coordinate %q remains in %#v", dropped, tiles)
				}
			}
		})
	}
}

func TestCleanupDeduplicatedDeepZoomObjectDeletesOnlyCommittedCoordinate(t *testing.T) {
	t.Parallel()

	const committedKey = "libraries/00000000-0000-4000-8000-000000000001/deep-zoom/00000000-0000-4000-8000-000000000002/g1/s1/0-0.jpg"
	const retainedKey = "libraries/00000000-0000-4000-8000-000000000001/deep-zoom/00000000-0000-4000-8000-000000000003/g4/s1/0-0.jpg"
	store := &deepZoomCleanupStore{}
	summary := MediaSummary{}
	worker := &MediaWorker{}
	worker.cleanupDeduplicatedDeepZoomObject(store, committedKey, retainedKey, &summary)
	if len(store.deleted) != 1 || store.deleted[0] != committedKey || summary.UnreferencedFiles != 0 {
		t.Fatalf("cleanup delete=%#v summary=%+v", store.deleted, summary)
	}
	worker.cleanupDeduplicatedDeepZoomObject(store, retainedKey, retainedKey, &summary)
	if len(store.deleted) != 1 || summary.UnreferencedFiles != 0 {
		t.Fatalf("retained cleanup delete=%#v summary=%+v", store.deleted, summary)
	}

	store.deleteErr = errors.New("private object cleanup failure")
	worker.cleanupDeduplicatedDeepZoomObject(store, committedKey, retainedKey, &summary)
	if len(store.deleted) != 2 || store.deleted[1] != committedKey || summary.UnreferencedFiles != 1 {
		t.Fatalf("failed cleanup delete=%#v summary=%+v", store.deleted, summary)
	}
}

type fakeWorkerDeepZoomPyramid struct {
	plan    media.DeepZoomPlan
	tiles   []media.DeepZoomTile
	version string
}

func (pyramid fakeWorkerDeepZoomPyramid) Plan() media.DeepZoomPlan { return pyramid.plan }
func (pyramid fakeWorkerDeepZoomPyramid) Tiles() []media.DeepZoomTile {
	return append([]media.DeepZoomTile(nil), pyramid.tiles...)
}
func (pyramid fakeWorkerDeepZoomPyramid) EncoderVersion() string { return pyramid.version }
func (pyramid fakeWorkerDeepZoomPyramid) OpenTile(_ context.Context, tile media.DeepZoomTile) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(deepZoomWorkerCoordinate(tile.ScaleFactor, tile.X, tile.Y))), nil
}
func (pyramid fakeWorkerDeepZoomPyramid) Close() error { return nil }

type deepZoomCleanupStore struct {
	deleted   []string
	deleteErr error
}

func (store *deepZoomCleanupStore) BackendKey() string { return "deep-zoom-cleanup" }
func (store *deepZoomCleanupStore) Stage(context.Context, io.Reader, int64) (storage.StagedObject, error) {
	return storage.StagedObject{}, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) ReadStagedPrefix(context.Context, storage.StagedObject, int) ([]byte, error) {
	return nil, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Commit(context.Context, storage.StagedObject, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Abort(context.Context, storage.StagedObject) error {
	return errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Create(context.Context, string, io.Reader, int64) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Sync(context.Context, ...string) error {
	return errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Stat(context.Context, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Open(context.Context, string, int64, int64) (storage.ReadResult, error) {
	return storage.ReadResult{}, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Delete(_ context.Context, key string) error {
	store.deleted = append(store.deleted, key)
	return store.deleteErr
}
func (store *deepZoomCleanupStore) CleanupStaging(context.Context, time.Time, int) (int, error) {
	return 0, errors.New("not implemented")
}
func (store *deepZoomCleanupStore) Probe(context.Context) error { return errors.New("not implemented") }
