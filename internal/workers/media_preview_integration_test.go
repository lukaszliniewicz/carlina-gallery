//go:build integration

package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// previewFixture is a gallery with a worker whose renderer writes the name of
// the size instead of a picture.
type previewFixture struct {
	*testsupport.Gallery
	pool     *pgxpool.Pool
	catalog  *catalog.Repository
	queue    *jobs.Repository
	previews *previews.Repository
	store    *storage.LocalStore
	root     string
	worker   *MediaWorker
	// before runs in place of rendering and may refuse it.
	before func(context.Context) error
}

func newPreviewFixture(t *testing.T) *previewFixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &previewFixture{pool: pool, root: t.TempDir(), before: func(context.Context) error { return nil }}
	if f.queue, err = jobs.New(pool, jobs.Options{LeaseDuration: time.Minute, RetryBase: time.Millisecond, RetryMax: time.Millisecond, ReapLimit: 100}); err != nil {
		t.Fatal(err)
	}
	if f.catalog, err = catalog.NewWithJobs(pool, f.queue); err != nil {
		t.Fatal(err)
	}
	if f.store, err = storage.NewLocalStore("photos", f.root); err != nil {
		t.Fatal(err)
	}
	f.Gallery = testsupport.NewGallery(t, pool, "photos")
	f.previews = previews.New(pool, f.queue)
	f.worker, err = NewMedia(f.catalog, f.queue, []storage.ObjectStore{f.store}, fixedInspector{}, MediaOptions{
		WorkerID: "test", Previews: f.previews, PreviewRenderer: f,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *previewFixture) RenderPreviews(
	ctx context.Context, source media.DerivativeSource, sizes []media.PreviewSize, use func(media.PreviewFile) error,
) error {
	if err := f.before(ctx); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, source.Reader); err != nil {
		return err
	}
	for _, size := range sizes {
		if err := use(media.PreviewFile{Size: size, Width: 3, Height: 2, Reader: bytes.NewReader([]byte(size))}); err != nil {
			return err
		}
	}
	return nil
}

// photo adds a photo with a file and asks for its previews.
func (f *previewFixture) photo(t *testing.T) testsupport.Photo {
	t.Helper()
	content := []byte("an original")
	digest := sha256.Sum256(content)
	photo := f.AddPhoto(t, testsupport.Original{
		ObjectKey: "originals/photo.jpg", SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(content)), Width: 3, Height: 2,
	})
	path := filepath.Join(f.root, "originals", "photo.jpg")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	f.request(t, photo)
	return photo
}

func (f *previewFixture) request(t *testing.T, photo testsupport.Photo) (state previews.State) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error {
		states, err := f.previews.Request(t.Context(), tx, []string{photo.AssetID}, false, previews.PriorityOpen)
		state = states[photo.AssetID]
		return err
	})
	return state
}

func (f *previewFixture) in(t *testing.T, change func(pgx.Tx) error) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), f.pool, change); err != nil {
		t.Fatal(err)
	}
}

func (f *previewFixture) run(t *testing.T, want MediaSummary) {
	t.Helper()
	summary, err := f.worker.RunOnce(t.Context(), 1)
	if err != nil || summary != want {
		t.Fatalf("worker = %+v, %v, want %+v", summary, err, want)
	}
}

func (f *previewFixture) set(t *testing.T, photo testsupport.Photo) (set previews.Set) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error {
		sets, err := f.previews.ForRevisions(t.Context(), tx, []string{photo.RevisionID})
		set = sets[photo.RevisionID]
		return err
	})
	return set
}

// job returns the last job of a photo.
func (f *previewFixture) job(t *testing.T, photo testsupport.Photo) jobs.Job {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(t.Context(), `
		SELECT job_id::text FROM carlina.jobs WHERE kind = 'media.preview' AND payload ->> 'asset_id' = $1
		ORDER BY created_at DESC LIMIT 1`, photo.AssetID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	job, err := f.queue.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// files returns the names of the preview files in the store.
func (f *previewFixture) files(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.root, "previews", "*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestPreviewWorkerPublishesFiles(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	set := f.set(t, photo)
	if set.Small == nil || set.Medium == nil || set.Large != nil || set.Small.Width != 3 || set.Small.Height != 2 {
		t.Fatalf("previews = %+v", set)
	}
	for want, preview := range map[media.PreviewSize]*previews.Preview{media.PreviewSmall: set.Small, media.PreviewMedium: set.Medium} {
		file, err := f.previews.Authorize(t.Context(), f.UserID, preview.ID)
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(file.ObjectKey)))
		digest := sha256.Sum256(content)
		if err != nil || string(content) != string(want) || file.SHA256 != hex.EncodeToString(digest[:]) || file.Bytes != int64(len(content)) {
			t.Fatalf("file = %q, %+v, %v", content, file, err)
		}
	}
	f.run(t, MediaSummary{})
}

