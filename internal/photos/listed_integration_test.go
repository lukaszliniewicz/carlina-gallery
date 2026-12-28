//go:build integration

package photos_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func openGallery(t *testing.T) (*pgxpool.Pool, *testsupport.Gallery) {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, testsupport.NewGallery(t, pool, "photos")
}

func listed(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, _ := pool.Query(t.Context(), `SELECT asset_id::text FROM carlina.listed_photos ORDER BY asset_id`)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestAForgottenChangeIsFoundAndRepaired(t *testing.T) {
	pool, gallery := openGallery(t)
	kept := gallery.AddPhoto(t, testsupport.Original{})
	hidden, renamed, missing := gallery.AddPhoto(t, testsupport.Original{}), gallery.AddPhoto(t, testsupport.Original{}), gallery.AddFolderPhoto(t, testsupport.Original{SHA256: strings.Repeat("a", 64)})
	if wrong, err := photos.Differences(t.Context(), pool); err != nil || len(wrong) != 0 {
		t.Fatalf("wrong at first: %v, %v", wrong, err)
	}
	for _, statement := range []string{
		`UPDATE carlina.blobs SET state = 'orphaned' WHERE blob_id = (SELECT blob_id FROM carlina.asset_revisions WHERE asset_id = '` + hidden.AssetID + `')`,
		`UPDATE carlina.asset_revisions SET source_filename = 'other.jpg' WHERE asset_id = '` + renamed.AssetID + `'`,
		`DELETE FROM carlina.listed_photos WHERE asset_id = '` + missing.AssetID + `'`,
	} {
		if _, err := pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{hidden.AssetID, renamed.AssetID, missing.AssetID}
	slices.Sort(want)
	if wrong, err := photos.Differences(t.Context(), pool); err != nil || !slices.Equal(wrong, want) {
		t.Fatalf("wrong: %v, %v, want %v", wrong, err, want)
	}
	if repaired, err := photos.Repair(t.Context(), pool); err != nil || repaired != 3 {
		t.Fatalf("repaired %d, %v", repaired, err)
	}
	want = []string{kept.AssetID, renamed.AssetID, missing.AssetID}
	slices.Sort(want)
	if ids := listed(t, pool); !slices.Equal(ids, want) {
		t.Fatalf("listed %v, want %v", ids, want)
	}
	if repaired, err := photos.Repair(t.Context(), pool); err != nil || repaired != 0 {
		t.Fatalf("repaired %d again, %v", repaired, err)
	}
}

// waitForLock returns as soon as one transaction waits for another one. Every test has a
// database of its own, so it is one of this test.
func waitForLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatalf("nobody waits: %v", err)
		}
	}
}

// Somebody restores a photo, and then changes the one that is in its place. If the repair
// held that one while it waits for the first, neither could go on.
func TestRepairHoldsNothingWhileItWaits(t *testing.T) {
	pool, gallery := openGallery(t)
	for range 3 {
		gallery.AddFolderPhoto(t, testsupport.Original{})
	}
	ids := listed(t, pool)
	if _, err := pool.Exec(t.Context(), `DELETE FROM carlina.listed_photos`); err != nil {
		t.Fatal(err)
	}
	change, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer change.Rollback(t.Context()) //nolint:errcheck
	if err := photos.Refresh(t.Context(), change, ids[1:2]); err != nil {
		t.Fatal(err)
	}
	repaired := make(chan error, 1)
	go func() {
		_, err := photos.Repair(t.Context(), pool)
		repaired <- err
	}()
	waitForLock(t, pool)
	if err := photos.Refresh(t.Context(), change, ids[:1]); err != nil {
		t.Errorf("the change cannot go on: %v", err)
	}
	if err := change.Commit(t.Context()); err != nil {
		t.Error(err)
	}
	if err := <-repaired; err != nil {
		t.Errorf("the repair: %v", err)
	}
	if now := listed(t, pool); !slices.Equal(now, ids) {
		t.Errorf("listed %v, want %v", now, ids)
	}
}

// Two changes of one photo at the same time must not lose each other.
func TestTheSecondOfTwoChangesSeesTheFirst(t *testing.T) {
	pool, gallery := openGallery(t)
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "old.jpg"})
	first, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback(t.Context()) //nolint:errcheck
	if _, err := first.Exec(t.Context(), `UPDATE carlina.asset_revisions SET source_filename = 'new.jpg' WHERE asset_id = $1::uuid`, photo.AssetID); err != nil {
		t.Fatal(err)
	}
	if err := photos.Refresh(t.Context(), first, []string{photo.AssetID}); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		second <- pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			return photos.Refresh(t.Context(), tx, []string{photo.AssetID})
		})
	}()
	waitForLock(t, pool)
	if err := first.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	var name string
	if err := pool.QueryRow(t.Context(), `SELECT name FROM carlina.listed_photos`).Scan(&name); err != nil || name != "new.jpg" {
		t.Fatalf("name = %q, %v", name, err)
	}
}

