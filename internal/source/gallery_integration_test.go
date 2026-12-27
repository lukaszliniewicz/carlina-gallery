//go:build integration

package source_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

// gallery is a library with a folder on this server and one in Nextcloud, and
// the workers that bring their photos in. Only looking at the pictures is left
// out: a photo is whatever comes after the header of a JPEG. A word that begins
// with # is one of its keywords.
type gallery struct {
	pool    *pgxpool.Pool
	session identity.Session
	sources *source.Coordinator
	queue   *jobs.Repository
	cloud   *source.FakeNextcloud
	folder  string
	// server and nextcloud are the IDs of the two sources.
	server, nextcloud string
	inputs            *catalog.SourceInputMaterializer
	reader            *workers.MediaWorker
	// inspect may refuse a photo.
	inspect func(content string) error
}

const cloudFolder = "/Photos"

func newGallery(t *testing.T) *gallery {
	t.Helper()
	ctx := t.Context()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 16, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, "photos")
	if err != nil {
		t.Fatal(err)
	}
	g := &gallery{pool: pool, folder: t.TempDir(), cloud: source.NewFakeNextcloud(cloudFolder),
		session: identity.Session{ID: fixture.Actor.SessionID, User: identity.User{ID: fixture.Actor.UserID}},
		inspect: func(string) error { return nil }}
	identities, accountID := source.ConnectAccountForTest(t, pool, g.session)
	// Nobody wants to wait for the next attempt in a test.
	if g.queue, err = jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 100}); err != nil {
		t.Fatal(err)
	}
	photos, err := catalog.NewWithJobs(pool, g.queue)
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocalStore("schema54.preview.photos", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := catalog.NewSourceInputMaterializer(photos, store)
	if err != nil {
		t.Fatal(err)
	}
	g.sources = source.NewCoordinatorForTest(t, pool, identities, g.folder, g.cloud, inputs)
	g.inputs = inputs
	g.reader, err = workers.NewMedia(photos, g.queue, []storage.ObjectStore{store}, g, workers.MediaOptions{
		WorkerID: "test", Previews: previewsOf(g), PreviewRenderer: g,
	})
	if err != nil {
		t.Fatal(err)
	}
	local, err := g.sources.CreateLocalBinding(ctx, g.session,
		source.CreateLocalBindingInput{LibraryID: fixture.LibraryID, RootID: "photos", RootPath: "/"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	remote, err := g.sources.CreateGrant(ctx, g.session, source.CreateGrantInput{
		ConnectorAccountID: accountID, LibraryID: fixture.LibraryID, RootPath: cloudFolder}, "test")
	if err != nil {
		t.Fatal(err)
	}
	g.server, g.nextcloud = local.Binding.ID, remote.Grant.ID
	return g
}

func previewsOf(g *gallery) *previews.Repository { return previews.New(g.pool, g.queue) }

func (g *gallery) Inspect(_ context.Context, photo media.InspectionSource) (media.Inspection, error) {
	content, err := io.ReadAll(photo.Reader)
	if err == nil {
		err = g.inspect(strings.TrimPrefix(string(content), jpegHeader))
	}
	var details photodetails.Details
	for _, word := range strings.Fields(string(content)) {
		if keyword, is := strings.CutPrefix(word, "#"); is {
			details.Keywords = append(details.Keywords, []string{keyword})
		}
	}
	return media.Inspection{Version: media.InspectionVersion, SourceWidth: 3, SourceHeight: 2, Width: 3, Height: 2, Orientation: 1, Details: details}, err
}

func (g *gallery) RenderPreviews(_ context.Context, photo media.Original, sizes []media.PreviewSize, use func(media.PreviewFile) error) error {
	if _, err := io.Copy(io.Discard, photo.Reader); err != nil {
		return err
	}
	for _, size := range sizes {
		if err := use(media.PreviewFile{Size: size, Width: 3, Height: 2, Reader: strings.NewReader("a preview")}); err != nil {
			return err
		}
	}
	return nil
}

const jpegHeader = "\xff\xd8\xff\xe0"

var photoTime = time.Date(2024, time.May, 6, 7, 8, 9, 0, time.UTC)

// save writes a photo below the folder on the server, or below the one in
// Nextcloud if its name begins with "cloud:". It was taken as many minutes after
// photoTime as age says.
func (g *gallery) save(t *testing.T, name, content string, age int) {
	t.Helper()
	modifiedAt := photoTime.Add(time.Duration(age) * time.Minute)
	if remote, found := strings.CutPrefix(name, "cloud:"); found {
		g.cloud.Put(cloudFolder+"/"+remote, []byte(jpegHeader+content), modifiedAt)
		return
	}
	file := filepath.Join(g.folder, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(jpegHeader+content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, modifiedAt, modifiedAt); err != nil {
		t.Fatal(err)
	}
}

// scan looks through both sources.
func (g *gallery) scan(t *testing.T) {
	t.Helper()
	for _, sourceID := range []string{g.server, g.nextcloud} {
		for state := ""; state != "completed"; {
			scan, err := g.sources.ReconcileBatch(t.Context(), g.session, sourceID, "test")
			if err != nil {
				t.Fatalf("scan a source: %v", err)
			}
			state = scan.State
		}
	}
}

// later lets the time pass that jobs wait for.
func (g *gallery) later(t *testing.T) {
	t.Helper()
	g.exec(t, `UPDATE carlina.jobs SET available_at = clock_timestamp() - interval '1 second' WHERE state = 'queued' AND available_at > clock_timestamp()`)
	g.exec(t, `UPDATE carlina.source_materializations SET completed_at = completed_at - interval '1 hour' WHERE state = 'failed'`)
}

// fetch starts a worker for the imports that can run now, and read one for what
// follows them.
func (g *gallery) fetch(t *testing.T) {
	t.Helper()
	importer, err := workers.NewImports(g.queue, g.sources, g.inputs, workers.SourceOptions{WorkerID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := importer.Run(t.Context(), time.Millisecond, true, io.Discard); err != nil {
		t.Fatalf("import photos: %v", err)
	}
}

func (g *gallery) read(t *testing.T) {
	t.Helper()
	for {
		summary, err := g.reader.RunOnce(t.Context(), 1000)
		if err != nil {
			t.Fatalf("read photos: %v", err)
		}
		if summary.Claimed == 0 {
			return
		}
	}
}

// work does everything until there is nothing left to do.
func (g *gallery) work(t *testing.T) {
	t.Helper()
	g.scan(t)
	for before := -1; ; {
		g.later(t)
		g.fetch(t)
		g.read(t)
		done := number(t, g, `SELECT count(*) FROM carlina.job_attempts`)
		if done == before {
			return
		}
		before = done
	}
}

func (g *gallery) exec(t *testing.T, query string, arguments ...any) {
	t.Helper()
	if _, err := g.pool.Exec(t.Context(), query, arguments...); err != nil {
		t.Fatal(err)
	}
}

func sha256Hex(content string) string {
	digest := sha256.Sum256([]byte(content))
	return hex.EncodeToString(digest[:])
}

func number(t *testing.T, g *gallery, query string, arguments ...any) (count int) {
	t.Helper()
	if err := g.pool.QueryRow(t.Context(), query, arguments...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// photos lists what the gallery shows: the name of each file and its content. A
// photo without a picture is there with an empty content.
func (g *gallery) photos(t *testing.T) map[string]string {
	t.Helper()
	rows, err := g.pool.Query(t.Context(), `
		SELECT CASE source.kind WHEN 'local_readonly' THEN '' ELSE 'cloud:' END, file.path, revision.source_filename, revision.sha256,
			EXISTS (SELECT FROM carlina.previews WHERE revision_id = revision.revision_id)
		FROM carlina.source_objects AS file
		JOIN carlina.source_bindings AS source ON source.source_binding_id = file.source_binding_id
		JOIN carlina.source_assets AS attached ON attached.source_object_id = file.source_object_id
		JOIN carlina.assets AS asset ON asset.asset_id = attached.asset_id
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		WHERE revision.state = 'ready' AND asset.state = 'active' AND carlina.asset_source_permitted(asset.asset_id)`)
	if err != nil {
		t.Fatal(err)
	}
	photos := make(map[string]string)
	var where, file, name, digest string
	var pictured bool
	if _, err := pgx.ForEachRow(rows, []any{&where, &file, &name, &digest, &pictured}, func() error {
		if path.Base(file) != name {
			t.Errorf("the photo %s is called %s", file, name)
		}
		if !pictured {
			digest = ""
		}
		photos[where+strings.TrimPrefix(strings.TrimPrefix(file, cloudFolder), "/")] = digest
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return photos
}

// wantPhotos compares what the gallery shows with names and their contents.
func (g *gallery) wantPhotos(t *testing.T, want map[string]string) {
	t.Helper()
	digests := make(map[string]string, len(want))
	for name, content := range want {
		digests[name] = sha256Hex(jpegHeader + content)
	}
	if got := g.photos(t); !maps.Equal(got, digests) {
		t.Fatalf("the gallery shows %v, want %v", got, digests)
	}
}

// failures lists the photos that were given up, and why.
func (g *gallery) failures(t *testing.T) map[string]string {
	t.Helper()
	rows, err := g.pool.Query(t.Context(), `
		SELECT name, failure FROM carlina.source_objects
		WHERE failed_etag = COALESCE(etag, '') AND handled_version IS DISTINCT FROM version AND state = 'active'`)
	if err != nil {
		t.Fatal(err)
	}
	failures := make(map[string]string)
	var name, reason string
	if _, err := pgx.ForEachRow(rows, []any{&name, &reason}, func() error {
		failures[name] = reason
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return failures
}

func (g *gallery) wantFailures(t *testing.T, want map[string]string) {
	t.Helper()
	if got := g.failures(t); !maps.Equal(got, want) {
		t.Fatalf("given up %v, want %v", got, want)
	}
}
