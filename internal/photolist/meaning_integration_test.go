//go:build integration

package photolist_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// embedder is a model that knows some texts.
type embedder struct {
	vectors map[string][]float32
	err     error
	asked   []string
	// during happens while the model works.
	during func()
}

func (embedder *embedder) EmbedText(_ context.Context, _ search.Space, text string) ([]float32, error) {
	embedder.asked = append(embedder.asked, text)
	if embedder.during != nil {
		embedder.during()
	}
	return embedder.vectors[text], embedder.err
}

func withModel(pool *pgxpool.Pool, embedder *embedder) *photolist.Repository {
	repository := photolist.New(pool)
	repository.Model = search.NewTexts(pool, embedder, 100, 2, slog.New(slog.DiscardHandler))
	return repository
}

// direction is a vector for a small gallery. Things are alike if their angles are.
func direction(degrees float64) []float32 {
	vector := make([]float32, 128)
	vector[0], vector[1] = float32(math.Cos(degrees*math.Pi/180)), float32(math.Sin(degrees*math.Pi/180))
	return vector
}

// addModel lets all libraries search by meaning. A model outside the house needs
// the permission of the library, which is not there.
func addModel(t *testing.T, pool *pgxpool.Pool, outside bool) {
	t.Helper()
	testsupport.Exec(t, pool, `
		WITH provider AS (
			INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, capabilities, requires_disclosure, state)
			VALUES ('test', CASE WHEN $1 THEN 'llama_cpp' ELSE 'own' END, 'Test', repeat('a', 64), '{}', $1, 'active') RETURNING provider_id
		), space AS (
			INSERT INTO carlina.embedding_spaces (provider_id, space_key, version, display_name, model_id, model_revision, dimension, native_dimension,
				adapter_contract, preprocessing_digest, input_recipe_key, input_format_key, definition_digest, state)
			SELECT provider_id, 'test', 1, 'Test', 'test', '1', 128, 128, 'test-v1', repeat('a', 64), 'catalogue', 'jpeg', repeat('b', 64), 'active'
			FROM provider RETURNING space_id
		)
		UPDATE carlina.installation SET search_space_id = (SELECT space_id FROM space)`, outside)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.library_search (library_id, enabled, changed_by)
		SELECT DISTINCT ON (library_id) library_id, TRUE, user_id FROM carlina.library_memberships WHERE role = 'owner' ORDER BY library_id, user_id`)
}

func addVector(t *testing.T, pool *pgxpool.Pool, photo testsupport.Photo, degrees float64) {
	t.Helper()
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding) SELECT $1::uuid, search_space_id, $2::real[]::halfvec FROM carlina.installation`,
		photo.RevisionID, direction(degrees))
}