// An edited photo stays in its place, with its old version, until the new one has
// been read.
func TestAnEditedPhotoKeepsItsPlace(t *testing.T) {
	pool, gallery := openGallery(t)
	photo := gallery.AddFolderPhoto(t, testsupport.Original{SHA256: strings.Repeat("a", 64)})
	version := func() (revisionID string) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `SELECT revision_id::text FROM carlina.listed_photos WHERE asset_id = $1::uuid`, photo.AssetID).Scan(&revisionID); err != nil {
			t.Fatal(err)
		}
		return revisionID
	}
	if _, err := pool.Exec(t.Context(), `UPDATE carlina.source_objects SET handled_version = ''`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `
		WITH job AS (
			INSERT INTO carlina.jobs (queue, kind) VALUES ('media', 'media.inspect') RETURNING job_id
		), blob AS (
			INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
			SELECT library_id, store_id, purpose, 'sources/' || library_id || '/' || repeat('b', 64), repeat('b', 64), 1, media_type FROM carlina.blobs RETURNING blob_id
		)
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename, media_type, byte_length, sha256, inspection_job_id)
		SELECT asset_id, library_id, blob.blob_id, 2, source_filename, media_type, 1, repeat('b', 64), job_id
		FROM carlina.asset_revisions, blob, job`); err != nil {
		t.Fatal(err)
	}
	testsupport.Relist(t, pool, photo.AssetID)
	if shown := version(); shown != photo.RevisionID {
		t.Fatalf("version %s is listed before it was read, want %s", shown, photo.RevisionID)
	}
	digest := strings.Repeat("c", 64)
	if edited := gallery.ReplaceOriginal(t, photo.AssetID, testsupport.Original{
		SHA256: digest, ObjectKey: "sources/" + gallery.LibraryID + "/" + digest, Purpose: "source",
	}); version() != edited.RevisionID {
		t.Fatalf("the new version %s is not listed", edited.RevisionID)
	}
}

func TestTheInventedLibraryIsListed(t *testing.T) {
	library := testlibrary.New(t, 1000)
	var all, folders, uploaded, trashed int
	if err := library.Pool.QueryRow(t.Context(), `
		SELECT count(*), count(folder_id), count(*) FILTER (WHERE origin_id IN (SELECT library_id FROM carlina.libraries)), count(trashed_at)
		FROM carlina.listed_photos`).Scan(&all, &folders, &uploaded, &trashed); err != nil {
		t.Fatal(err)
	}
	if all != 1000 || folders != 960 || uploaded != 40 || trashed != 4 {
		t.Fatalf("%d photos are listed, %d in folders, %d uploaded, %d in the trash", all, folders, uploaded, trashed)
	}
}

func TestANewTimeZoneMovesTheDatesOfItsLibrary(t *testing.T) {
	library := testlibrary.New(t, 3000)
	// Without other dates, the first library has more photos than fit on two pages.
	for _, statement := range []string{
		`UPDATE carlina.asset_revisions SET captured_local = NULL, captured_offset_minutes = NULL, name_date = NULL`,
		`UPDATE carlina.libraries SET time_zone = 'Pacific/Auckland'`,
	} {
		if _, err := library.Pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(statement, "NULL") {
			if _, err := photos.Repair(t.Context(), library.Pool); err != nil {
				t.Fatal(err)
			}
		}
	}
	first := testlibrary.ID("library", 1)
	wrong := func() (here, elsewhere int) {
		t.Helper()
		ids, err := photos.Differences(t.Context(), library.Pool)
		if err == nil {
			err = library.Pool.QueryRow(t.Context(), `
				SELECT count(*) FILTER (WHERE library_id = $2::uuid), count(*) FILTER (WHERE library_id <> $2::uuid)
				FROM carlina.assets WHERE asset_id = ANY($1::uuid[])`, ids, first).Scan(&here, &elsewhere)
		}
		if err != nil {
			t.Fatal(err)
		}
		return here, elsewhere
	}
	before, others := wrong()
	if before <= 2000 || others == 0 {
		t.Fatalf("%d photos of the library are to move, and %d others", before, others)
	}
	if err := photos.RefreshFileDates(t.Context(), library.Pool, first); err != nil {
		t.Fatal(err)
	}
	if here, elsewhere := wrong(); here != 0 || elsewhere != others {
		t.Errorf("%d photos of the library are wrong, and %d others, want 0 and %d", here, elsewhere, others)
	}
	if _, err := photos.Repair(t.Context(), library.Pool); err != nil {
		t.Fatal(err)
	}
}
