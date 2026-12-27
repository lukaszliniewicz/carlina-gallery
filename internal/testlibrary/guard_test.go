//go:build scale

package testlibrary_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
)

// TestPagesThatRequestsRead notices a query that reads much more than it needs
// in a gallery of 142,000 photos. It counts pages of the database and no time,
// so a busy computer changes nothing. The limits leave some room above today's
// numbers, which the test prints with -v. When a query becomes fast, add it.
func TestPagesThatRequestsRead(t *testing.T) {
	library := testlibrary.New(t, 142_000)
	// Ben sees the first two libraries, with 129,500 photos.
	user, session := testlibrary.ID("person", 2), testlibrary.ID("session", 2)
	page := make([]string, 60)
	for index := range page {
		page[index] = testlibrary.ID("photo", 1+index*2000)
	}
	store, err := storage.NewLocalStore("library.2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mutations := func(pool *pgxpool.Pool) (*sourcemutation.Repository, error) {
		queue, err := jobs.New(pool, jobs.Options{})
		if err != nil {
			return nil, err
		}
		return sourcemutation.NewRepository(pool, queue)
	}
	for _, request := range []struct {
		name  string
		limit int
		// call returns how many things it found.
		call func(ctx context.Context, pool *pgxpool.Pool) (int, error)
		want int
	}{
		{"trash, first page", 2000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := mutations(pool)
			if err != nil {
				return 0, err
			}
			page, err := repository.Trash(ctx, sourcemutation.Actor{UserID: user, SessionID: session, CSRFHash: testlibrary.CSRFHash, RequestID: "guard"},
				sourcemutation.TrashOptions{})
			return len(page.Items), err
		}, 60},
		{"list of albums", 50, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := albums.NewRepository(pool)
			if err != nil {
				return 0, err
			}
			page, err := repository.ListWithCovers(ctx, albums.Actor{UserID: user, SessionID: session, CSRFHash: testlibrary.CSRFHash, RequestID: "guard"},
				testlibrary.ID("library", 1), "", 100)
			return len(page.Albums), err
		}, 40},
		{"previews for a page of photos", 4500, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			browser, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store})
			if err != nil {
				return 0, err
			}
			photos, err := browser.RequestPreviews(ctx, user, page, false, previews.PriorityOpen)
			return len(photos), err
		}, 60},
		{"permission for one preview", 100, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			_, err := previews.New(pool, nil).Authorize(ctx, user, testlibrary.ID("small", 1000))
			return 1, err
		}, 1},
		{"details of a page of photos", 7500, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			var photos []catalog.TimelineItem
			err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
				wanted := make([]catalog.AlbumItemSource, len(page))
				for index := range page {
					n := 1 + index*2000
					wanted[index] = catalog.AlbumItemSource{AssetID: page[index], RevisionID: testlibrary.ID("version", n), LibraryID: testlibrary.ID("library", libraryOf(n))}
				}
				var err error
				photos, err = catalog.LoadCurrentTimelineItems(ctx, transaction, user, wanted)
				return err
			})
			return len(photos), err
		}, 60},
	} {
		t.Run(request.name, func(t *testing.T) {
			found := 0
			pages, plans := library.Pages(t, func(ctx context.Context, pool *pgxpool.Pool) (err error) {
				found, err = request.call(ctx, pool)
				return err
			})
			t.Logf("%d pages", pages)
			if found != request.want {
				t.Errorf("found %d, want %d", found, request.want)
			}
			if pages > request.limit {
				t.Errorf("read %d pages, at most %d are allowed\n%s", pages, request.limit, plans)
			}
		})
	}
}

// libraryOf follows the table of sources in library.sql.
func libraryOf(photo int) int {
	if photo <= 142_000*78/100 {
		return 1
	}
	return 2
}