// The same photos come out as when somebody compares all of them one by one.
func TestTheBestPhotosByMeaning(t *testing.T) {
	library := testlibrary.New(t, 2000)
	library.AddVectors(t)
	userID := testlibrary.ID("person", 2)
	vectors := map[string][]float32{}
	rows, _ := library.Pool.Query(t.Context(), `
		SELECT asset.asset_id::text, vector.embedding::real[] FROM carlina.photo_vectors AS vector
		JOIN carlina.assets AS asset ON asset.current_revision_id = vector.revision_id`)
	var id string
	var vector []float32
	if _, err := pgx.ForEachRow(rows, []any{&id, &vector}, func() error {
		vectors[id], vector = vector, nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	distance := func(a, b []float32) float64 {
		var product, lengthA, lengthB float64
		for index := range a {
			product += float64(a[index]) * float64(b[index])
			lengthA += float64(a[index]) * float64(a[index])
			lengthB += float64(b[index]) * float64(b[index])
		}
		return 1 - product/math.Sqrt(lengthA*lengthB)
	}
	all := ids(walk(t, library.Pool, userID, photolist.Query{Limit: 500}))
	boats, cats := vectors[all[10]], vectors[all[500]]
	model := &embedder{vectors: map[string][]float32{"boats": boats, "cats on a sofa": cats}}
	repository := withModel(library.Pool, model)
	found := func(text, sort string) []string {
		t.Helper()
		return ids(walkIn(t, repository, userID, photolist.Query{Selection: selection(t, text), Sort: sort, Limit: 70}))
	}
	folder := testlibrary.ID("nothing", 1)
	if err := library.Pool.QueryRow(t.Context(), `SELECT folder_id::text FROM carlina.source_folders WHERE path = '/photos/library-1/Phone'`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	inFolder := `{"folder":"` + folder + `","subfolders":true}`
	const loved = `{"favourite":"mine"}`

	// nearest checks that these are the best of some photos, in the right order.
	nearest := func(what string, got, among []string, to []float32, best int) {
		t.Helper()
		distances := make([]float64, len(among))
		for index, id := range among {
			distances[index] = distance(vectors[id], to)
		}
		slices.Sort(distances)
		if len(among) <= best {
			t.Fatalf("%s: only %d photos to choose from", what, len(among))
		}
		if len(got) != best {
			t.Fatalf("%s: %d photos, want %d", what, len(got), best)
		}
		for index, id := range got {
			// The database counts with fewer digits.
			if !slices.Contains(among, id) || math.Abs(distance(vectors[id], to)-distances[index]) > 0.001 {
				t.Fatalf("%s: photo %d is %f away, want %f", what, index, distance(vectors[id], to), distances[index])
			}
		}
	}
	nearest("everything", found(`{"meaning":" boats "}`, "meaning"), all, boats, 500)
	nearest("more than a page", found(`{"meaning":"boats","best":1000}`, "meaning"), all, boats, 1000)
	nearest("in a folder", found(`{"all":[{"meaning":"boats","best":40},`+inFolder+`]}`, "meaning"), found(inFolder, ""), boats, 40)
	nearest("in a folder, deeper", found(`{"all":[`+inFolder+`,{"all":[{"any":[{"meaning":"boats","best":5}]},`+loved+`]}]}`, "meaning"),
		found(`{"all":[`+inFolder+`,`+loved+`]}`, ""), boats, 5)
	like := found(`{"like":"`+all[500]+`","best":25}`, "meaning")
	nearest("like a photo", like, all, cats, 25)
	if distance(vectors[like[0]], cats) > 0.001 {
		t.Errorf("the photo itself is not among the nearest")
	}

	// Together with other conditions they are sets like any other.
	best := found(`{"all":[{"meaning":"boats","best":40},`+inFolder+`]}`, "")
	either := found(`{"any":[{"all":[{"meaning":"boats","best":40},`+inFolder+`]},`+loved+`]}`, "")
	if want := sorted(slices.Concat(best, found(loved, ""))); !slices.Equal(sorted(either), slices.Compact(want)) {
		t.Errorf("one or the other: %d photos, want %d", len(either), len(slices.Compact(want)))
	}
	without := found(`{"all":[`+inFolder+`,{"not":{"meaning":"boats","best":40}}]}`, "")
	if want := sorted(found(inFolder, "")); !slices.Equal(sorted(slices.Concat(without, best)), want) {
		t.Errorf("a folder without the best: %d photos and %d, want %d", len(without), len(best), len(want))
	}
	two := found(`{"all":[{"meaning":"boats","best":600},{"meaning":"cats on a sofa","best":600}]}`, "")
	second := found(`{"meaning":"cats on a sofa","best":600}`, "")
	want := slices.DeleteFunc(found(`{"meaning":"boats","best":600}`, ""), func(id string) bool { return !slices.Contains(second, id) })
	if !slices.Equal(two, want) {
		t.Errorf("two meanings: %d photos, want %d", len(two), len(want))
	}
	if !slices.Equal(model.asked, []string{"boats", "cats on a sofa"}) {
		t.Errorf("the model was asked for %q", model.asked)
	}

	// Everything else that takes a selection means the same photos.
	text := `{"all":[{"meaning":"boats","best":40},` + inFolder + `]}`
	number := len(best)
	which := photolist.Which{Selection: json.RawMessage(text), Expected: &number}
	if chosen, err := repository.Choose(t.Context(), userID, which); err != nil || !slices.Equal(sorted(chosen), sorted(best)) {
		t.Errorf("changes are about %d photos, %v", len(chosen), err)
	}
	if originals, err := repository.Originals(t.Context(), userID, which); err != nil || len(originals) != number {
		t.Errorf("a download has %d photos, %v", len(originals), err)
	}
	if summary, err := repository.Summary(t.Context(), userID, which); err != nil || summary.Photos != number {
		t.Errorf("the summary is about %d photos, %v", summary.Photos, err)
	}
	months, err := repository.Months(t.Context(), userID, selection(t, text), "")
	counted := months.Undated.Photos
	for _, month := range months.Months {
		counted += month.Photos
	}
	if err != nil || counted != number {
		t.Errorf("the months have %d photos, %v", counted, err)
	}

	for text, sort := range map[string]string{
		loved: "meaning", `{"all":[{"meaning":"boats"},{"meaning":"cats on a sofa"}]}`: "meaning",
		`{"any":[{"meaning":"1"},{"meaning":"2"},{"meaning":"3"},{"meaning":"4"},{"meaning":"5"}]}`: "",
	} {
		_, err := repository.Page(t.Context(), userID, photolist.Query{Selection: selection(t, text), Sort: sort, Limit: 1})
		if _, isInput := errors.AsType[photolist.InputError](err); !isInput {
			t.Errorf("%s by %q: %v", text, sort, err)
		}
	}
	for _, text := range []string{
		`{"meaning":""}`, `{"meaning":" "}`, `{"meaning":"a\u0000b"}`, `{"meaning":"` + strings.Repeat("a", 257) + `"}`, `{"meaning":"a","best":0}`,
		`{"meaning":"a","best":10001}`, `{"like":"boats"}`, `{"best":3}`, `{"meaning":"a","like":"` + all[0] + `"}`,
	} {
		if _, err := photolist.ParseSelection(text); err == nil {
			t.Errorf("%s is a selection", text)
		}
	}
	missing, err := repository.Page(t.Context(), userID, photolist.Query{Selection: selection(t, `{"like":"`+testlibrary.ID("nothing", 1)+`"}`), Sort: "meaning", Limit: 1})
	if err != nil || len(missing.Photos) != 0 || len(missing.Missing) != 1 {
		t.Errorf("like nothing: %+v, %v", missing, err)
	}
}

// addSmartAlbum adds one for the whole library.
func addSmartAlbum(t *testing.T, pool *pgxpool.Pool, gallery *testsupport.Gallery, name, selection string) (id string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `
		INSERT INTO carlina.albums (library_id, created_by, private, name, selection) VALUES ($1::uuid, $2::uuid, FALSE, $3, $4::text::jsonb) RETURNING album_id::text`,
		gallery.LibraryID, gallery.UserID, name, selection).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// An album has the same photos wherever somebody names it, also if they are the
// best ones for a text.
func TestASmartAlbumByMeaningIsTheSameEverywhere(t *testing.T) {
	pool, gallery := openGallery(t)
	addModel(t, pool, false)
	for degrees := range 6 {
		name := []string{"a", "b"}[degrees%2] + fmt.Sprint(degrees)
		addVector(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: name + ".jpg"}), float64(10*degrees))
	}
	model := &embedder{vectors: map[string][]float32{"boats": direction(1), "cats": direction(41), "ships": direction(1)}}
	repository := withModel(pool, model)
	album := addSmartAlbum(t, pool, gallery, "Boats", `{"meaning":"boats","best":3}`)
	for text, want := range map[string][]string{
		`{"album":"` + album + `"}`:                                {"a0", "a2", "b1"},
		`{"all":[{"album":"` + album + `"},{"name":"b"}]}`:         {"b1"},
		`{"all":[{"meaning":"boats","best":3},{"name":"b"}]}`:      {"b1", "b3", "b5"},
		`{"all":[{"not":{"album":"` + album + `"}},{"name":"b"}]}`: {"b3", "b5"},
		// The best ones for another text are also looked for among those with a "b".
		`{"all":[{"all":[{"meaning":"boats","best":3},{"name":"b"}]},{"meaning":"cats","best":1}]}`: {"b5"},
		`{"all":[{"all":[{"meaning":"boats","best":3}]},{"all":[{"name":"b"}]}]}`:                   {"b1", "b3", "b5"},
	} {
		page, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Sort: "name", Limit: 10})
		got := []string{}
		for _, photo := range page.Photos {
			got = append(got, strings.TrimSuffix(photo.Name, ".jpg"))
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v, %v, want %v", text, got, err, want)
		}
	}
	if albums, err := repository.Albums(t.Context(), gallery.UserID); err != nil || len(albums) != 1 || albums[0].Photos != 3 || albums[0].Unavailable {
		t.Errorf("the albums: %+v, %v", albums, err)
	}

	// A photo that the model has not had yet only counts if it could be in the list.
	unprepared := gallery.AddPhoto(t, testsupport.Original{Name: "new.jpg"})
	for text, want := range map[string]int{
		`{"album":"` + album + `"}`:                                  1,
		`{"all":[{"album":"` + album + `"},{"name":"new"}]}`:         1,
		`{"all":[{"album":"` + album + `"},{"name":"b"}]}`:           0,
		`{"all":[{"meaning":"boats"},{"name":"b"}]}`:                 0,
		`{"all":[{"all":[{"album":"` + album + `"}]},{"name":"b"}]}`: 0,
	} {
		page, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Sort: "meaning", Limit: 10})
		if err != nil || page.Unprepared != want {
			t.Errorf("%s: %d photos are not prepared, %v, want %d", text, page.Unprepared, err, want)
		}
	}
	addVector(t, pool, unprepared, 170)

	// How many photos a suggestion would have shows only when somebody chooses it.
	suggestions, err := repository.Suggestions(t.Context(), gallery.UserID, "Boats  ", "", selection(t, `{"meaning":"boats"}`))
	want := []photolist.Suggestion{
		{Kind: "meaning", Label: "Boats", Condition: map[string]any{"meaning": "Boats"}},
		{Kind: "album", Label: "Boats", Condition: map[string]any{"album": album}, Exact: true},
	}
	if err != nil || !reflect.DeepEqual(suggestions, want) {
		t.Errorf("suggestions: %+v, %v", suggestions, err)
	}
	photo := walk(t, pool, gallery.UserID, photolist.Query{Sort: "name", Limit: 10})[0]

	// The best photos are never in the trash, also when somebody asks for that.
	gallery.SetTrashed(t, photo.ID, true)
	page, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, `{"all":[{"album":"`+album+`"},{"trashed":false}]}`), Limit: 10})
	if err != nil || len(page.Photos) != 3 {
		t.Errorf("without the trash: %d photos, %v", len(page.Photos), err)
	}
	gallery.SetTrashed(t, photo.ID, false)

	// Somebody switches the search off while the model is asked for the text of an album.
	addSmartAlbum(t, pool, gallery, "Ships", `{"meaning":"ships"}`)
	model.during = func() { testsupport.Exec(t, pool, `UPDATE carlina.library_search SET enabled = FALSE`) }
	if suggestions, err := repository.Suggestions(t.Context(), gallery.UserID, "ships", "", photolist.Selection{}); err != nil || len(suggestions) != 0 {
		t.Errorf("suggestions without search: %+v, %v", suggestions, err)
	}
	model.during = nil
	testsupport.Exec(t, pool, `UPDATE carlina.library_search SET enabled = TRUE`)
	labels, err := repository.Labels(t.Context(), gallery.UserID, `{"all":[{"meaning":"boats","best":5},{"best":5,"like":"`+photo.ID+`"}]}`)
	if err != nil || len(labels) != 2 || labels[0].Kind != "meaning" || labels[0].Label != "boats" || labels[1].Kind != "like" || labels[1].Label != photo.Name {
		t.Errorf("labels: %+v, %v", labels, err)
	}
}

