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
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
)

// TestPagesThatRequestsRead notices a query that reads much more than it needs
// in a gallery of 100,000 photos. It counts pages of the database and no time,
// so a busy computer changes nothing. The limits leave some room above today's
// numbers, which the test prints with -v. When a query becomes fast, add it.
func TestPagesThatRequestsRead(t *testing.T) {
	library := testlibrary.New(t, 100_000)
	library.AddVectors(t)
	library.AddPlaces(t)
	library.AddFaces(t)
	// Ben sees the first two libraries, with 91,600 photos.
	user, session := testlibrary.ID("person", 2), testlibrary.ID("session", 2)
	page := make([]string, 60)
	for index := range page {
		page[index] = testlibrary.ID("photo", 1+index*1500)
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
	var files []string
	if err := library.Pool.QueryRow(t.Context(), `SELECT array_agg(sha256::text) FROM carlina.asset_revisions WHERE asset_id = ANY($1::uuid[])`, page).Scan(&files); err != nil {
		t.Fatal(err)
	}
	if _, err := library.Pool.Exec(t.Context(), `
		UPDATE carlina.people SET waiting_since = now() WHERE person_id = (
			SELECT person_id FROM carlina.people JOIN carlina.person_faces USING (person_id) WHERE library_id = $1::uuid
			GROUP BY person_id HAVING count(*) = 1 ORDER BY person_id LIMIT 1)`, testlibrary.ID("library", 1)); err != nil {
		t.Fatal(err)
	}
	var anna, ben string // the two with the most photos in the first library
	if err := library.Pool.QueryRow(t.Context(), `SELECT md5('person 1 1')::uuid::text, md5('person 1 2')::uuid::text`).Scan(&anna, &ben); err != nil {
		t.Fatal(err)
	}
	claim := fillQueue(t, library.Pool, user)
	fillLog(t, library.Pool, user)
	library.Tidy(t)
	worker := queue.Worker{Actor: queue.Actor{UserID: user, SessionID: session, CSRFHash: testlibrary.CSRFHash, RequestID: "guard"}, Model: "example"}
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
		{"photos, oldest first", 17000, list(photolist.Query{Limit: 200, Sort: "taken_oldest"}), 200},
		{"photos by name", 17000, list(photolist.Query{Limit: 200, Sort: "name"}), 200},
		{"photos of a folder with 35,000", 15000, list(photolist.Query{Limit: 200, Sort: "name", Selection: choose(t, `{"folder":"%s"}`, camera)}), 200},
		{"photos of the big source by folder", 18000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"folder":"%s","subfolders":true}`, top)}), 200},
		{"folder at the top", 4300, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			folder, err := photolist.New(pool).Folder(ctx, user, top)
			return len(folder.Folders), err
		}, 33},
		{"folders of all sources", 13000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			folders, err := photolist.New(pool).Folders(ctx, user)
			return len(folders), err
		}, 3},
		{"photos of an album in its own order", 45000, list(photolist.Query{Limit: 200, Sort: "album", Selection: choose(t, `{"album":"%s"}`, testlibrary.ID("album", 1))}), 200},
		{"photos of an album", 43000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"album":"%s"}`, testlibrary.ID("album", 1))}), 200},
		{"photos of a smart album", 15000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"album":"%s"}`, testlibrary.ID("smart album", 5))}), 200},
		// Several processes look for them, and how far each gets ahead varies.
		{"photos with one tag or another", 13000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"any":[{"tag":"%s","below":true},{"tag":"%s","below":true}]}`, testlibrary.ID("tag of library 1", 1), testlibrary.ID("tag of library 1", 2))}), 200},
		{"photos with a tag or one below it", 26000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"tag":"%s","below":true}`, testlibrary.ID("tag of library 1", 1))}), 200},
		{"photos without a tag", 16000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"not":{"tag":"%s"}}`, testlibrary.ID("tag of library 1", 1))}), 200},
		{"photos of a rare camera and four stars", 75000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"all":[{"camera":"X-T4"},{"rating":{"min":4}}]}`)}), 200},
		{"photos with a word", 25000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"words":"garden"}`)}), 200},
		{"photos with a text in them", 30000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"has":"text"}`)}), 200},
		{"photos with a caption", 19000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"has":"caption"}`)}), 200},
		{"photos in an album", 17000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"has":"album"}`)}), 200},
		{"photos in no album", 13000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"not":{"has":"album"}}`)}), 200},
		{"photos without any tag", 13000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"not":{"has":"tag"}}`)}), 200},
		{"photos without a face", 13000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"not":{"has":"people"}}`)}), 200},
		{"months without a face", 2900, months(choose(t, `{"not":{"has":"people"}}`)), 67_847},
		{"photos without a camera", 3800, list(photolist.Query{Limit: 200, Selection: choose(t, `{"not":{"has":"camera"}}`)}), 0},
		{"photos that a model has described", 21000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"described":{"model":"example-large"}}`)}), 200},
		{"photos with a rare name", 580, list(photolist.Query{Limit: 200, Selection: choose(t, `{"name":"dsc01234"}`)}), 5},
		{"photos of an area", 19000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"place":{"west":15,"south":50,"east":16,"north":51}}`)}), 200},
		{"photos in a region by its name", 31000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"words":"mazowieckie"}`)}), 200},
		{"photos of a town", 22000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"place":%s}`, town)}), 200},
		// Several processes look for them, and how far each gets ahead varies.
		{"photos of two people", 135000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"all":[{"person":"%s"},{"person":"%s"}]}`, anna, ben)}), 200},
		{"photos with a face without a name", 21000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"person":null}`)}), 200},
		{"everybody in the photos", 11000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			everybody, err := people.New(pool).Everybody(ctx, user)
			return len(everybody.People) + len(everybody.Groups) + len(everybody.Doubts), err
		}, 145},
		{"small groups of faces", 4200, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			page, err := people.New(pool).Others(ctx, user, "small", "")
			return len(page.Groups), err
		}, 60},
		{"one person", 2600, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			person, err := people.New(pool).Person(ctx, user, anna)
			return len(person.Sample), err
		}, 12},
		{"who may be the same person", 13000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			alike, err := people.New(pool).Alike(ctx, user, anna)
			return len(alike.People), err
		}, 24},
		{"faces that nobody has confirmed", 2900, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			faces, err := people.New(pool).Unsure(ctx, user, anna, 48)
			return len(faces), err
		}, 48},
		{"details of a photo", 310, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			details, err := photolist.New(pool).Details(ctx, user, testlibrary.ID("photo", 3000))
			return len(details.Tags), err
		}, 0},
		{"towns to choose from", 7000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			places, err := photolist.New(pool).Places(ctx, "san")
			return len(places), err
		}, 8},
		{"suggestions before somebody types", 110000, suggestions(""), 9},
		{"suggestions for one letter", 110000, suggestions("a"), 9},
		{"suggestions for a word", 36000, suggestions("garden"), 9},
		{"names of the conditions", 570, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			labels, err := photolist.New(pool).Labels(ctx, user, fmt.Sprintf(`{"all":[{"folder":"%s"},{"place":%s},{"tag":"%s"},{"camera":"X-T4"}]}`, camera, town, testlibrary.ID("tag of library 1", 1)))
			return len(labels), err
		}, 4},
		{"map of the world", 5000, mapOf(2, "", 0), 30_532},
		{"map of a region", 9100, mapOf(2, "15,50,19,54", 7), 10_132},
		{"map of a region with rounded positions", 9000, mapOf(4, "15,50,19,54", 7), 8647},
		{"originals of 1,000 photos for an archive", 9600, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			ids := make([]string, 1000)
			for index := range ids {
				ids[index] = testlibrary.ID("photo", 1+index*90)
			}
			originals, err := photolist.New(pool).Originals(ctx, user, photolist.Which{Photos: ids})
			return len(originals), err
		}, 1000},
		{"months", 2500, months(photolist.Selection{}), 91_600},
		{"months with a tag", 3000, months(choose(t, `{"tag":"%s","below":true}`, testlibrary.ID("tag of library 1", 1))), 15_409},
		{"list a photo after a change", 400, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			return 1, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				return photos.Refresh(ctx, tx, []string{testlibrary.ID("photo", 3000)})
			})
		}, 1},
		{"a new face looks for its people", 4100, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			return 1, pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
				_, err := people.SortSome(ctx, transaction, media.SFace, testlibrary.ID("library", 1))
				return err
			})
		}, 1},
		{"months of the trash", 560, months(choose(t, `{"trashed":true}`)), 400},
		{"what became of moved photos", 100, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			moves, err := photolist.New(pool).Moves(ctx, user)
			return moves.Pending + len(moves.Problems), err
		}, 0},
		// Most of these are the same pages again, which hold several of the photos.
		{"summary of 10,000 photos", 19000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			ids := make([]string, 10_000)
			for index := range ids {
				ids[index] = testlibrary.ID("photo", 1+index*9)
			}
			summary, err := photolist.New(pool).Summary(ctx, user, photolist.Which{Photos: ids})
			return summary.Photos, err
		}, 10_000},
		{"trash as a list", 13000, list(photolist.Query{Limit: 200, Sort: "trashed", Selection: choose(t, `{"trashed":true}`)}), 200},
		{"list of albums", 45000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			albums, err := photolist.New(pool).Albums(ctx, user)
			return len(albums), err
		}, 45},
		{"previews for a page of photos", 4500, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			browser, err := catalog.NewBrowserCatalog(pool, []storage.ObjectStore{store}, nil)
			if err != nil {
				return 0, err
			}
			photos, err := browser.RequestPreviews(ctx, user, session, page, media.PreviewMedium, previews.PriorityOpen)
			return len(photos), err
		}, 60},
		{"permission for one preview", 100, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			_, err := previews.New(pool, nil).Authorize(ctx, user, testlibrary.ID("small", 1000))
			return 1, err
		}, 1},
		// These read every vector, which takes 20,000 pages.
		{"what the choices for previews mean", 11000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			choices, err := previews.New(pool, nil).Choices(ctx, 4, true, true)
			return choices.Ready, err
		}, 99_600},
		{"a photo to compare previews", 22000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			chosen, _, err := previews.New(pool, nil).PhotoToCompare(ctx, testlibrary.ID("person", 1), "", page, 1<<30)
			return len(chosen), err
		}, 36},
		{"photos by meaning", 43000, byMeaning(`{"meaning":"a garden"}`), 200},
		{"photos by meaning in a folder", 43000, byMeaning(`{"all":[{"meaning":"a garden"},{"folder":"` + top + `","subfolders":true}]}`), 200},
		{"photos like another", 43000, byMeaning(`{"like":"` + page[0] + `"}`), 200},
		{"search settings of a library", 50000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := search.NewRepository(pool, jobQueue(t, pool))
			if err != nil {
				return 0, err
			}
			status, err := repository.Library(ctx, user, testlibrary.ID("library", 1))
			return len(status.Models), err
		}, 1},
		{"look for photos without a vector", 32000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := search.NewRepository(pool, jobQueue(t, pool))
			if err != nil {
				return 0, err
			}
			models, err := search.OwnModel{Repository: repository}.WorkingModels(ctx)
			if err != nil || len(models) != 1 {
				return -1, err
			}
			missing, err := repository.Missing(ctx, models[0], 500)
			return len(missing), err
		}, 0},
		{"the queue, which its page reads all the time", 2700, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			entries, err := queue.New(pool, photolist.New(pool), nil).Entries(ctx, user)
			return len(entries), err
		}, 2},
		{"what the gallery itself can do in the queue", 220, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			found, err := queue.New(pool, photolist.New(pool), nil).Jobs(ctx)
			return len(found), err
		}, 1},
		{"a photo of the queue for a provider", 500, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			batch, err := queue.New(pool, photolist.New(pool), nil).Next(ctx, queue.Worker{Actor: queue.Actor{UserID: user}, Provider: "home", Model: "example"},
				queue.Wanted{Photos: 1, Minutes: 10})
			return len(batch.Photos), err
		}, 1},
		// One of the eight is in another library, and a claim is for one library.
		{"photos of the queue for a model", 2600, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			batch, err := queue.New(pool, photolist.New(pool), nil).Next(ctx, worker, queue.Wanted{Photos: 8, Minutes: 10})
			return len(batch.Photos), err
		}, 7},
		{"what a model says about a photo of the queue", 2000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			caption := "A garden"
			outcomes, err := queue.New(pool, photolist.New(pool), nil).HandIn(ctx, worker, claim, []queue.Answer{{Number: 1, Caption: &caption, Tags: []string{"Tag 1", "Kite"}}})
			if err == nil && outcomes[0].State != queue.Stored {
				err = fmt.Errorf("the answer is %+v", outcomes[0])
			}
			return len(outcomes), err
		}, 1},
		{"what programs have changed", 11000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			page, err := changelist.New(pool).Page(ctx, changelog.Actor{UserID: user}, "")
			return len(page.Changes) + len(page.Changes[0].Names), err
		}, 51},
		{"photos of 60 files", 3800, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			found, err := photolist.New(pool).Files(ctx, user, testlibrary.ID("library", 1), files)
			return len(found), err
		}, 52},
		{"a tag that becomes a part of another", 38000, func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			repository, err := tags.NewRepository(pool)
			if err != nil {
				return 0, err
			}
			actor, library := tags.Actor(worker.Actor), testlibrary.ID("library", 1)
			before, err := repository.TaxonomyStatus(ctx, actor, library)
			if err != nil {
				return 0, err
			}
			after, err := repository.ApplyTaxonomy(ctx, actor, tags.TaxonomyInput{LibraryID: library, ExpectedGeneration: before.Generation, IdempotencyKey: "guard",
				Operation: tags.TaxonomyMerge, NodeID: testlibrary.ID("tag of library 1", 3), ParentNodeID: testlibrary.ID("tag of library 1", 2)})
			return int(after.Generation - before.Generation), err
		}, 1},
		{"photos with a tag that has another one in it", 36000, list(photolist.Query{Limit: 200, Selection: choose(t, `{"tag":"%s"}`, testlibrary.ID("tag of library 1", 2))}), 200},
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

