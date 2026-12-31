//go:build integration

package catalog

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestManagedLocalIngestAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	repository, err := New(pool)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "itest.originals." + suffix
	var storeID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, storeKey).Scan(&storeID); err != nil {
		t.Fatalf("insert integration store: %v", err)
	}
	libraryKey := "itest.library." + suffix
	if _, err := testsupport.InsertLibrary(ctx, pool, libraryKey,
		"Integration test library", storeID, ""); err != nil {
		t.Fatalf("insert integration library fixture: %v", err)
	}
	library, err := repository.GetLibraryByKey(ctx, libraryKey)
	if err != nil || library.OriginalStoreKey != storeKey {
		t.Fatalf("GetLibraryByKey() = %+v, %v", library, err)
	}
	localStore, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "originals"))
	if err != nil {
		t.Fatalf("storage.NewLocalStore() error = %v", err)
	}
	ingestor, err := NewIngestor(repository, localStore)
	if err != nil {
		t.Fatalf("NewIngestor() error = %v", err)
	}
	fixture := pngFixture(t, color.NRGBA{R: 120, G: 40, B: 200, A: 255})
	request := UploadRequest{
		MaximumBytes: 1 << 20,
		LibraryID:    library.ID, IdempotencyKey: "itest:" + suffix + ":first",
		Filename: "carlina.png", MediaType: "image/png",
	}
	first, err := ingestor.Ingest(ctx, request, bytes.NewReader(fixture))
	if err != nil || !first.Created || first.AssetID == "" || first.RevisionID == "" || first.JobID == "" {
		t.Fatalf("Ingest() = %+v, %v", first, err)
	}
	replay, err := ingestor.Ingest(ctx, request, bytes.NewReader(fixture))
	if err != nil || replay.Created || replay.AssetID != first.AssetID || replay.RevisionID != first.RevisionID ||
		replay.JobID != first.JobID || !replay.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("Ingest(replay) = %+v, %v", replay, err)
	}

	duplicateRequest := request
	duplicateRequest.IdempotencyKey += ":duplicate"
	duplicate, err := ingestor.Ingest(ctx, duplicateRequest, bytes.NewReader(fixture))
	if err != nil || !duplicate.Created || duplicate.AssetID == first.AssetID || duplicate.BlobID != first.BlobID {
		t.Fatalf("Ingest(duplicate bytes) = %+v, %v", duplicate, err)
	}
	// The same bytes are a NEF for one person and a DNG for the next.
	for _, name := range []string{"photo.nef", "photo.dng"} {
		again := request
		again.IdempotencyKey, again.Filename, again.MediaType = "itest:"+suffix+":"+name, name, ""
		if result, err := ingestor.Ingest(ctx, again, strings.NewReader("II*\x00a photo from a camera")); err != nil || !result.Created {
			t.Fatalf("Ingest(%s) = %+v, %v", name, result, err)
		}
	}
	conflicting := pngFixture(t, color.NRGBA{R: 10, G: 220, B: 50, A: 255})
	if _, err := ingestor.Ingest(ctx, request, bytes.NewReader(conflicting)); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("Ingest(conflicting replay) error = %v", err)
	}

	var assetCount, revisionCount, blobCount, ingestCount, jobCount int
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.assets WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.asset_revisions WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.blobs WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.managed_ingests WHERE library_id = $1::uuid),
			(SELECT count(*) FROM carlina.jobs WHERE job_id IN ($2::uuid, $3::uuid))
	`, library.ID, first.JobID, duplicate.JobID).Scan(
		&assetCount, &revisionCount, &blobCount, &ingestCount, &jobCount,
	); err != nil {
		t.Fatalf("read managed ingest effects: %v", err)
	}
	if assetCount != 4 || revisionCount != 4 || blobCount != 2 || ingestCount != 4 || jobCount != 2 {
		t.Fatalf("effect counts assets=%d revisions=%d blobs=%d ingests=%d jobs=%d",
			assetCount, revisionCount, blobCount, ingestCount, jobCount)
	}
	var jobQueue, jobKind, revisionID string
	var jobPriority int16
	if err := pool.QueryRow(ctx, `
		SELECT queue, kind, payload->>'revision_id', priority
		FROM carlina.jobs WHERE job_id = $1::uuid
	`, first.JobID).Scan(&jobQueue, &jobKind, &revisionID, &jobPriority); err != nil {
		t.Fatalf("read media inspection job: %v", err)
	}
	if jobQueue != "media" || jobKind != "media.inspect" || revisionID != first.RevisionID ||
		jobPriority != mediaInspectionPriority {
		t.Fatalf("inspection job = queue %q kind %q revision %q priority %d",
			jobQueue, jobKind, revisionID, jobPriority)
	}
	if _, err := localStore.Stat(ctx, first.ObjectKey); err != nil {
		t.Fatalf("committed original Stat() error = %v", err)
	}

	concurrentFixture := pngFixture(t, color.NRGBA{R: 220, G: 120, B: 10, A: 255})
	concurrentRequest := request
	concurrentRequest.IdempotencyKey = "itest:" + suffix + ":concurrent"
	const contenders = 8
	results := make(chan IngestResult, contenders)
	errorsFound := make(chan error, contenders)
	var group sync.WaitGroup
	for range contenders {
		group.Add(1)
		go func() {
			defer group.Done()
			result, err := ingestor.Ingest(ctx, concurrentRequest, bytes.NewReader(concurrentFixture))
			if err != nil {
				errorsFound <- err
				return
			}
			results <- result
		}()
	}
	group.Wait()
	close(results)
	close(errorsFound)
	for err := range errorsFound {
		t.Errorf("concurrent Ingest() error = %v", err)
	}
	var canonical IngestResult
	createdCount := 0
	resultCount := 0
	for result := range results {
		resultCount++
		if result.Created {
			createdCount++
		}
		if canonical.AssetID == "" {
			canonical = result
			continue
		}
		if result.AssetID != canonical.AssetID || result.RevisionID != canonical.RevisionID ||
			result.BlobID != canonical.BlobID || result.JobID != canonical.JobID ||
			!result.CreatedAt.Equal(canonical.CreatedAt) {
			t.Errorf("concurrent effect differs: first=%+v result=%+v", canonical, result)
		}
	}
	if resultCount != contenders || createdCount != 1 {
		t.Fatalf("concurrent results=%d created=%d, want %d and 1", resultCount, createdCount, contenders)
	}

	otherKey := "itest.other." + suffix
	if _, err := testsupport.InsertLibrary(ctx, pool, otherKey,
		"Other integration library", storeID, ""); err != nil {
		t.Fatalf("insert other integration library fixture: %v", err)
	}
	otherLibrary, err := repository.GetLibraryByKey(ctx, otherKey)
	if err != nil {
		t.Fatalf("GetLibraryByKey(other) error = %v", err)
	}
	otherRequest := request
	otherRequest.LibraryID = otherLibrary.ID
	other, err := ingestor.Ingest(ctx, otherRequest, bytes.NewReader(fixture))
	if err != nil || !other.Created || other.AssetID == first.AssetID || other.JobID == first.JobID {
		t.Fatalf("Ingest(same key in other library) = %+v, %v", other, err)
	}
}

func pngFixture(t *testing.T, value color.NRGBA) []byte {
	t.Helper()
	fixture := image.NewNRGBA(image.Rect(0, 0, 4, 3))
	for y := range 3 {
		for x := range 4 {
			fixture.SetNRGBA(x, y, value)
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, fixture); err != nil {
		t.Fatalf("encode PNG fixture: %v", err)
	}
	return encoded.Bytes()
}
