//go:build scale

package testlibrary_test

import (
	"context"
	"fmt"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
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
	library.AddVectors(t)
	library.AddPlaces(t)
	// Ben sees the first two libraries, with 130,000 photos.
	user, session := testlibrary.ID("person", 2), testlibrary.ID("session", 2)
	page := make([]string, 60)
	for index := range page {
		page[index] = testlibrary.ID("photo", 1+index*2000)
	}
	store, err := storage.NewLocalStore("library.2", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var top, camera string
	if err := library.Pool.QueryRow(t.Context(), `
		SELECT max(folder_id::text) FILTER (WHERE path = '/photos/library-1'), max(folder_id::text) FILTER (WHERE path = '/photos/library-1/Phone/Camera')
		FROM carlina.source_folders`).Scan(&top, &camera); err != nil {
		t.Fatal(err)
	}
	var town string
	if err := library.Pool.QueryRow(t.Context(), `
		SELECT place_id::text FROM carlina.asset_locations GROUP BY place_id ORDER BY count(*) DESC, place_id LIMIT 1`).Scan(&town); err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct {
		name  string
		limit int
		// call returns how many things it found.
		call func(ctx context.Context, pool *pgxpool.Pool) (int, error)
		want int
	}{
		{"photos, first page", 15000, list(photolist.Query{Limit: 200}), 200},
		{"photos, a page in the middle", 15000, list(photolist.Query{Limit: 200, Month: "2014-05"}), 200},
		{"photos without a date", 15000, list(photolist.Query{Limit: 200, Month: "none"}), 200},
		{"photos, oldest first", 18000, list(photolist.Query{Limit: 200, Sort: "taken_oldest"}), 200},
		{"photos by name", 18000, list(photolist.Query{Limit: 200, Sort: "name"}), 200},
		{"photos of a folder with 50,000", 15000, list(photolist.Query{Limit: 200, Sort: "name", Selection: choose(t, `{"folder":"%s"}`, camera)}), 200},
		{"photos of the big source by folder", 18000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"folder":"%s","subfolders":true}`, top)}), 200},
		{"folder at the top", 5000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			folder, err := photolist.New(pool).Folder(ctx, user, top)
			return len(folder.Folders), err
		}, 33},
		{"folders of all sources", 18000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			folders, err := photolist.New(pool).Folders(ctx, user)
			return len(folders), err
		}, 3},
		{"photos of an album in its own order", 45000, list(photolist.Query{Limit: 200, Sort: "album", Selection: choose(t, `{"album":"%s"}`, testlibrary.ID("album", 1))}), 200},
		{"photos of an album", 45000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"album":"%s"}`, testlibrary.ID("album", 1))}), 200},
		{"photos of a smart album", 15000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"album":"%s"}`, testlibrary.ID("smart album", 5))}), 200},
		{"photos with a tag or one below it", 20000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"tag":"%s","below":true}`, testlibrary.ID("tag of library 1", 1))}), 200},
		{"photos without a tag", 16000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"not":{"tag":"%s"}}`, testlibrary.ID("tag of library 1", 1))}), 200},
		{"photos of a rare camera and four stars", 75000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"all":[{"camera":"X-T4"},{"rating":{"min":4}}]}`)}), 200},
		{"photos with a word", 26000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"words":"garden"}`)}), 200},
		{"photos with a rare name", 600, list(photolist.Query{Limit: 200, Selection: choose(t, `{"name":"dsc01234"}`)}), 5},
		{"photos of an area", 21000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"place":{"west":15,"south":50,"east":16,"north":51}}`)}), 200},
		{"photos in a region by its name", 32000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"words":"mazowieckie"}`)}), 200},
		{"photos of a town", 23000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"place":%s}`, town)}), 200},
		{"details of a photo", 200, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			details, err := photolist.New(pool).Details(ctx, user, testlibrary.ID("photo", 3000))
			return len(details.Tags), err
		}, 0},
		{"towns to choose from", 7000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			places, err := photolist.New(pool).Places(ctx, "san")
			return len(places), err
		}, 8},
		{"suggestions before somebody types", 110000, suggestions(""), 8},
		{"suggestions for one letter", 110000, suggestions("a"), 8},
		{"suggestions for a word", 38000, suggestions("garden"), 8},
		{"names of the conditions", 700, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			labels, err := photolist.New(pool).Labels(ctx, user, fmt.Sprintf(`{"all":[{"folder":"%s"},{"place":%s},{"tag":"%s"},{"camera":"X-T4"}]}`, camera, town, testlibrary.ID("tag of library 1", 1)))
			return len(labels), err
		}, 4},
		{"map of the world", 7000, mapOf(2, "", 0), 43_356},
		{"map of a region", 11000, mapOf(2, "15,50,19,54", 7), 14_923},
		{"map of a region with rounded positions", 11000, mapOf(4, "15,50,19,54", 7), 12_893},
		{"originals of 1,000 photos for an archive", 10000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			ids := make([]string, 1000)
			for index := range ids {
				ids[index] = testlibrary.ID("photo", 1+index*100)
			}
			originals, err := photolist.New(pool).Originals(ctx, user, photolist.Which{Photos: ids})
			return len(originals), err
		}, 1000},
		{"months", 3500, months(photolist.Selection{}), 130_072},
		{"months with a tag", 4000, months(choose(t, `{"tag":"%s","below":true}`, testlibrary.ID("tag of library 1", 1))), 21_850},
		{"list a photo after a change", 400, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			return 1, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return photos.Refresh(ctx, tx, []string{testlibrary.ID("photo", 3000)})
			})
		}, 1},
		{"months of the trash", 800, months(choose(t, `{"trashed":true}`)), 568},
		{"what became of moved photos", 100, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			moves, err := photolist.New(pool).Moves(ctx, user)
			return moves.Pending + len(moves.Problems), err
		}, 0},
		{"summary of 10,000 photos", 13000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			ids := make([]string, 10_000)
			for index := range ids {
				ids[index] = testlibrary.ID("photo", 1+index*10)
			}
			summary, err := photolist.New(pool).Summary(ctx, user, photolist.Which{Photos: ids})
			return summary.Photos, err
		}, 10_000},
		{"trash as a list", 13000, list(photolist.Query{Limit: 200, Sort: "trashed", Selection: choose(t, `{"trashed":true}`)}), 200},
		{"trash, first page", 2000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := sourcemutation.NewRepository(pool, queue(t, pool))
			if err != nil {
				return 0, err
			}
			page, err := repository.Trash(ctx, sourcemutation.Actor{UserID: user, SessionID: session, CSRFHash: testlibrary.CSRFHash, RequestID: "guard"},
				sourcemutation.TrashOptions{})
			return len(page.Items), err
		}, 60},
		{"list of albums", 55000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			albums, err := photolist.New(pool).Albums(ctx, user)
			return len(albums), err
		}, 45},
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
				wanted := make([]catalog.TimelineItemSource, len(page))
				for index := range page {
					n := 1 + index*2000
					wanted[index] = catalog.TimelineItemSource{AssetID: page[index], RevisionID: testlibrary.ID("version", n), LibraryID: testlibrary.ID("library", libraryOf(n))}
				}
				var err error
				photos, err = catalog.LoadCurrentTimelineItems(ctx, transaction, user, wanted)
				return err
			})
			return len(photos), err
		}, 60},
		// These read every vector, which takes 28,400 pages.
		{"photos by meaning", 55000, byMeaning(`{"meaning":"a garden"}`), 200},
		{"photos by meaning in a folder", 55000, byMeaning(`{"all":[{"meaning":"a garden"},{"folder":"` + top + `","subfolders":true}]}`), 200},
		{"photos like another", 55000, byMeaning(`{"like":"` + page[0] + `"}`), 200},
		{"search by meaning", 75000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			results, err := search.NewResultScopeRepository(pool, subject{})
			if err != nil {
				return 0, err
			}
			result, err := results.CreateResultScope(ctx, search.ResultScopeCreateInput{
				Actor: search.ResultScopeActor{UserID: user, SessionID: session}, Query: "a garden",
			})
			if err != nil {
				return 0, err
			}
			var found int
			err = library.Pool.QueryRow(ctx, `SELECT count(*) FROM carlina.search_result_scope_items WHERE result_id = $1::uuid`, result.ID).Scan(&found)
			return found, err
		}, search.MaximumResults},
		{"search settings of a library", 70000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := search.NewRepository(pool, queue(t, pool))
			if err != nil {
				return 0, err
			}
			status, err := repository.Library(ctx, user, testlibrary.ID("library", 1))
			return len(status.Models), err
		}, 1},
		{"look for photos without a vector", 45000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := search.NewRepository(pool, queue(t, pool))
			if err != nil {
				return 0, err
			}
			models, err := repository.WorkingModels(ctx)
			if err != nil || len(models) != 1 {
				return -1, err
			}
			missing, err := repository.Missing(ctx, models[0], 500)
			return len(missing), err
		}, 0},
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