func jobQueue(t *testing.T, pool *pgxpool.Pool) *jobs.Repository {
	t.Helper()
	repository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return repository
}

// fillQueue adds an entry with all photos, of which 70,000 are finished, and one with all
// photos for a provider. It returns a claim on the next photo of the first one.
func fillQueue(t *testing.T, pool *pgxpool.Pool, user string) (claim string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `
		WITH entry AS (
			INSERT INTO carlina.queue_entries (user_id, name, selection, details, language, instructions, condition, facts, size, live, again, turn)
			VALUES ($1::uuid, 'Everything', '{}', '{caption,tags}', 'en', '', '', '{date,place}', 'medium', FALSE, TRUE, 1)
			RETURNING entry_id
		), photo AS (
			SELECT asset_id, current_revision_id, row_number() OVER (ORDER BY asset_id) AS number FROM carlina.assets
			WHERE state = 'active' AND library_id IN (SELECT library_id FROM carlina.library_memberships WHERE user_id = $1::uuid)
		), added AS (
			INSERT INTO carlina.queue_photos (entry_id, asset_id, position, state, claim_id, number, claimed_until, model, revision_id, finished_at)
			SELECT entry_id, asset_id, number, CASE WHEN number <= 70000 THEN 'done' WHEN number = 70001 THEN 'claimed' ELSE 'waiting' END,
				CASE WHEN number <= 70001 THEN gen_random_uuid() END, CASE WHEN number <= 70001 THEN 1 END,
				CASE WHEN number <= 70001 THEN now() + interval '1 hour' END, CASE WHEN number <= 70001 THEN 'example' END,
				current_revision_id, CASE WHEN number <= 70000 THEN now() - interval '1 day' END
			FROM entry, photo RETURNING state, claim_id
		)
		SELECT claim_id::text FROM added WHERE state = 'claimed'`, user).Scan(&claim); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`
		INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, requires_disclosure, state)
		VALUES ('home', 'openai_compatible', 'At home', repeat('a', 64), FALSE, 'active')`, `
		WITH entry AS (
			INSERT INTO carlina.queue_entries (user_id, name, selection, details, provider, model, language, instructions, condition, facts, size, live, again, turn)
			SELECT user_id, 'For a provider', selection, '{landmarks}', 'home', 'example', language, instructions, condition, facts, size, live, again, 2
			FROM carlina.queue_entries RETURNING entry_id
		)
		INSERT INTO carlina.queue_photos (entry_id, asset_id, position) SELECT entry.entry_id, asset_id, position FROM entry, carlina.queue_photos`,
	} {
		if _, err := pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	return claim
}

