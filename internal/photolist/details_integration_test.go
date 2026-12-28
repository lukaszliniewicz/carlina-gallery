//go:build integration

package photolist_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// addPlaces adds two towns and their region. The second town has another name.
func addPlaces(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.places (place_id, name, other_names, search, country, region_id, population, position) VALUES
			(1, 'Pomorskie', '{}', 'pomerania'||E'\n'||'pomorskie', 'PL', 1, 0, NULL),
			(11, 'Hel', '{}', 'hel', 'PL', 1, 3000, ST_MakePoint(18.80, 54.60)::geography),
			(12, 'Gdańsk', '{"de":"Danzig"}', 'danzig'||E'\n'||'gdansk', 'PL', 1, 460000, ST_MakePoint(18.65, 54.35)::geography)`)
}

// locate says where the camera was.
func locate(t *testing.T, pool *pgxpool.Pool, photo testsupport.Photo, longitude, latitude float64) {
	t.Helper()
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point)
		SELECT revision_id, asset_id, library_id, 'exif', 'exif.v1', ST_SetSRID(ST_MakePoint($2, $3), 4326)
		FROM carlina.asset_revisions WHERE revision_id = $1::uuid`, photo.RevisionID, longitude, latitude)
	findPlaces(t, pool)
}

func findPlaces(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	testsupport.Exec(t, pool, `UPDATE carlina.asset_locations AS location SET place_id = `+placenames.PhotoPlaceSQL)
}

func detailsOf(t *testing.T, pool *pgxpool.Pool, userID, photoID string) photolist.Details {
	t.Helper()
	details, err := photolist.New(pool).Details(t.Context(), userID, photoID)
	if err != nil {
		t.Fatal(err)
	}
	return details
}

