//go:build integration

package catalog

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestPagesRequestAndOpenPreviews(t *testing.T) {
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
	testsupport.PicturesProgram(t)
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store}, media.NewConverter(1000))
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
	fileAs := func(format media.PreviewFormat, owner *testsupport.Gallery, photo testsupport.Photo, size string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.previews (preview_id, library_id, asset_id, revision_id, store_id, size, width, height, byte_length, sha256, made_with, format, quality)
			VALUES (gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, 60, 40, $6, repeat('a', 64), 1, $7, 'balanced')
			RETURNING preview_id::text`, owner.LibraryID, photo.AssetID, photo.RevisionID, gallery.StoreID, size, len(size), format).Scan(&id); err != nil {
			t.Fatal(err)
		}
		key, err := storage.PreviewObjectKey(id, format.Ending())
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
	file := func(owner *testsupport.Gallery, photo testsupport.Photo, size string) string {
		t.Helper()
		return fileAs(media.PreviewJPEG, owner, photo, size)
	}
	finished, fresh, failed, folder := gallery.AddPhoto(t, original()), gallery.AddPhoto(t, original()), gallery.AddPhoto(t, original()), gallery.AddFolderPhoto(t, original())
	small, medium := file(gallery, finished, "small"), file(gallery, finished, "medium")
	folderSmall := file(gallery, folder, "small")
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, finished_at, idempotency_key)
		VALUES ('media', 'media.preview', 'dead', now(), 'preview:' || $1)`, failed.AssetID); err != nil {
		t.Fatal(err)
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
	session := gallery.SignIn(t, gallery.UserID)
	photos, err := browser.RequestPreviews(ctx, gallery.UserID, session.SessionID, asked, media.PreviewMedium, previews.PriorityOpen)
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
	if _, err := browser.RequestPreviews(ctx, gallery.UserID, session.SessionID, []string{finished.AssetID}, media.PreviewLarge, previews.PriorityNext); err != nil {
		t.Fatal(err)
	}
	if got := jobs(previews.PriorityNext, true); got != 1 {
		t.Fatalf("%d jobs for a large preview, want 1", got)
	}

	// The session ends while a request is on the way.
	late := gallery.AddPhoto(t, original())
	testsupport.Exec(t, pool, `UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'signed_out' WHERE session_id = $1::uuid`, session.SessionID)
	if photos, err := browser.RequestPreviews(ctx, gallery.UserID, session.SessionID, []string{late.AssetID}, media.PreviewMedium, previews.PriorityOpen); !errors.Is(err, access.ErrSignedOut) || photos != nil {
		t.Fatalf("without a session: %+v, %v", photos, err)
	}
	if got := jobs(previews.PriorityOpen, false); got != 1 {
		t.Fatalf("%d jobs after a request without a session, want the one from before", got)
	}

	jxl := fileAs(media.PreviewJXL, gallery, finished, "large")
	digests := map[string]bool{}
	for _, test := range []struct {
		id        string
		readsJXL  bool
		content   string
		mediaType string
	}{
		{medium, false, "medium", "image/jpeg"},
		{medium, true, "medium", "image/jpeg"},
		{jxl, true, "large", "image/jxl"},
		{jxl, false, "a JPEG of large", "image/jpeg"},
	} {
		delivery, err := browser.OpenPreview(ctx, gallery.UserID, test.id, test.readsJXL)
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(delivery.Reader)
		delivery.Reader.Close() //nolint:errcheck
		if err != nil || string(content) != test.content || delivery.Length != int64(len(test.content)) || delivery.MediaType != test.mediaType {
			t.Fatalf("preview = %q, %+v, %v, want %+v", content, delivery, err, test)
		}
		digests[delivery.SHA256] = true
	}
	if len(digests) != 2 { // The files have the same one in this test.
		t.Fatalf("digests = %v, want another one for the JPEG", digests)
	}
	if delivery, err := browser.OpenPreview(ctx, gallery.UserID, trashedPreview, false); err != nil {
		t.Errorf("preview in the trash: %v", err)
	} else {
		delivery.Reader.Close() //nolint:errcheck
	}
	for name, id := range map[string]string{"foreign": foreignPreview, "withdrawn": folderSmall, "unknown": finished.AssetID, "not an ID": "small"} {
		if _, err := browser.OpenPreview(ctx, gallery.UserID, id, false); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s preview: %v", name, err)
		}
	}

	key, _ := storage.PreviewObjectKey(small, ".jpg")
	if err := store.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.OpenPreview(ctx, gallery.UserID, small, false); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Fatalf("preview without a file: %v", err)
	}
	if _, err := browser.OpenPreview(ctx, gallery.UserID, small, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second time: %v", err)
	}
	if got := jobs(previews.PriorityOpen, true); got != 1 {
		t.Fatalf("%d jobs with the priority of an open photo, want the raised one", got)
	}
}
