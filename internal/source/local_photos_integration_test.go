//go:build integration

package source

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// serverPhotos is a folder on the server with imported photos.
type serverPhotos struct {
	pool        *pgxpool.Pool
	coordinator *Coordinator
	session     identity.Session
	bindingID   string
	root        string
	assets      map[string]string // by name
}

func openServerPhotos(t *testing.T, names ...string) *serverPhotos {
	t.Helper()
	pool, fixture, session := importLimitTestPool(t)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	photos := &serverPhotos{pool: pool, session: session, root: t.TempDir(), assets: map[string]string{}}
	photos.coordinator, err = NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{LocalRoots: localRootsForTest(t, photos.root)})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		photos.write(t, name, "content of "+name)
	}
	created, err := photos.coordinator.CreateLocalBinding(t.Context(), session,
		CreateLocalBindingInput{LibraryID: fixture.LibraryID, RootID: "photos", RootPath: "/"}, "server-photos")
	if err != nil {
		t.Fatal(err)
	}
	photos.bindingID = created.Binding.ID
	photos.scan(t)
	var storeID string
	if err := pool.QueryRow(t.Context(), `
		SELECT preview_store_id::text FROM carlina.libraries WHERE library_id = $1::uuid`, fixture.LibraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		photos.assets[name] = importWithoutFile(t, pool, storeID, "/"+name)
	}
	return photos
}

func (photos *serverPhotos) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(photos.root, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (photos *serverPhotos) scan(t *testing.T) {
	t.Helper()
	scan, err := photos.coordinator.ReconcileBatch(t.Context(), photos.session, photos.bindingID, "server-photos")
	if err != nil || scan.State != "completed" {
		t.Fatalf("scan the folder = %+v, %v", scan, err)
	}
	if _, err := photos.pool.Exec(t.Context(), `
		UPDATE carlina.source_preparations SET state = 'cancelled', completed_at = clock_timestamp() WHERE state = 'queued'`); err != nil {
		t.Fatal(err)
	}
}

func (photos *serverPhotos) assert(t *testing.T, when, name, path string, visible bool) {
	t.Helper()
	var gotPath string
	var gotVisible bool
	if err := photos.pool.QueryRow(t.Context(), `
		SELECT file.path, carlina.asset_source_permitted(attached.asset_id)
		FROM carlina.source_assets AS attached JOIN carlina.source_objects AS file USING (source_object_id)
		WHERE attached.asset_id = $1::uuid`, photos.assets[name]).Scan(&gotPath, &gotVisible); err != nil {
		t.Fatal(err)
	}
	if gotPath != path || gotVisible != visible {
		t.Errorf("%s: the photo of %s is at %s and visible=%t, want %s and %t", when, name, gotPath, gotVisible, path, visible)
	}
}

func (photos *serverPhotos) open(t *testing.T, name string) (string, error) {
	t.Helper()
	var objectID string
	if err := photos.pool.QueryRow(t.Context(), `
		SELECT source_object_id::text FROM carlina.source_assets WHERE asset_id = $1::uuid`, photos.assets[name]).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	original, err := photos.coordinator.OpenOriginal(t.Context(), photos.session, photos.bindingID, objectID, OriginalRequest{Method: "GET"})
	if err != nil {
		return "", err
	}
	defer original.Body.Close() //nolint:errcheck
	content, err := io.ReadAll(original.Body)
	return string(content), err
}

// Scans used to recognise files in another way. The photos stay the same ones,
// visible and without being read again, unless a file was edited meanwhile.
func TestPhotosOfTheServerSurviveTheUpdate(t *testing.T) {
	photos := openServerPhotos(t, "same.jpg", "edited.jpg")
	if _, err := photos.pool.Exec(t.Context(), `
		UPDATE carlina.source_objects SET external_id = 'local-v1-' || md5(path), etag = '"local-v1-' || md5(path) || '"' WHERE NOT is_collection`); err != nil {
		t.Fatal(err)
	}
	if _, err := photos.pool.Exec(t.Context(), `UPDATE carlina.source_objects SET handled_version = version`); err != nil {
		t.Fatal(err)
	}
	photos.write(t, "edited.jpg", "something longer than before")
	if content, err := photos.open(t, "same.jpg"); err != nil || content != "content of same.jpg" {
		t.Errorf("original before the first scan = %q, %v", content, err)
	}
	if _, err := photos.open(t, "edited.jpg"); !errors.Is(err, ErrChanged) {
		t.Errorf("edited original before the first scan = %v, want ErrChanged", err)
	}
	photos.scan(t)
	photos.assert(t, "after the update", "same.jpg", "/same.jpg", true)
	photos.assert(t, "after the update", "edited.jpg", "/edited.jpg", false)
	photos.scan(t)
	photos.assert(t, "after another scan", "same.jpg", "/same.jpg", true)
}

func TestPhotosFollowTheirFilesOnTheServer(t *testing.T) {
	photos := openServerPhotos(t, "a.jpg", "b.jpg", "c.jpg", "d.jpg")
	path := func(name string) string { return filepath.Join(photos.root, name) }
	// A backup with hard links.
	if err := os.Link(path("a.jpg"), path("a.backup.jpg")); err != nil {
		t.Fatal(err)
	}
	// Two files swap their names.
	if err := errors.Join(os.Rename(path("b.jpg"), path("x")), os.Rename(path("c.jpg"), path("b.jpg")), os.Rename(path("x"), path("c.jpg"))); err != nil {
		t.Fatal(err)
	}
	// A program saves by writing another file.
	photos.write(t, "d.new", "edited")
	if err := os.Rename(path("d.new"), path("d.jpg")); err != nil {
		t.Fatal(err)
	}
	photos.scan(t)
	photos.assert(t, "a file with a second name", "a.jpg", "/a.jpg", true)
	photos.assert(t, "swapped names", "b.jpg", "/c.jpg", true)
	photos.assert(t, "swapped names", "c.jpg", "/b.jpg", true)
	photos.assert(t, "a replaced file", "d.jpg", "/d.jpg", false)

	// Another file at the place of a deleted one is another photo, unless it is
	// the same again.
	content, err := os.ReadFile(path("a.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path("a.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(path("a.jpg")), os.Remove(path("a.backup.jpg")), os.Remove(path("b.jpg"))); err != nil {
		t.Fatal(err)
	}
	photos.scan(t)
	photos.assert(t, "a deleted file", "a.jpg", "/a.jpg", false)
	photos.write(t, "a.jpg", string(content))
	photos.write(t, "b.jpg", "another photo")
	if err := os.Chtimes(path("a.jpg"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	photos.scan(t)
	var restored, reused bool
	if err := photos.pool.QueryRow(t.Context(), `
		SELECT bool_or(attached.asset_id = $1::uuid AND file.state = 'active'), bool_or(attached.asset_id = $2::uuid AND file.state = 'active')
		FROM carlina.source_assets AS attached JOIN carlina.source_objects AS file USING (source_object_id)`,
		photos.assets["a.jpg"], photos.assets["c.jpg"]).Scan(&restored, &reused); err != nil {
		t.Fatal(err)
	}
	if !restored || reused {
		t.Errorf("a file from a backup found its photo again=%t, another file took one over=%t", restored, reused)
	}
}