// rest is everything about a photo that is not in the lists.
func rest(t *testing.T, details photolist.Details) string {
	t.Helper()
	text, err := json.Marshal(details)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(text, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "photo")
	text, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestDetailsSayWhatIsKnown(t *testing.T) {
	pool, gallery := openGallery(t)
	kept := gallery.AddPhoto(t, testsupport.Original{Name: "kept.jpg", Bytes: 1000})
	want := `{"albums":[],"file":{"type":"image/jpeg","size":1000},` +
		`"may":{"change":true,"correct":true,"trash":true,"download":true,"like":false},"tags":[]}`
	details := detailsOf(t, pool, gallery.UserID, kept.AssetID)
	if got := rest(t, details); got != want || details.Photo.Name != "kept.jpg" {
		t.Errorf("a photo without anything: %s", got)
	}

	addPlaces(t, pool)
	photo := gallery.AddFolderPhoto(t, testsupport.Original{Name: "IMG_1.jpg", Bytes: 2000, SHA256: strings.Repeat("a", 64)})
	locate(t, pool, photo, 18.8001, 54.6001)
	testsupport.Exec(t, pool, `
		WITH top AS (
			INSERT INTO carlina.source_folders (source_binding_id, external_id, path)
			SELECT source_binding_id, 'top', '/photos/ada' FROM carlina.source_bindings RETURNING folder_id, source_binding_id
		), folder AS (
			INSERT INTO carlina.source_folders (source_binding_id, parent_id, external_id, path)
			SELECT source_binding_id, folder_id, 'folder', '/photos/ada/2024/Hel' FROM top RETURNING folder_id
		)
		UPDATE carlina.source_objects SET folder_id = folder.folder_id FROM folder`)
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = '2024-07-19T14:03:00' WHERE asset_id = $1::uuid`, photo.AssetID)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.photo_details (revision_id, library_id, camera_make, camera_model, lens, focal_length_mm, focal_length_35mm, aperture, exposure_seconds, iso, title)
		VALUES ($1::uuid, $2::uuid, 'Canon', 'EOS R6', 'RF24-105mm', 24, 36, 2.8, 0.004, 200, 'At the harbour')`, photo.RevisionID, gallery.LibraryID)
	var folder, tag string
	if err := pool.QueryRow(t.Context(), `
		WITH keyword AS (
			INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES (gen_random_uuid(), $2::uuid, '{Sea}', '{}') RETURNING keyword_id
		), given AS (
			INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT $1::uuid, keyword_id, 'file' FROM keyword
		)
		SELECT (SELECT folder_id::text FROM carlina.source_folders WHERE parent_id IS NOT NULL), keyword_id::text FROM keyword`,
		photo.AssetID, gallery.LibraryID).Scan(&folder, &tag); err != nil {
		t.Fatal(err)
	}
	details = detailsOf(t, pool, gallery.UserID, photo.AssetID)
	want = `{"added_by":"photos.owner","albums":[],` +
		`"camera":{"make":"Canon","model":"EOS R6","lens":"RF24-105mm","focal_length":24,"focal_length_35mm":36,"aperture":2.8,"exposure":0.004,"iso":200},` +
		`"camera_taken":"2024-07-19T14:03:00","caption":"At the harbour",` +
		`"file":{"type":"image/jpeg","size":2000,"source":"ada","folder":{"id":"` + folder + `","path":"2024/Hel"}},` +
		`"location":{"latitude":54.6001,"longitude":18.8001,"exact":true,"from":"camera","place":11},` +
		`"may":{"change":true,"correct":true,"trash":false,"download":true,"like":false},"tags":[{"id":"` + tag + `","name":"Sea","from":"file"}],"taken_from":"camera"}`
	if got := rest(t, details); got != want || details.Photo.Place != "Hel" {
		t.Errorf("a photo with everything, in %q:\n%s\nwant\n%s", details.Photo.Place, got, want)
	}

	// A model has seen something, and somebody has corrected some of it.
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, shown, model, text, made_at)
		SELECT $1::uuid, $2::uuid, detail, TRUE, 'example-large', text, '2026-12-20T10:00:00+02'
		FROM (VALUES ('caption', 'Two boats'), ('text', 'HEL 24'), ('landmarks', E'Hel Lighthouse\nPier')) AS seen (detail, text)`, photo.AssetID, photo.RevisionID)
	seen := func(want string) {
		t.Helper()
		details := detailsOf(t, pool, gallery.UserID, photo.AssetID)
		if got, err := json.Marshal([]any{details.Caption, details.Description, details.Text, details.Landmarks}); err != nil || string(got) != want {
			t.Errorf("seen are\n%s\nand not\n%s, %v", got, want, err)
		}
	}
	const by = `"model":"example-large","at":"2026-12-20T08:00:00Z"`
	seen(`["At the harbour",{"text":"Two boats",` + by + `},{"text":"HEL 24",` + by + `},{"names":["Hel Lighthouse","Pier"],` + by + `}]`)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.photo_corrections (asset_id, caption, text, landmarks, changed_by) VALUES ($1::uuid, 'Our boats', 'HEL 42', '', $2::uuid)`,
		photo.AssetID, gallery.UserID)
	seen(`["Our boats",{"text":"Two boats",` + by + `},{"text":"HEL 42",` + by + `,"corrected":true},{"names":[],` + by + `,"corrected":true}]`)
	testsupport.Exec(t, pool, `DELETE FROM carlina.photo_descriptions`)
	seen(`["Our boats",null,{"text":"HEL 42","corrected":true},{"names":[],"corrected":true}]`)

	for _, id := range []string{"", "photo", gallery.LibraryID} {
		if _, err := photolist.New(pool).Details(t.Context(), gallery.UserID, id); !errors.Is(err, photolist.ErrNotFound) {
			t.Errorf("photo %q: %v", id, err)
		}
	}
}

func TestDetailsSayWhatAPersonMayDo(t *testing.T) {
	pool, gallery := openGallery(t)
	photo := gallery.AddPhoto(t, testsupport.Original{})
	for role, want := range map[string]photolist.May{
		"viewer":      {Download: true},
		"contributor": {Change: true, Download: true}, // somebody else has added it
		"manager":     {Change: true, Correct: true, Trash: true, Download: true},
	} {
		if got := detailsOf(t, pool, gallery.AddMember(t, "a."+role, role), photo.AssetID).May; got != want {
			t.Errorf("%s: %+v, want %+v", role, got, want)
		}
	}
	if _, err := photolist.New(pool).Details(t.Context(), testsupport.NewGallery(t, pool, "other").UserID, photo.AssetID); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("somebody from another library: %v", err)
	}
}