// An empty list would say that there are no such photos.
// By date, a poor match would stand between the good ones.
func TestOnlyPhotosThatFitWell(t *testing.T) {
	pool, gallery := openGallery(t)
	addModel(t, pool, false)
	var photos []string
	for _, degrees := range []float64{10, 84, 86, 120} { // 85 are as far as a good one can be
		photo := gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprintf("%.0f.jpg", degrees)})
		addVector(t, pool, photo, degrees)
		photos = append(photos, photo.AssetID)
	}
	repository := withModel(pool, &embedder{vectors: map[string][]float32{"boats": direction(0), "łodzie": direction(-4), "submarines": direction(-70)}})
	for _, test := range []struct {
		text string
		want []string
	}{
		{`{"meaning":"boats","good":true}`, photos[:2]},
		{`{"meaning":"boats","good":true,"best":1}`, photos[:1]},
		{`{"meaning":"boats","good":false}`, photos},
		{`{"meaning":"łodzie","good":true}`, photos[:1]},
		{`{"meaning":"submarines","good":true}`, photos[:1]},
		// All of these are far away, and only the best of them count.
		{`{"all":[{"meaning":"łodzie","good":true},{"not":{"name":"10"}}]}`, photos[1:3]},
	} {
		for _, order := range []string{"meaning", "taken", "taken_oldest"} {
			found := ids(walkIn(t, repository, gallery.UserID, photolist.Query{Selection: selection(t, test.text), Sort: order, Limit: 2}))
			if order != "meaning" {
				found = sorted(found)
			}
			want := test.want
			if order != "meaning" {
				want = sorted(want)
			}
			if !slices.Equal(found, want) {
				t.Errorf("%s by %q: %v, want %v", test.text, order, found, want)
			}
		}
		months, err := repository.Months(t.Context(), gallery.UserID, selection(t, test.text), "taken")
		counted := months.Undated.Photos
		for _, month := range months.Months {
			counted += month.Photos
		}
		if err != nil || counted != len(test.want) {
			t.Errorf("%s: the months have %d photos, want %d, %v", test.text, counted, len(test.want), err)
		}
	}
	if _, err := photolist.ParseSelection(`{"like":"` + photos[0] + `","good":true}`); err == nil {
		t.Error("nobody knows which photos are good enough beside another one")
	}
}

