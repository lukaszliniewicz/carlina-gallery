//go:build integration

package workers

import (
	"context"
	"io"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// BeginDeepZoom makes tiles that contain their own coordinates.
func (f *previewFixture) BeginDeepZoom(ctx context.Context, source media.DerivativeSource, plan media.DeepZoomPlan) (media.DeepZoomPyramid, error) {
	if err := f.before(ctx); err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, source.Reader); err != nil {
		return nil, err
	}
	tiles, err := deepZoomWorkerPlanTiles(plan)
	return fakeWorkerDeepZoomPyramid{plan: plan, tiles: tiles, version: "vips-test"}, err
}

func (f *previewFixture) prepareDeepZoom(t *testing.T, photo testsupport.Photo) *catalog.BrowserCatalog {
	t.Helper()
	f.worker.deepZoomTransformer = f
	browser, err := catalog.NewBrowserCatalog(f.pool, []storage.ObjectStore{f.store})
	if err != nil {
		t.Fatal(err)
	}
	if info, err := browser.PrepareDeepZoom(t.Context(), f.UserID, photo.AssetID); err != nil || !info.Created {
		t.Fatalf("PrepareDeepZoom() = %+v, %v", info, err)
	}
	return browser
}

func TestDeepZoomWorkerPublishesTheTiles(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.unseenPhoto(t)
	browser := f.prepareDeepZoom(t, photo)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	info, err := browser.DeepZoomInfo(t.Context(), f.UserID, photo.AssetID)
	if err != nil || info.State != "ready" || info.TilesReady != 1 || info.TilesTotal != 1 {
		t.Fatalf("DeepZoomInfo() = %+v, %v", info, err)
	}
	request, err := catalog.ParseDeepZoomIIIFRequest("full", "3,2")
	if err != nil {
		t.Fatal(err)
	}
	tile, err := browser.OpenDeepZoomTile(t.Context(), f.UserID, photo.AssetID, request)
	if err != nil {
		t.Fatal(err)
	}
	defer tile.Reader.Close() //nolint:errcheck
	if content, err := io.ReadAll(tile.Reader); err != nil || string(content) != deepZoomWorkerCoordinate(1, 0, 0) {
		t.Fatalf("tile = %q, %v", content, err)
	}
}

func TestDeepZoomWorkerGivesUpAPhotoThatIsGone(t *testing.T) {
	t.Run("the folder was withdrawn", func(t *testing.T) {
		f := newPreviewFixture(t)
		f.prepareDeepZoom(t, f.AddFolderPhoto(t, testsupport.Original{SHA256: digestOf("original"), Bytes: 8, Width: 3, Height: 2}))
		f.WithdrawFolder(t)
		f.run(t, MediaSummary{Claimed: 1, Cancelled: 1})
	})
	t.Run("the photo went to the trash while its tiles were made", func(t *testing.T) {
		f := newPreviewFixture(t)
		photo := f.unseenPhoto(t)
		f.prepareDeepZoom(t, photo)
		f.before = func(context.Context) error {
			f.SetTrashed(t, photo.AssetID, true)
			return nil
		}
		f.run(t, MediaSummary{Claimed: 1, Dead: 1, UnreferencedDerivativeArtifacts: 1})
	})
}