func TestPreviewWorkerDropsAPhotoThatChangedMeanwhile(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.photo(t)
	f.before = func(context.Context) error { f.SetTrashed(t, photo.AssetID, true); return nil }
	f.run(t, MediaSummary{Claimed: 1, Cancelled: 1})
	if set := f.set(t, photo); set != (previews.Set{}) {
		t.Fatalf("previews = %+v", set)
	}
	// The files are there, and on the list of files to delete.
	var listed int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.preview_files_to_delete`).Scan(&listed); err != nil || listed != 2 || len(f.files(t)) != 2 {
		t.Fatalf("%d files, %d on the list, %v", len(f.files(t)), listed, err)
	}
	// It comes back from the trash and is not blocked by the old job.
	f.SetTrashed(t, photo.AssetID, false)
	f.before = func(context.Context) error { return nil }
	f.request(t, photo)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
}

func TestPreviewWorkerGivesUpOnABadPhoto(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.photo(t)
	f.before = func(context.Context) error {
		return &media.DerivativeError{Code: "media.derivative_encode", Message: "media derivative could not be encoded", Retryable: true}
	}
	for range 4 {
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
		time.Sleep(5 * time.Millisecond)
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	if job := f.job(t, photo); job.State != jobs.StateDead || job.LastErrorCode != "media.derivative_encode" {
		t.Fatalf("job = %+v", job)
	}
	if state := f.request(t, photo); state != previews.Failed {
		t.Fatalf("state = %q", state)
	}
	f.run(t, MediaSummary{})

	f.before = func(context.Context) error { return nil }
	f.in(t, func(tx pgx.Tx) error {
		_, err := f.previews.MakeAgain(t.Context(), tx, []string{photo.AssetID})
		return err
	})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
}

func TestPreviewWorkerWaitsOutAnOutage(t *testing.T) {
	for name, test := range map[string]struct {
		code    string
		prepare func(*testing.T, *previewFixture)
	}{
		"full temporary directory": {"media.temporary_storage", func(_ *testing.T, f *previewFixture) {
			f.before = func(context.Context) error {
				return &media.DerivativeError{Code: "media.temporary_storage", Retryable: true}
			}
		}},
		"store that takes no files": {"media.derivative_store", func(t *testing.T, f *previewFixture) {
			if err := os.WriteFile(filepath.Join(f.root, "previews"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"unavailable input": {"media.source_input_unavailable", func(_ *testing.T, f *previewFixture) {
			f.before = func(context.Context) error { return catalog.ErrSourceInputUnavailable }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPreviewFixture(t)
			photo := f.photo(t)
			test.prepare(t, f)
			// More often than the job has attempts.
			for range 7 {
				f.request(t, photo)
				f.run(t, MediaSummary{Claimed: 1, Retried: 1})
			}
			job := f.job(t, photo)
			if job.State != jobs.StateQueued || job.FailureCount != 0 || job.LastErrorCode != test.code {
				t.Fatalf("job = %+v", job)
			}
			if wait := time.Until(job.AvailableAt); wait < 30*time.Second {
				t.Fatalf("the job tries again after %s", wait)
			}
		})
	}
}

func TestPreviewWorkerWaitsForAnOriginalFromAFolder(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.AddFolderPhoto(t, testsupport.Original{SHA256: hex.EncodeToString(make([]byte, 32)), Bytes: 11, Width: 3, Height: 2})
	if err := f.catalog.ConfigureSourceInputBudget(t.Context(), "photos", 1<<20, 8, 10); err != nil {
		t.Fatal(err)
	}
	for range 7 {
		f.request(t, photo)
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
	}
	if job := f.job(t, photo); job.State != jobs.StateQueued || job.FailureCount != 0 || job.LastErrorCode != "media.input_pending" {
		t.Fatalf("job = %+v", job)
	}
	f.WithdrawFolder(t)
	if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.jobs SET available_at = now() WHERE kind = 'media.preview'`); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Cancelled: 1})
}

func TestPreviewWorkerThatStopsKeepsTheAttempts(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.photo(t)
	ctx, stop := context.WithCancel(t.Context())
	f.before = func(ctx context.Context) error { stop(); return ctx.Err() }
	summary, _ := f.worker.RunOnce(ctx, 1)
	if job := f.job(t, photo); summary.Retried != 1 || job.State != jobs.StateQueued || job.FailureCount != 0 || job.LastErrorCode != "media.worker_stopped" {
		t.Fatalf("worker = %+v, job = %+v", summary, job)
	}
}