func TestSearchByMeaningSaysWhyItCannotAnswer(t *testing.T) {
	pool, gallery := openGallery(t)
	viewer := gallery.AddMember(t, "viewer", "viewer")
	addModel(t, pool, false)
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "boat.jpg"})
	model := &embedder{err: errors.New("no connection"), vectors: map[string][]float32{"boats": direction(1)}}
	repository := withModel(pool, model)
	album := addSmartAlbum(t, pool, gallery, "Boats", `{"meaning":"boats"}`)
	number := 1
	unavailable := func(what string, repository *photolist.Repository, words, text string) {
		t.Helper()
		which := photolist.Which{Selection: json.RawMessage(text), Expected: &number}
		_, page := repository.Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Limit: 10})
		_, months := repository.Months(t.Context(), gallery.UserID, selection(t, text), "")
		_, choose := repository.Choose(t.Context(), gallery.UserID, which)
		_, summary := repository.Summary(t.Context(), gallery.UserID, which)
		_, originals := repository.Originals(t.Context(), gallery.UserID, which)
		_, shown := repository.Map(t.Context(), gallery.UserID, selection(t, text), photolist.Box{West: -180, South: -90, East: 180, North: 90}, 0)
		for name, err := range map[string]error{"list": page, "months": months, "changes": choose, "summary": summary, "archive": originals, "map": shown} {
			if reason, ok := errors.AsType[photolist.Unavailable](err); !ok || !strings.Contains(string(reason), words) {
				t.Errorf("%s: the %s says %v", what, name, err)
			}
		}
		albums, err := repository.Albums(t.Context(), gallery.UserID)
		if err != nil || len(albums) != 1 || !albums[0].Unavailable || albums[0].Photos != 0 {
			t.Errorf("%s: the owner has the albums %+v, %v", what, albums, err)
		}
		// The name of an album can say what is on photos that this person may not see.
		if albums, err := repository.Albums(t.Context(), viewer); err != nil || len(albums) != 0 {
			t.Errorf("%s: a viewer has the albums %+v, %v", what, albums, err)
		}
		if _, err := repository.Album(t.Context(), viewer, album); !errors.Is(err, photolist.ErrNoAnswer) {
			t.Errorf("%s: a viewer opens the album: %v", what, err)
		}
	}
	const text = `{"not":{"meaning":"boats"}}`
	unavailable("the model does not answer", repository, "does not answer", text)
	if len(model.asked) != 1 {
		t.Errorf("a model that does not answer was asked %d times", len(model.asked))
	}
	if suggestions, err := repository.Suggestions(t.Context(), gallery.UserID, "boats", "", photolist.Selection{}); err != nil || len(suggestions) != 1 || suggestions[0].Kind != "meaning" {
		t.Errorf("suggestions: %+v, %v", suggestions, err)
	}

	model.err = nil
	repository = withModel(pool, model)
	unavailable("no vector", repository, "not prepared", text)
	if details, err := repository.Details(t.Context(), viewer, photo.AssetID); err != nil || details.May.Like {
		t.Errorf("a photo without a vector: %+v, %v", details.May, err)
	}
	unavailable("like a photo without a vector", repository, "not prepared", `{"like":"`+photo.AssetID+`"}`)

	addVector(t, pool, photo, 1)
	if details, err := repository.Details(t.Context(), viewer, photo.AssetID); err != nil || !details.May.Like {
		t.Errorf("a photo with a vector: %+v, %v", details.May, err)
	}
	if album, err := repository.Album(t.Context(), viewer, album); err != nil || album.Photos != 1 {
		t.Errorf("the album: %+v, %v", album, err)
	}
	// There are really none here.
	page, err := repository.Page(t.Context(), viewer, photolist.Query{Selection: selection(t, `{"all":[{"meaning":"boats"},{"name":"cat"}]}`), Sort: "meaning", Limit: 10})
	if err != nil || len(page.Photos) != 0 {
		t.Errorf("no photo with this name: %+v, %v", page, err)
	}
	if everything, err := repository.Page(t.Context(), viewer, photolist.Query{Selection: selection(t, `{"not":{"all":[{"meaning":"boats"},{"name":"cat"}]}}`), Limit: 10}); err != nil || len(everything.Photos) != 1 {
		t.Errorf("all but none: %+v, %v", everything, err)
	}

	best := func(selected string) photolist.Page {
		t.Helper()
		page, err := repository.Page(t.Context(), viewer, photolist.Query{Selection: selection(t, selected), Sort: "meaning", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := best(`{"meaning":"boats"}`); len(page.Photos) != 1 || page.Unprepared != 0 {
		t.Errorf("all photos are prepared: %+v", page)
	}
	gallery.AddPhoto(t, testsupport.Original{Name: "new.jpg"})
	unreadable := gallery.AddPhoto(t, testsupport.Original{Name: "unreadable.jpg"})
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.photo_vectors (revision_id, space_id, failure, attempts, retry_at)
		SELECT $1::uuid, search_space_id, 'unreadable', 1, clock_timestamp() FROM carlina.installation`, unreadable.RevisionID)
	if page := best(`{"meaning":"boats"}`); len(page.Photos) != 1 || page.Unprepared != 1 {
		t.Errorf("one photo is new, and one cannot be read: %+v", page)
	}
	if page := best(`{"all":[{"meaning":"boats"},{"name":"boat"}]}`); len(page.Photos) != 1 || page.Unprepared != 0 {
		t.Errorf("the new photo has another name: %+v", page)
	}

	testsupport.Exec(t, pool, `UPDATE carlina.library_search SET enabled = FALSE`)
	unavailable("search is off", repository, "switched off", text)
	unavailable("search is off, like a photo", repository, "switched off", `{"like":"`+photo.AssetID+`"}`)
	if details, err := repository.Details(t.Context(), gallery.UserID, photo.AssetID); err != nil || details.May.Like {
		t.Errorf("search is off: %+v, %v", details.May, err)
	}
	if suggestions, err := repository.Suggestions(t.Context(), gallery.UserID, "boats", "", photolist.Selection{}); err != nil || len(suggestions) != 0 {
		t.Errorf("search is off, suggestions: %+v, %v", suggestions, err)
	}
	unavailable("no model", photolist.New(pool), "switched off", text)
}

// A text goes to a model outside the house only if the library that it is from has
// allowed it.
func TestTheTextOfAnAlbumStaysInTheHouse(t *testing.T) {
	pool, gallery := openGallery(t)
	other := testsupport.NewGallery(t, pool, "other")
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by) VALUES ($1::uuid, $2::uuid, 'viewer', $3::uuid)`,
		other.LibraryID, gallery.UserID, other.UserID)
	addModel(t, pool, true)
	for _, library := range []*testsupport.Gallery{gallery, other} {
		addVector(t, pool, library.AddPhoto(t, testsupport.Original{Name: "boat.jpg"}), 1)
	}
	model := &embedder{vectors: map[string][]float32{"boats": direction(1), "secret": direction(1)}}
	repository := withModel(pool, model)
	number := func(text string) (int, error) {
		page, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Limit: 10})
		return len(page.Photos), err
	}
	if _, err := number(`{"meaning":"boats"}`); err == nil || len(model.asked) != 0 {
		t.Errorf("without a permission: %v, asked for %q", err, model.asked)
	}
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.consents (library_id, provider_id, provider_config_digest, given_by)
		SELECT $1::uuid, space.provider_id, repeat('a', 64), $2::uuid
		FROM carlina.installation JOIN carlina.embedding_spaces AS space ON space.space_id = search_space_id`, gallery.LibraryID, gallery.UserID)
	if photos, err := number(`{"meaning":"boats"}`); err != nil || photos != 1 {
		t.Errorf("with the permission of one library: %d photos, %v", photos, err)
	}
	album := addSmartAlbum(t, pool, other, "Secret", `{"meaning":"secret"}`)
	if _, err := number(`{"album":"` + album + `"}`); err == nil || !slices.Equal(model.asked, []string{"boats"}) {
		t.Errorf("the text of an album of the other library: %v, asked for %q", err, model.asked)
	}
}

func TestNobodyFindsAHiddenPhotoByMeaning(t *testing.T) {
	for name, change := range map[string]string{
		"the person has left":              `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE role = 'viewer'`,
		"the person is disabled":           `UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE username = 'viewer'`,
		"the owner of the source has left": `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE role = 'owner'`,
		"the source is disconnected":       `UPDATE carlina.source_bindings SET state = 'revoked'`,
		"the folder is not chosen":         `UPDATE carlina.source_selection_decisions SET action = 'exclude'`,
		"the photo is in the trash":        ``,
	} {
		t.Run(name, func(t *testing.T) {
			pool, gallery := openGallery(t)
			addModel(t, pool, false)
			viewer := gallery.AddMember(t, "viewer", "viewer")
			photo := gallery.AddFolderPhoto(t, testsupport.Original{Name: "secret.jpg", SHA256: strings.Repeat("a", 64)})
			other := gallery.AddPhoto(t, testsupport.Original{Name: "other.jpg"})
			addVector(t, pool, photo, 0)
			addVector(t, pool, other, 10)
			repository := withModel(pool, &embedder{vectors: map[string][]float32{"boats": direction(1)}})
			first := func(text string) (string, photolist.Page) {
				t.Helper()
				page, err := repository.Page(t.Context(), viewer, photolist.Query{Selection: selection(t, text), Sort: "meaning", Limit: 1})
				if _, unavailable := errors.AsType[photolist.Unavailable](err); err != nil && !unavailable {
					t.Fatal(err)
				}
				if len(page.Photos) == 0 {
					return "", page
				}
				return page.Photos[0].ID, page
			}
			const meaning = `{"meaning":"boats","best":1}`
			like := `{"like":"` + photo.AssetID + `"}`
			if byText, _ := first(meaning); byText != photo.AssetID {
				t.Fatalf("before: %s", byText)
			}
			if byPhoto, _ := first(like); byPhoto != photo.AssetID {
				t.Fatalf("before: %s", byPhoto)
			}
			testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
				if err == nil && change != "" {
					_, err = tx.Exec(ctx, change)
				}
				return err
			})
			if change == "" {
				gallery.SetTrashed(t, photo.AssetID, true)
			} else if strings.Contains(change, "decisions") {
				testsupport.Relist(t, pool, photo.AssetID)
			}
			want := other.AssetID
			if strings.Contains(name, "person") {
				want = ""
			}
			if byText, _ := first(meaning); byText != want {
				t.Errorf("after: %q, want %q", byText, want)
			}
			// What is like a hidden photo would say what is on it. Everybody sees the trash.
			if byPhoto, page := first(like); change != "" && (byPhoto != "" || len(page.Missing) != 1) || change == "" && byPhoto != other.AssetID {
				t.Errorf("like the photo: %q, %+v", byPhoto, page)
			}
			labels, err := repository.Labels(t.Context(), viewer, like)
			if err != nil || len(labels) != 1 || labels[0].Missing != (change != "") || (labels[0].Label != "") != (change == "") {
				t.Errorf("the photo is called %+v, %v", labels, err)
			}
		})
	}
}