// subject is what the search looks for.
// fillLog lets a program change photos 20,000 times.
func fillLog(t *testing.T, pool *pgxpool.Pool, user string) {
	t.Helper()
	photos := make([]string, 202)
	for index := range photos {
		photos[index] = testlibrary.ID("photo", 1+index*400)
	}
	if _, err := pool.Exec(t.Context(), `
		WITH session AS (
			INSERT INTO carlina.sessions (kind, user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
			SELECT 'program', user_id, repeat('e', 64), repeat('e', 64), auth_revision, now() + interval '1 day', now() + interval '1 day'
			FROM carlina.users WHERE user_id = $1::uuid RETURNING session_id, user_id
		), program AS (
			INSERT INTO carlina.programs (session_id, name, scopes) SELECT session_id, 'Example', '{organise}' FROM session RETURNING session_id
		), entry AS (
			INSERT INTO carlina.change_log (session_id, user_id, at, about, change, photos, sample)
			SELECT session_id, user_id, now() - number * interval '1 minute', 'photos', jsonb_build_object('add_tags', jsonb_build_array($2::text)), 100, ($3::uuid[])[number % 200 : number % 200 + 2]
			FROM session JOIN program USING (session_id), generate_series(1, 20000) AS number RETURNING change_id
		)
		INSERT INTO carlina.change_log_undo (change_id, photos, change)
		SELECT change_id, array_fill($1::uuid, ARRAY[100]), jsonb_build_object('remove_tags', jsonb_build_array($2::text)) FROM entry`,
		user, testlibrary.ID("tag of library 1", 1), photos); err != nil {
		t.Fatal(err)
	}
}

type subject struct{}

func (subject) EmbedText(_ context.Context, space search.Space, _ string) ([]float32, error) {
	vector := make([]float32, space.Dimension)
	for index := range vector {
		vector[index] = float32(index%7) - 3
	}
	return vector, nil
}
