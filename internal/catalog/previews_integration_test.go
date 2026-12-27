//go:build integration

package catalog

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestPagesShowRequestAndOpenPreviews(t *testing.T) {
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root := t.TempDir()
	store, err := storage.NewLocalStore("photos", root)
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "photos")
	added := 0
	original := func() testsupport.Original {
		added++
		return testsupport.Original{ObjectKey: fmt.Sprintf("originals/%d.jpg", added), SHA256: fmt.Sprintf("%064x", added), Bytes: 128, Width: 60, Height: 40}
	}
	// file adds a finished preview with its file.
	file := func(owner *testsupport.Gallery, photo testsupport.Photo, size string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.previews (preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with)
			VALUES (gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, 60, 40, $6, repeat('a', 64), 1)
			RETURNING preview_id::text`, owner.LibraryID, photo.AssetID, photo.RevisionID, gallery.StoreID, size, len(size)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		key, err := storage.PreviewObjectKey(id)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(size), 0o600); err != nil {
			t.Fatal(err)
		}
		return id
	}
	finished, fresh, failed, folder := gallery.AddPhoto(t, original()), gallery.AddPhoto(t, original()), gallery.AddPhoto(t, original()), gallery.AddFolderPhoto(t, original())
	small, medium := file(gallery, finished, "small"), file(gallery, finished, "medium")
	folderSmall := file(gallery, folder, "small")
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, finished_at, idempotency_key)
		VALUES ('media', 'media.preview', 'dead', now(), 'preview:' || $1)`, failed.AssetID); err != nil {
		t.Fatal(err)
	}

	page, err := browser.Timeline(ctx, gallery.UserID, TimelineOptions{Limit: 10})
	if err != nil || len(page.Items) != 4 {
		t.Fatalf("timeline = %+v, %v", page, err)
	}
	// Albums, the film strip and folders have queries of their own.
	items := page.Items
	if err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
		strip, err := LoadCurrentTimelineItems(ctx, transaction, gallery.UserID, []AlbumItemSource{
			{AssetID: finished.AssetID, RevisionID: finished.RevisionID, LibraryID: gallery.LibraryID},
			{AssetID: failed.AssetID, RevisionID: failed.RevisionID, LibraryID: gallery.LibraryID},
		})
		if len(strip) != 2 {
			t.Errorf("album items = %+v", strip)
		}
		items = append(items, strip...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sources, err := browser.Folders(ctx, gallery.UserID, FolderOptions{Limit: 10})
	if err != nil || len(sources.Sources) != 1 {
		t.Fatalf("folder sources = %+v, %v", sources, err)
	}
	var directory string
	if err := pool.QueryRow(ctx, `
		SELECT regexp_replace(object.path, '/[^/]+$', '') FROM carlina.source_objects AS object
		JOIN carlina.source_assets AS source USING (source_object_id) WHERE source.asset_id = $1::uuid`, folder.AssetID).Scan(&directory); err != nil {
		t.Fatal(err)
	}
	listing, err := browser.Folders(ctx, gallery.UserID, FolderOptions{
		LibraryIDs: []string{gallery.LibraryID}, SourceID: sources.Sources[0].ID, Path: cmp.Or(directory, "/"), Limit: 10,
	})
	if err != nil || len(listing.Entries) != 1 || listing.Entries[0].Item == nil {
		t.Fatalf("folder %q = %+v, %v", directory, listing, err)
	}
	items = append(items, *listing.Entries[0].Item)
	for _, item := range items {
		set, valid := item.Previews, false
		switch item.AssetID {
		case finished.AssetID:
			valid = set.Small != nil && *set.Small == previews.Preview{ID: small, Width: 60, Height: 40} && set.Medium.ID == medium && set.Large == nil && !set.Failed
		case fresh.AssetID:
			valid = set == previews.Set{}
		case failed.AssetID:
			valid = set == previews.Set{Failed: true}
		case folder.AssetID:
			valid = set.Small != nil && set.Small.ID == folderSmall && set.Medium == nil
		}
		if !valid {
			t.Errorf("previews of %s = %+v", item.AssetID, set)
		}
	}

	// Another library, a photo in the trash and one from a withdrawn folder.
	foreign := testsupport.NewGallery(t, pool, "foreign")
	foreignPhoto := foreign.AddPhoto(t, original())
	foreignPreview := file(foreign, foreignPhoto, "small")
	trashed := gallery.AddPhoto(t, original())
	trashedPreview := file(gallery, trashed, "small")
	gallery.SetTrashed(t, trashed.AssetID, true)
	gallery.WithdrawFolder(t)
	asked := []string{finished.AssetID, foreignPhoto.AssetID, fresh.AssetID, trashed.AssetID, failed.AssetID, folder.AssetID}
	photos, err := browser.RequestPreviews(ctx, gallery.UserID, asked, false, previews.PriorityOpen)
	if err != nil || len(photos) != 3 || photos[0].AssetID != finished.AssetID || photos[0].Previews.Small.ID != small ||
		photos[1] != (PreviewedPhoto{AssetID: fresh.AssetID, RevisionID: fresh.RevisionID}) || !photos[2].Previews.Failed {
		t.Fatalf("RequestPreviews = %+v, %v", photos, err)
	}
	jobs := func(priority int16, large bool) (count int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM carlina.jobs
			WHERE kind = 'media.preview' AND state = 'queued' AND priority = $1 AND COALESCE((payload ->> 'large')::boolean, false) = $2`,
			priority, large).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := jobs(previews.PriorityOpen, false); got != 1 {
		t.Fatalf("%d jobs, want one for the photo without previews", got)
	}
	if _, err := browser.RequestPreviews(ctx, gallery.UserID, []string{finished.AssetID}, true, previews.PriorityNext); err != nil {
		t.Fatal(err)
	}
	if got := jobs(previews.PriorityNext, true); got != 1 {
		t.Fatalf("%d jobs for a large preview, want 1", got)
	}

	delivery, err := browser.OpenPreview(ctx, gallery.UserID, medium)
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(delivery.Reader)
	delivery.Reader.Close() //nolint:errcheck
	if err != nil || string(content) != "medium" || delivery.Length != 6 || delivery.MediaType != "image/jpeg" {
		t.Fatalf("preview = %q, %+v, %v", content, delivery, err)
	}
	for name, id := range map[string]string{"foreign": foreignPreview, "trashed": trashedPreview, "withdrawn": folderSmall, "unknown": finished.AssetID, "not an ID": "small"} {
		if _, err := browser.OpenPreview(ctx, gallery.UserID, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s preview: %v", name, err)
		}
	}

	key, _ := storage.PreviewObjectKey(small)
	if err := store.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.OpenPreview(ctx, gallery.UserID, small); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("preview without a file: %v", err)
	}
	if _, err := browser.OpenPreview(ctx, gallery.UserID, small); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second time: %v", err)
	}
	if got := jobs(previews.PriorityOpen, true); got != 1 {
		t.Fatalf("%d jobs with the priority of an open photo, want the raised one", got)
	}
}
