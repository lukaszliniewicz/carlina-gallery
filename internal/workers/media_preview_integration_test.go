//go:build integration

package workers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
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
	photos   int
	opened   int // how often the worker opened an original
	// fromCamera is what the last picture was to be made of.
	fromCamera atomic.Bool
	// before runs in place of rendering and may refuse it.
	before func(context.Context) error
	// verify makes the renderer compare the original with its checksum.
	verify bool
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
	inspector := fixedInspector{result: media.Inspection{Version: media.InspectionVersion,
		SourceWidth: 3, SourceHeight: 2, Width: 3, Height: 2, Orientation: 1}}
	f.worker, err = NewMedia(f.catalog, f.queue, []storage.ObjectStore{countingStore{f.store, &f.opened}}, inspector, MediaOptions{
		WorkerID: "test", Previews: f.previews, PreviewRenderer: f,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

type countingStore struct {
	storage.ObjectStore
	opened *int
}

func (store countingStore) Open(ctx context.Context, key string, offset, length int64) (storage.ReadResult, error) {
	*store.opened++
	return store.ObjectStore.Open(ctx, key, offset, length)
}

func (f *previewFixture) RenderPreviews(
	ctx context.Context, source media.Original, sizes []media.PreviewSize, encoding media.PreviewEncoding, use func(media.PreviewFile) error,
) error {
	f.fromCamera.Store(source.CameraPicture)
	if err := f.before(ctx); err != nil {
		return err
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, source.Reader); err != nil {
		return err
	}
	if f.verify && hex.EncodeToString(digest.Sum(nil)) != source.SHA256 {
		return &media.InspectionError{Code: "media.source_integrity", Message: "the original is damaged"}
	}
	for _, size := range slices.Backward(sizes) { // the largest first, as the real one does it
		file := media.PreviewFile{Size: size, Width: 3, Height: 2, Reader: strings.NewReader(string(size) + encoding.For(size).Format.Ending())}
		if size == media.PreviewSmall {
			file.Fingerprint = new(uint64(1 << 63))
		}
		if err := use(file); err != nil {
			return err
		}
	}
	return nil
}

// photo adds a photo with a file and asks for its previews.
func (f *previewFixture) photo(t *testing.T) testsupport.Photo {
	t.Helper()
	photo := f.unseenPhoto(t)
	f.request(t, photo)
	return photo
}

// unseenPhoto adds a photo with a file that nobody has looked at.
func (f *previewFixture) unseenPhoto(t *testing.T) testsupport.Photo {
	t.Helper()
	return f.AddPhoto(t, f.original(t))
}

// original writes a file into the store.
func (f *previewFixture) original(t *testing.T) testsupport.Original {
	t.Helper()
	f.photos++
	name := fmt.Sprintf("photo-%d.jpg", f.photos)
	content := []byte("the original of " + name)
	digest := sha256.Sum256(content)
	path := filepath.Join(f.root, "originals", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return testsupport.Original{
		ObjectKey: "originals/" + name, SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(content)), Width: 3, Height: 2,
	}
}

// upload adds a photo that nobody has read yet.
func (f *previewFixture) upload(t *testing.T) (photo testsupport.Photo) {
	t.Helper()
	ingestor, err := catalog.NewIngestor(f.catalog, f.store)
	if err != nil {
		t.Fatal(err)
	}
	f.photos++
	content := fmt.Appendf([]byte("\xff\xd8\xff\xe0"), "upload %d", f.photos)
	added, err := ingestor.Ingest(t.Context(), catalog.UploadRequest{
		MaximumBytes: 1 << 20, LibraryID: f.LibraryID, IdempotencyKey: fmt.Sprintf("upload-%d", f.photos),
		Filename: "photo.jpg", MediaType: "image/jpeg",
	}, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return testsupport.Photo{AssetID: added.AssetID, RevisionID: added.RevisionID}
}

func (f *previewFixture) request(t *testing.T, photo testsupport.Photo) (state previews.State) {
	t.Helper()
	f.in(t, func(tx pgx.Tx) error {
		states, err := previews.Request(t.Context(), tx, []string{photo.AssetID}, media.PreviewMedium, previews.PriorityOpen)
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
		sets, err := previews.ForRevisions(t.Context(), tx, []string{photo.RevisionID})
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

// The pace is one photo at a time, and both photos are open on a screen. The renderer
// waits for the other one, so this ends only if both are made at the same time.
func TestAnOpenedPhotoDoesNotWaitForAPlace(t *testing.T) {
	f := newPreviewFixture(t)
	var both sync.WaitGroup
	both.Add(2)
	f.before = func(ctx context.Context) error {
		both.Done()
		together := make(chan struct{})
		go func() { both.Wait(); close(together) }()
		select {
		case <-together:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the other photo is not made")
		}
	}
	f.photo(t)
	f.photo(t)
	summary, err := f.worker.RunOnce(t.Context(), 2)
	if want := (MediaSummary{Claimed: 2, Succeeded: 2}); err != nil || summary != want {
		t.Fatalf("worker = %+v, %v, want %+v", summary, err, want)
	}
}

// New photos appear before the previews of others are made again, and after what
// somebody or an AI service waits for.
func TestTheOrderOfTheJobsForPhotos(t *testing.T) {
	f := newPreviewFixture(t)
	f.upload(t)
	for _, priority := range []int16{previews.PriorityRest, previews.PriorityAI, previews.PriorityNext, previews.PriorityOpen} {
		photo := f.unseenPhoto(t)
		f.in(t, func(tx pgx.Tx) error {
			_, err := previews.Request(t.Context(), tx, []string{photo.AssetID}, media.PreviewMedium, priority)
			return err
		})
	}
	for _, want := range []struct {
		waited   bool
		kind     string
		priority int16
	}{
		{true, previews.JobKind, previews.PriorityOpen},
		{false, previews.JobKind, previews.PriorityNext},
		{true, "", 0},
		{false, previews.JobKind, previews.PriorityAI},
		{false, mediaInspectionJobKind, 1000},
		{false, previews.JobKind, previews.PriorityRest},
		{false, "", 0},
	} {
		job, _, err := f.worker.claim(t.Context(), want.waited)
		if err != nil || job.Kind != want.kind || job.Priority != want.priority {
			t.Fatalf("claim(%t) = %q with priority %d, %v, want %q with %d", want.waited, job.Kind, job.Priority, err, want.kind, want.priority)
		}
	}
}

// The photo was too much for the memory together with others. Meanwhile, its original
// had to be fetched again.
func TestAPhotoThatRanOutOfMemoryIsReadAlone(t *testing.T) {
	f := newPreviewFixture(t)
	f.photo(t)
	alone := false
	for _, code := range []string{codeWorkerStopped, media.CodeToolResources, "media.input_pending", codeWorkerStopped} {
		if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.jobs SET available_at = now() WHERE state = 'queued'`); err != nil {
			t.Fatal(err)
		}
		job, found, err := f.worker.claim(t.Context(), false)
		if err != nil || !found {
			t.Fatalf("claim() = %t, %v", found, err)
		}
		release, err := f.worker.reserveMemory(t.Context(), job, 1)
		if err != nil {
			t.Fatal(err)
		}
		if free := f.worker.sharedMemory.TryAcquire(1); free == alone {
			t.Fatalf("attempt %d leaves memory for others: %t", job.AttemptCount, free)
		} else if free {
			f.worker.sharedMemory.Release(1)
		}
		release()
		if _, err := f.worker.postpone(t.Context(), job.CurrentLease(), jobs.Failure{Code: code, Retryable: true}); err != nil {
			t.Fatal(err)
		}
		alone = alone || code == media.CodeToolResources
	}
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
		if err != nil || string(content) != string(want)+".jpg" || file.SHA256 != hex.EncodeToString(digest[:]) || file.Bytes != int64(len(content)) {
			t.Fatalf("file = %q, %+v, %v", content, file, err)
		}
	}
	f.run(t, MediaSummary{})
}

func TestPreviewWorkerWritesTheChosenFormat(t *testing.T) {
	f := newPreviewFixture(t)
	before := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	testsupport.Exec(t, f.pool, `INSERT INTO carlina.settings (topic, value) VALUES ('previews', '{"format": "jxl", "quality": "fine", "round": 1}')`)
	waiting, read := f.photo(t), f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	for _, photo := range []testsupport.Photo{before, waiting, read} {
		file, err := f.previews.Authorize(t.Context(), f.UserID, f.set(t, photo).Medium.ID)
		if err != nil {
			t.Fatal(err)
		}
		format := media.PreviewJXL
		if photo == before {
			format = media.PreviewJPEG
		}
		content, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(file.ObjectKey)))
		if err != nil || file.Format != format || filepath.Ext(file.ObjectKey) != format.Ending() || string(content) != "medium"+format.Ending() {
			t.Errorf("file = %q, %+v, %v, want %s", content, file, err, format)
		}
	}
	f.passTime(t, "30 days")
	f.maintain(t)
	if files := f.files(t); len(files) != 6 {
		t.Errorf("files that belong to a photo were deleted: %v", files)
	}
}

// What is made of a RAW photo later shows the picture that it was read from. That for a close
// look is a JPEG in any case.
func TestPreviewWorkerMakesThePictureForACloseLook(t *testing.T) {
	for _, fromCamera := range []bool{false, true} {
		f := newPreviewFixture(t)
		testsupport.Exec(t, f.pool, `INSERT INTO carlina.settings (topic, value) VALUES ('previews', '{"format": "jxl", "quality": "compact", "round": 1}')`)
		photo := f.unseenPhoto(t)
		testsupport.Exec(t, f.pool, `UPDATE carlina.asset_revisions SET camera_picture = $2 WHERE revision_id = $1::uuid`, photo.RevisionID, fromCamera)
		if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			_, err := previews.Request(t.Context(), tx, []string{photo.AssetID}, media.PreviewFull, previews.PriorityOpen)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		f.fromCamera.Store(!fromCamera)
		f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
		if f.fromCamera.Load() != fromCamera {
			t.Errorf("it is made from the camera's picture: %v, want %v", f.fromCamera.Load(), fromCamera)
		}
		set := f.set(t, photo)
		for id, want := range map[string]string{set.Large.ID: "large.jxl", set.Full.ID: "full.jpg"} {
			file, err := f.previews.Authorize(t.Context(), f.UserID, id)
			if err != nil {
				t.Fatal(err)
			}
			if content, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(file.ObjectKey))); err != nil || string(content) != want {
				t.Errorf("file = %q, %v, want %s", content, err, want)
			}
		}
	}
}

// An original may be on the other side of a slow network. It is opened once.
func TestNewPhotoGetsItsPreviewsWhileItIsRead(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.upload(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	if set := f.set(t, photo); set.Small == nil || set.Medium == nil || set.Large != nil || f.opened != 1 {
		t.Fatalf("previews = %+v after opening the original %d times", set, f.opened)
	}
	var fingerprint int64
	if err := f.pool.QueryRow(t.Context(), `SELECT fingerprint FROM carlina.previews WHERE revision_id = $1::uuid AND size = 'small'`,
		photo.RevisionID).Scan(&fingerprint); err != nil || uint64(fingerprint) != 1<<63 {
		t.Errorf("fingerprint = %x, %v", uint64(fingerprint), err)
	}
	f.run(t, MediaSummary{})
	f.passTime(t, "30 days")
	f.maintain(t)
	if files := f.files(t); len(files) != 2 {
		t.Fatalf("files of the new photo: %v", files)
	}
	page, err := photolist.New(f.pool).Page(t.Context(), f.UserID, photolist.Query{Limit: 10})
	if err != nil || len(page.Photos) != 1 || page.Photos[0].Previews.Small == nil || page.Photos[0].Previews.Medium == nil {
		t.Fatalf("list = %+v, %v", page, err)
	}
}

func TestNewVersionOfAPhotoReplacesEveryPreview(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.upload(t)
	f.AddPreview(t, photo, "large")
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	if set := f.set(t, photo); set.Small == nil || set.Medium == nil || set.Large == nil || f.opened != 1 {
		t.Fatalf("previews = %+v after opening the original %d times", set, f.opened)
	}
}

func TestPhotoIsShownWhenItsPreviewsFail(t *testing.T) {
	f := newPreviewFixture(t)
	f.worker.options.JobTimeout = time.Minute
	photo := f.upload(t)
	f.before = func(ctx context.Context) error {
		if end, limited := ctx.Deadline(); !limited || time.Until(end) > 50*time.Second {
			t.Errorf("previews may take until %v, which leaves no time to save what was read", end)
		}
		return &media.RenderError{Code: "media.preview_encode", Message: "preview could not be encoded", Retryable: true}
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	var state string
	if err := f.pool.QueryRow(t.Context(), `SELECT state FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, photo.RevisionID).Scan(&state); err != nil || state != "ready" {
		t.Fatalf("the photo is %q, %v", state, err)
	}
	if set := f.set(t, photo); set != (previews.Set{}) {
		t.Fatalf("previews = %+v", set)
	}
	f.before = func(context.Context) error { return nil }
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	if set := f.set(t, photo); set.Small == nil || set.Medium == nil {
		t.Fatalf("previews = %+v", set)
	}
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
		return &media.RenderError{Code: "media.preview_encode", Message: "preview could not be encoded", Retryable: true}
	}
	var log bytes.Buffer
	f.worker.options.Logger = slog.New(slog.NewTextHandler(&log, nil))
	for range 4 {
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
		time.Sleep(5 * time.Millisecond)
	}
	f.run(t, MediaSummary{Claimed: 1, Dead: 1})
	if job := f.job(t, photo); job.State != jobs.StateDead || job.LastErrorCode != "media.preview_encode" {
		t.Fatalf("job = %+v", job)
	}
	// The log says once why the job has been given up.
	if strings.Count(log.String(), "code=media.preview_encode") != 1 {
		t.Fatalf("log = %s", log.String())
	}
	if state := f.request(t, photo); state != previews.Failed {
		t.Fatalf("state = %q", state)
	}
	f.run(t, MediaSummary{})

	f.before = func(context.Context) error { return nil }
	f.in(t, func(tx pgx.Tx) error {
		_, err := previews.MakeAgain(t.Context(), tx, []string{photo.AssetID})
		return err
	})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
}

// The last attempt fails, but by then the photo has another version. That one has
// not failed.
func TestAFailureDoesNotCountForANewerVersion(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.photo(t)
	broken := &media.RenderError{Code: "media.preview_encode", Message: "preview could not be encoded", Retryable: true}
	f.before = func(context.Context) error { return broken }
	for range 4 {
		f.run(t, MediaSummary{Claimed: 1, Retried: 1})
		time.Sleep(5 * time.Millisecond)
	}
	f.before = func(context.Context) error {
		photo = f.ReplaceOriginal(t, photo.AssetID, f.original(t))
		return broken
	}
	f.run(t, MediaSummary{Claimed: 1, Cancelled: 1})
	if set := f.set(t, photo); set.Failed {
		t.Fatal("the new version counts as failed")
	}
	f.before = func(context.Context) error { return nil }
	if state := f.request(t, photo); state != previews.Waiting {
		t.Fatalf("state = %q", state)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
}

func TestPreviewWorkerWaitsOutAnOutage(t *testing.T) {
	for name, test := range map[string]struct {
		code    string
		prepare func(*testing.T, *previewFixture)
	}{
		"full temporary directory": {"media.temporary_storage", func(_ *testing.T, f *previewFixture) {
			f.before = func(context.Context) error {
				return &media.RenderError{Code: "media.temporary_storage", Retryable: true}
			}
		}},
		"store that takes no files": {"media.preview_store", func(t *testing.T, f *previewFixture) {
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

// A new photo is not to blame either. Nobody reads it again by hand, so it must
// not end as a broken one.
func TestNewPhotoWaitsOutAnOutage(t *testing.T) {
	for _, code := range []string{"media.temporary_storage", "media.tool_unavailable", "media.source_read", "media.tool_resources"} {
		t.Run(code, func(t *testing.T) {
			f := newPreviewFixture(t)
			readable := f.worker.inspector
			f.worker.inspector = fixedInspector{err: &media.InspectionError{Code: code, Message: "it did not work", Retryable: true}}
			photo := f.upload(t)
			again := func() {
				t.Helper()
				if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.jobs SET available_at = now() WHERE kind = 'media.inspect' AND state = 'queued'`); err != nil {
					t.Fatal(err)
				}
			}
			for range 7 {
				again()
				f.run(t, MediaSummary{Claimed: 1, Retried: 1})
			}
			f.worker.inspector = readable
			again()
			f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
			if set := f.set(t, photo); set.Small == nil {
				t.Fatalf("previews = %+v", set)
			}
		})
	}
}

// The worker of a new photo is gone, and another one has so much to do that it does not
// begin again for hours.
func TestAPhotoIsTakenOverWhileOthersAreRead(t *testing.T) {
	f := newPreviewFixture(t)
	abandoned := f.upload(t)
	if _, found, err := f.queue.ClaimKind(t.Context(), "media", mediaInspectionJobKind, "gone"); err != nil || !found {
		t.Fatalf("claimed %t, %v", found, err)
	}
	f.upload(t)
	f.worker.recoverEvery = 0
	readable := f.worker.inspector
	f.worker.inspector = inspectorFunc(func(ctx context.Context, source media.InspectionSource) (media.Inspection, error) {
		if _, err := f.pool.Exec(ctx, `UPDATE carlina.jobs SET lease_expires_at = now() - interval '1 second' WHERE state = 'running' AND lease_owner = 'gone'`); err != nil {
			return media.Inspection{}, err
		}
		return readable.Inspect(ctx, source)
	})
	if summary, err := f.worker.RunOnce(t.Context(), 100); err != nil || summary.Succeeded == 0 {
		t.Fatalf("worker = %+v, %v", summary, err)
	}
	var state string
	if err := f.pool.QueryRow(t.Context(), `
		SELECT state FROM carlina.jobs WHERE kind = 'media.inspect' AND payload ->> 'revision_id' = $1`, abandoned.RevisionID).Scan(&state); err != nil || state == "running" {
		t.Errorf("the job of the photo is %s, %v", state, err)
	}
}

type inspectorFunc func(context.Context, media.InspectionSource) (media.Inspection, error)

func (inspect inspectorFunc) Inspect(ctx context.Context, source media.InspectionSource) (media.Inspection, error) {
	return inspect(ctx, source)
}

func TestStoppedWorkersDoNotUseUpTheAttemptsOfANewPhoto(t *testing.T) {
	f := newPreviewFixture(t)
	f.upload(t)
	for range 7 {
		ctx, stop := context.WithCancel(t.Context())
		f.before = func(ctx context.Context) error { stop(); return ctx.Err() }
		if _, err := f.pool.Exec(ctx, `UPDATE carlina.jobs SET available_at = now() WHERE state = 'queued'`); err != nil {
			t.Fatal(err)
		}
		if summary, _ := f.worker.RunOnce(ctx, 1); summary.Retried != 1 {
			t.Fatalf("worker = %+v", summary)
		}
	}
	var failures int
	if err := f.pool.QueryRow(t.Context(), `SELECT failure_count FROM carlina.jobs WHERE kind = 'media.inspect'`).Scan(&failures); err != nil || failures != 0 {
		t.Fatalf("%d attempts are used up, %v", failures, err)
	}
}

func TestPreviewWorkerWaitsForAnOriginalFromAFolder(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.AddFolderPhoto(t, testsupport.Original{SHA256: hex.EncodeToString(make([]byte, 32)), Bytes: 11, Width: 3, Height: 2})
	if err := testsupport.SaveImportLimits(t.Context(), f.pool, 1<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := f.catalog.RegisterSourceInputBudget(t.Context(), "photos"); err != nil {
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

// folderPhotoWithACopy adds a photo of a folder whose original has just been fetched. It
// returns the ID of the temporary copy as well.
func (f *previewFixture) folderPhotoWithACopy(t *testing.T) (testsupport.Photo, string) {
	t.Helper()
	f.photos++
	content := folderOriginal(f.photos)
	digest := sha256.Sum256(content)
	photo := f.AddFolderPhoto(t, testsupport.Original{SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(content)), Width: 3, Height: 2})
	if err := testsupport.SaveImportLimits(t.Context(), f.pool, 1<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := f.catalog.RegisterSourceInputBudget(t.Context(), "photos"); err != nil {
		t.Fatal(err)
	}
	return photo, f.fetch(t, photo, content)
}

func folderOriginal(number int) []byte {
	return fmt.Appendf([]byte("\xff\xd8\xff\xe0"), "the original of photo %d in the folder", number)
}

// fetch does what the job does that fetches the original of a photo.
func (f *previewFixture) fetch(t *testing.T, photo testsupport.Photo, content []byte) (inputID string) {
	t.Helper()
	job, found, err := f.queue.ClaimKind(t.Context(), "source", "source.input", "fetcher")
	if err != nil || !found {
		t.Fatalf("nobody asked for the original: %v", err)
	}
	digest := sha256.Sum256(content)
	request := catalog.SourceInputRequest{RevisionID: photo.RevisionID, SHA256: hex.EncodeToString(digest[:])}
	if err := f.pool.QueryRow(t.Context(), `
		SELECT materialization.materialization_id::text, object.source_object_id::text, materialization.asset_id::text,
			materialization.library_id::text, 'photos', materialization.source_version, object.content_length, object.media_type, object.name
		FROM carlina.source_materializations AS materialization
		JOIN carlina.source_objects AS object USING (source_object_id)
		WHERE materialization.revision_id = $1::uuid`, photo.RevisionID).Scan(
		&request.MaterializationID, &request.SourceObjectID, &request.AssetID, &request.LibraryID, &request.BackendKey,
		&request.Version, &request.Bytes, &request.MediaType, &request.Filename,
	); err != nil {
		t.Fatal(err)
	}
	if err := f.inputs(t).Reacquire(t.Context(), job.CurrentLease(), request, io.NopCloser(bytes.NewReader(content))); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(t.Context(), `SELECT input_id::text FROM carlina.source_revision_inputs WHERE revision_id = $1::uuid`,
		photo.RevisionID).Scan(&inputID); err != nil {
		t.Fatal(err)
	}
	return inputID
}

func (f *previewFixture) inputs(t *testing.T) *catalog.SourceInputMaterializer {
	t.Helper()
	materializer, err := catalog.NewSourceInputMaterializer(f.catalog, f.store)
	if err != nil {
		t.Fatal(err)
	}
	return materializer
}

// Nobody forces the temporary copy of an original onto the disk. After a power cut it can
// be gone, empty or wrong, although the database says that it is ready.
func TestALostCopyOfAnOriginalIsFetchedAgain(t *testing.T) {
	for name, lose := range map[string]func(path string) error{
		"gone":  os.Remove,
		"empty": func(path string) error { return os.Truncate(path, 0) },
		"wrong": func(path string) error {
			return os.WriteFile(path, bytes.ToUpper(folderOriginal(1)), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPreviewFixture(t)
			// The renderer of the fixture does not look at the bytes, the real one does.
			f.verify = true
			photo, inputID := f.folderPhotoWithACopy(t)
			if err := lose(filepath.Join(f.root, "inputs", inputID, "original")); err != nil {
				t.Fatal(err)
			}
			again := func() {
				if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.jobs SET available_at = now() WHERE kind = 'media.preview'`); err != nil {
					t.Fatal(err)
				}
			}
			f.request(t, photo)
			f.run(t, MediaSummary{Claimed: 1, Retried: 1})
			if job := f.job(t, photo); job.State != jobs.StateQueued || job.FailureCount != 1 || job.LastErrorCode != "media.source_input_lost" {
				t.Fatalf("job = %+v", job)
			}

			// The next attempt asks for the original again and waits for it.
			again()
			f.run(t, MediaSummary{Claimed: 1, Retried: 1})
			if job := f.job(t, photo); job.LastErrorCode != "media.input_pending" {
				t.Fatalf("job = %+v", job)
			}
			if reclaimed, err := f.inputs(t).Reclaim(t.Context()); err != nil || reclaimed != 1 {
				t.Fatalf("Reclaim() = %d, %v; want the lost copy", reclaimed, err)
			}
			if next := f.fetch(t, photo, folderOriginal(f.photos)); next == inputID {
				t.Fatal("the new copy has the ID of the lost one")
			}
			again()
			f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
			if set := f.set(t, photo); set.Small == nil {
				t.Fatalf("previews = %+v", set)
			}
		})
	}
}

// The copy of a new photo has served its purpose when the photo is read and has its
// previews. Otherwise it stays for a while, because the next job needs it.
func TestACopyThatNobodyNeedsAnyMoreGoesAtOnce(t *testing.T) {
	for name, finished := range map[string]bool{"finished": true, "released": false} {
		t.Run(name, func(t *testing.T) {
			f := newPreviewFixture(t)
			photo, _ := f.folderPhotoWithACopy(t)
			f.request(t, photo)
			job, found, err := f.queue.ClaimKind(t.Context(), "media", "media.preview", "test")
			if err != nil || !found {
				t.Fatalf("claimed %t, %v", found, err)
			}
			input, err := f.catalog.AcquireRevisionSourceInput(t.Context(), job.CurrentLease(), photo.RevisionID)
			if err != nil || input.Hold == nil {
				t.Fatalf("input = %+v, %v", input, err)
			}
			want, release := 0, f.catalog.ReleaseSourceInput
			if finished {
				want, release = 1, f.catalog.FinishSourceInput
			}
			if reclaimed, err := f.inputs(t).Reclaim(t.Context()); err != nil || reclaimed != 0 {
				t.Fatalf("Reclaim() of an input in use = %d, %v", reclaimed, err)
			}
			if err := release(t.Context(), *input.Hold); err != nil {
				t.Fatal(err)
			}
			if reclaimed, err := f.inputs(t).Reclaim(t.Context()); err != nil || reclaimed != want {
				t.Fatalf("Reclaim() = %d, %v; want %d", reclaimed, err, want)
			}
		})
	}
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

func (f *previewFixture) maintain(t *testing.T) {
	t.Helper()
	f.worker.upkeep = previewUpkeep{}
	if err := f.worker.MaintainPreviews(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (f *previewFixture) passTime(t *testing.T, interval string) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `UPDATE carlina.preview_files_to_delete SET delete_after = delete_after - $1::interval`, interval); err != nil {
		t.Fatal(err)
	}
}

func TestCrashBeforePublishingLeavesNoFiles(t *testing.T) {
	f := newPreviewFixture(t)
	f.photo(t)
	job, found, err := f.queue.ClaimKind(t.Context(), "media", previews.JobKind, "crash")
	if err != nil || !found {
		t.Fatalf("claim = %t, %v", found, err)
	}
	work, err := f.previews.Load(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	// The worker ends here: the files are written and nothing is published.
	if _, err := f.worker.makePictures(t.Context(), f.store, work, media.Original{Reader: strings.NewReader("")}); err != nil {
		t.Fatal(err)
	}
	f.passTime(t, "23 hours")
	f.maintain(t)
	if files := f.files(t); len(files) != 2 {
		t.Fatalf("files before a day has passed: %v", files)
	}
	f.passTime(t, "1 hour")
	f.maintain(t)
	if files := f.files(t); len(files) != 0 {
		t.Fatalf("files left behind: %v", files)
	}
	var listed int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.preview_files_to_delete`).Scan(&listed); err != nil || listed != 0 {
		t.Fatalf("%d files still on the list, %v", listed, err)
	}
}

func TestReplacedAndForgottenFilesStayForAWeek(t *testing.T) {
	f := newPreviewFixture(t)
	photo := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.in(t, func(tx pgx.Tx) error {
		_, err := previews.MakeAgain(t.Context(), tx, []string{photo.AssetID})
		return err
	})
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	f.passTime(t, "6 days")
	f.maintain(t)
	if files := f.files(t); len(files) != 4 {
		t.Fatalf("replaced files after six days: %v", files)
	}
	f.in(t, func(tx pgx.Tx) error { return previews.Forget(t.Context(), tx, []string{photo.AssetID}) })
	f.passTime(t, "1 day")
	f.maintain(t)
	if files := f.files(t); len(files) != 2 {
		t.Fatalf("files after the first week: %v", files)
	}
	// One of the files is already gone, which is as good as deleted.
	if err := os.Remove(f.files(t)[0]); err != nil {
		t.Fatal(err)
	}
	f.passTime(t, "6 days")
	f.maintain(t)
	if files := f.files(t); len(files) != 0 {
		t.Fatalf("files after the second week: %v", files)
	}
}

func TestMaintainPreviewsWaitsBetweenRounds(t *testing.T) {
	f := newPreviewFixture(t)
	f.maintain(t)
	if wait := time.Until(f.worker.upkeep.topUp); wait < 9*time.Minute {
		t.Fatalf("a complete library is looked at again after %s", wait)
	}
	photo := f.photo(t)
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	if err := f.previews.MissingFile(t.Context(), f.set(t, photo).Small.ID); err != nil {
		t.Fatal(err)
	}
	f.run(t, MediaSummary{Claimed: 1, Succeeded: 1})
	added := f.AddPhoto(t, testsupport.Original{ObjectKey: "originals/photo2.jpg", SHA256: hex.EncodeToString(make([]byte, 32)), Bytes: 1, Width: 3, Height: 2})
	f.maintain(t)
	if wait := time.Until(f.worker.upkeep.topUp); wait > time.Minute {
		t.Fatalf("a library with missing previews is looked at again after %s", wait)
	}
	if job := f.job(t, added); job.State != jobs.StateQueued || job.Priority != 100 {
		t.Fatalf("job = %+v", job)
	}
}