type call = func(context.Context, *pgxpool.Pool) (int, error)

func choose(t *testing.T, text string, ids ...any) photolist.Selection {
	t.Helper()
	selection, err := photolist.ParseSelection(fmt.Sprintf(text, ids...))
	if err != nil {
		t.Fatal(err)
	}
	return selection
}

func list(query photolist.Query) call {
	return func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
		page, err := photolist.New(pool).Page(ctx, testlibrary.ID("person", 2), query)
		return len(page.Photos), err
	}
}

func byMeaning(text string) call {
	return func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
		selection, err := photolist.ParseSelection(text)
		if err != nil {
			return 0, err
		}
		repository := photolist.New(pool)
		repository.Model = search.NewTexts(pool, subject{}, 100, 2, slog.New(slog.DiscardHandler))
		page, err := repository.Page(ctx, testlibrary.ID("person", 2), photolist.Query{Selection: selection, Sort: "meaning", Limit: 200})
		return len(page.Photos), err
	}
}

func months(selection photolist.Selection) call {
	return func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
		months, err := photolist.New(pool).Months(ctx, testlibrary.ID("person", 2), selection, "")
		total := months.Undated.Photos
		for _, month := range months.Months {
			total += month.Photos
		}
		return total, err
	}
}

func mapOf(person int, area string, zoom int) call {
	return func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
		box, err := photolist.ParseBox(area)
		if err != nil {
			return 0, err
		}
		found, err := photolist.New(pool).Map(ctx, testlibrary.ID("person", person), photolist.Selection{}, box, zoom)
		return found.Photos, err
	}
}

func suggestions(text string) call {
	return func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
		found, err := photolist.New(pool).Suggestions(ctx, testlibrary.ID("person", 2), text, "", photolist.Selection{})
		return len(found), err
	}
}

func queue(t *testing.T, pool *pgxpool.Pool) *jobs.Repository {
	t.Helper()
	repository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return repository
}

// subject is what the search looks for.
type subject struct{}

func (subject) EmbedText(_ context.Context, space search.Space, _ string) ([]float32, error) {
	vector := make([]float32, space.Dimension)
	for index := range vector {
		vector[index] = float32(index%7) - 3
	}
	return vector, nil
}

// libraryOf follows the table of sources in library.sql.
func libraryOf(photo int) int {
	if photo <= 142_000*78/100 {
		return 1
	}
	return 2
}