// The name of a village says as much as a position. So the name, the position and
// what a search finds all follow the same rule.
func TestAPlaceHasTheNameThatAPersonMayKnow(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "a.jpg"})
	locate(t, pool, photo, 18.8001, 54.6001)
	gallery.AddPhoto(t, testsupport.Original{Name: "b.jpg"})
	const town, region = `{"place":11} {"words":"hel"}`, `{"place":1} {"words":"Pomorskie"} {"words":"\"pomerania\""} {"country":"PL"} {"words":"poland"}`
	for _, test := range []struct{ person, photo, name, finds, hides string }{
		{"exact", "exact", "Hel", town + " " + region, `{"place":12} {"place":99} {"words":"danzig"}`},
		{"coarse", "exact", "Pomorskie", region, town},
		{"exact", "coarse", "Pomorskie", region, town},
		{"hidden", "exact", "", "", town + " " + region},
		{"exact", "hidden", "", "", town + " " + region},
	} {
		testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET location_precision = $1`, test.person)
		testsupport.Exec(t, pool, `UPDATE carlina.asset_locations SET release_policy = $1`, test.photo)
		findPlaces(t, pool)
		details := detailsOf(t, pool, gallery.UserID, photo.AssetID)
		if exact := details.Location != nil && details.Location.Exact && details.Location.Latitude == 54.6001; details.Photo.Place != test.name ||
			(details.Location == nil) != (test.name == "") || exact != (test.name == "Hel") {
			t.Errorf("person %s, photo %s: in %q at %+v, want %q", test.person, test.photo, details.Photo.Place, details.Location, test.name)
		}
		if number := map[string]int{"Hel": 11, "Pomorskie": 1}[test.name]; number != 0 && (details.Location.Place == nil || *details.Location.Place != number) {
			t.Errorf("person %s, photo %s: %s has the number %v", test.person, test.photo, test.name, details.Location.Place)
		}
		want := map[string]string{
			"":    "[]",
			"Hel": `[{"id":11,"name":"Hel","region":{"id":1,"name":"Pomorskie"},"country":"PL","photos":1}]`, "Pomorskie": `[{"id":1,"name":"Pomorskie","country":"PL","photos":1}]`,
		}[test.name]
		if places, err := photolist.New(pool).PlacesOfPhotos(t.Context(), gallery.UserID); err != nil {
			t.Error(err)
		} else if got, _ := json.Marshal(places); string(got) != want {
			t.Errorf("person %s, photo %s: the places are %s, want %s", test.person, test.photo, got, want)
		}
		for wanted, texts := range map[int]string{1: test.finds, 0: test.hides} {
			for _, text := range strings.Fields(texts) {
				page, err := photolist.New(pool).Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Limit: 10})
				if err != nil || len(page.Photos) != wanted || wanted == 1 && page.Photos[0].Place != test.name {
					t.Errorf("person %s, photo %s: %s finds %+v, %v", test.person, test.photo, text, page.Photos, err)
				}
			}
		}
	}
}

// Two libraries can tell the same person different things.
func TestTheRuleForPlacesIsThatOfTheLibrary(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	other := testsupport.NewGallery(t, pool, "other")
	locate(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: "mine.jpg"}), 18.80, 54.60)
	locate(t, pool, other.AddPhoto(t, testsupport.Original{Name: "other.jpg"}), 18.80, 54.60)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by, location_precision)
		VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid, 'coarse')`, other.LibraryID, gallery.UserID)
	for text, want := range map[string]string{`{"place":11}`: "mine.jpg in Hel", `{"place":1}`: "mine.jpg in Hel, other.jpg in Pomorskie"} {
		page, err := photolist.New(pool).Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Sort: "name", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		found := []string{}
		for _, photo := range page.Photos {
			found = append(found, fmt.Sprintf("%s in %s", photo.Name, photo.Place))
		}
		if got := strings.Join(found, ", "); got != want {
			t.Errorf("%s finds %s, want %s", text, got, want)
		}
	}
}

func TestPlacesToChooseFrom(t *testing.T) {
	pool, _ := openGallery(t)
	addPlaces(t, pool)
	for text, want := range map[string]string{
		"": "[]", "he": `[{"id":11,"name":"Hel","region":"Pomorskie","country":"PL"}]`, "DANZ": `[{"id":12,"name":"Gdańsk","region":"Pomorskie","country":"PL"}]`,
		"gdań": `[{"id":12,"name":"Gdańsk","region":"Pomorskie","country":"PL"}]`, "el": "[]", "pomorskie": "[]",
	} {
		places, err := photolist.New(pool).Places(t.Context(), text)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := json.Marshal(places); string(got) != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}
