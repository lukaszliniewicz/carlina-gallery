//go:build integration

package photolist_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// What two labels of one kind mean, an album keeps.
func TestLabelsOfAlternatives(t *testing.T) {
	pool, gallery := openGallery(t)
	labels, err := photolist.New(pool).Labels(t.Context(), gallery.UserID,
		`{"all":[{"any":[{"taken":"2023"},{"taken":"2024-summer"},{"country":"PL"}]},{"camera":"X-T5"},{"any":[{"all":[{"taken":"2001"}]}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, label := range labels {
		found = append(found, fmt.Sprintf("%s %s %t", label.Kind, label.Label, label.Or))
	}
	if got := strings.Join(found, ", "); got != "date 2023 false, date Summer 2024 true, place Poland true, camera X-T5 false, all  false" {
		t.Errorf("the labels are %s", got)
	}
}

// addNames gives the first photo everything by which it can be found, and the
// other ones a part of it.
func addNames(t *testing.T, pool *pgxpool.Pool, gallery *testsupport.Gallery, photos ...testsupport.Photo) {
	t.Helper()
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES
			(md5('Sea')::uuid, $1::uuid, '{Sea}', '{}'), (md5('Black Sea')::uuid, $1::uuid, '{Black Sea}', '{}'),
			(md5('Łódź')::uuid, $1::uuid, '{Łódź}', '{}'), (md5('Seagull')::uuid, $1::uuid, '{Bird,Seagull}', ARRAY[md5('Bird')::uuid])`, gallery.LibraryID)
	for index, photo := range photos {
		testsupport.Exec(t, pool, `
			INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id)
			SELECT $1::uuid, keyword_id, library_id FROM carlina.file_keywords
			WHERE path = '{Sea}' OR $2::integer < 2 AND path = '{Black Sea}' OR $2 < 1 AND path = '{Łódź}'`, photo.RevisionID, index)
		testsupport.Exec(t, pool, `
			INSERT INTO carlina.photo_details (revision_id, library_id, camera_make, camera_model)
			SELECT revision_id, library_id, CASE $2::integer WHEN 0 THEN 'FUJIFILM' ELSE 'Canon' END, CASE $2 WHEN 0 THEN 'X-T4' WHEN 1 THEN 'Canon EOS 5D' ELSE 'CANON EOS 5D' END
			FROM carlina.asset_revisions WHERE revision_id = $1::uuid ON CONFLICT (revision_id) DO UPDATE SET camera_make = EXCLUDED.camera_make, camera_model = EXCLUDED.camera_model`,
			photo.RevisionID, index)
		testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = make_timestamp(2024 - $2::integer / 2, 7, 1 + $2, 12, 0, 0) WHERE revision_id = $1::uuid`, photo.RevisionID, index)
		testsupport.Relist(t, pool, photo.AssetID)
	}
	testsupport.Exec(t, pool, `INSERT INTO carlina.photo_tags SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now`)
}

// suggested writes suggestions as "kind label photos", and checks that each of
// them finds as many photos as it says.
func suggested(t *testing.T, pool *pgxpool.Pool, userID, text, kind, within string) string {
	t.Helper()
	suggestions, err := photolist.New(pool).Suggestions(t.Context(), userID, text, kind, selection(t, within))
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, suggestion := range suggestions {
		condition, err := json.Marshal(suggestion.Condition)
		if err != nil {
			t.Fatal(err)
		}
		both := string(condition)
		if within != "" {
			both = `{"all":[` + both + `,` + within + `]}`
		}
		if photos := len(walk(t, pool, userID, photolist.Query{Selection: selection(t, both), Limit: 100})); photos != suggestion.Photos {
			t.Errorf("%s %s says %d photos, and %s finds %d", suggestion.Kind, suggestion.Label, suggestion.Photos, both, photos)
		}
		labels, err := photolist.New(pool).Labels(t.Context(), userID, string(condition))
		named := suggestion.Label
		if suggestion.Kind == "place" {
			named, _, _ = strings.Cut(named, " (") // Whether there are two of them is too much to ask for each label.
		}
		if err != nil || len(labels) != 1 || labels[0].Kind != suggestion.Kind || !strings.EqualFold(labels[0].Label, named) || labels[0].Missing {
			t.Errorf("%s is called %+v, %v, and %s before", condition, labels, err, suggestion.Label)
		}
		found = append(found, fmt.Sprintf("%s %s %d", suggestion.Kind, suggestion.Label, suggestion.Photos))
	}
	return strings.Join(found, ", ")
}

func TestSuggestions(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	photos := []testsupport.Photo{
		gallery.AddFolderPhoto(t, testsupport.Original{Name: "0.jpg", SHA256: strings.Repeat("a", 64)}),
		gallery.AddPhoto(t, testsupport.Original{Name: "1.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "2.jpg"}),
	}
	addNames(t, pool, gallery, photos...)
	gallery.AddPhoto(t, testsupport.Original{Name: "nothing is known.jpg"})
	locate(t, pool, photos[0], 18.80, 54.60)
	locate(t, pool, photos[1], 18.65, 54.35)
	for name, private := range map[string]bool{"Seaside": false, "Search": true, "Empty": false} {
		testsupport.Exec(t, pool, `
			WITH album AS (INSERT INTO carlina.albums (library_id, created_by, private, name) VALUES ($1::uuid, $2::uuid, $3, $4) RETURNING album_id)
			INSERT INTO carlina.album_photos (album_id, asset_id, position) SELECT album_id, $5::uuid, 1 FROM album WHERE $4 <> 'Empty'`,
			gallery.LibraryID, gallery.UserID, private, name, photos[1].AssetID)
	}
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.albums (library_id, created_by, private, name, selection) VALUES ($1::uuid, $2::uuid, FALSE, 'Zoom', '{"camera": "Canon EOS 5D"}')`,
		gallery.LibraryID, gallery.UserID)
	person := ""
	if err := pool.QueryRow(t.Context(), `SELECT display_name FROM carlina.users WHERE user_id = $1::uuid`, gallery.UserID).Scan(&person); err != nil {
		t.Fatal(err)
	}
	viewer := gallery.AddMember(t, "viewer", "viewer")
	// A library begins with some tags that no photo has yet. "Animals" is one of them.
	var group string
	if err := pool.QueryRow(t.Context(), `SELECT label FROM carlina.active_tags WHERE library_id = $1::uuid AND facet = 'subject' AND ancestors = '{}'`, gallery.LibraryID).Scan(&group); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct{ userID, text, kind, within, want string }{
		{gallery.UserID, "sea", "", "", "tag Sea 3, album Search 1, album Seaside 1, tag Black Sea 2"},
		{viewer, " SEA ", "", "", "tag Sea 3, album Seaside 1, tag Black Sea 2"},
		{viewer, "sea", "album", "", "album Seaside 1"},
		{viewer, "sea", "", `{"camera":"x-t4"}`, "tag Sea 1, tag Black Sea 1"},
		{viewer, "lodz", "", "", "tag Łódź 1"},
		{viewer, "ea", "", "", "tag Sea 3, tag Black Sea 2, album Seaside 1"},
		{viewer, "danzig", "", "", "place Gdańsk 1"},
		{viewer, "pomor", "", "", "place Pomorskie 2"},
		{viewer, "canon", "", "", "camera Canon EOS 5D 2"},
		{viewer, "x-t", "", "", "camera FUJIFILM X-T4 1"},
		{viewer, "polska", "", "", "place Poland 2"},
		{viewer, "2024", "", "", "date 2024 2, date July 2024 2, date Summer 2024 2"},
		{viewer, "2024-07", "", "", "date July 2024 2"},
		{viewer, "july", "", "", "date July 2024 2, date July 2023 1"},
		{viewer, "lipca 2023", "", "", "date July 2023 1"},
		{viewer, "jul 2023", "", "", "date July 2023 1"},
		{viewer, "summer", "", "", "date Summer 2024 2, date Summer 2023 1"},
		{viewer, "lato 2023", "", "", "date Summer 2023 1"},
		{viewer, "august", "", "", ""},
		{viewer, person, "", "", "uploader " + person + " 1"},
		{viewer, "empty", "", "", ""},
		{viewer, "zoom", "", "", "album Zoom 2"},
		{viewer, "", "album", "", "album Seaside 1, album Zoom 2"},
		{viewer, "seagull", "", "", ""},
		{viewer, "seagull", "any-tag", "", ""},
		{viewer, "animals", "", "", ""},
		{viewer, "animals", "tag", "", ""},
		{viewer, "animals", "any-tag", "", "tag Animals 0"},
		{viewer, group, "any-tag", "", ""},
		{viewer, "%", "", "", ""},
		{viewer, "", "tag", "", "tag Sea 3, tag Black Sea 2, tag Łódź 1"},
		{viewer, "", "tag", `{"camera":"Canon EOS 5D"}`, "tag Black Sea 1"},
		{viewer, "", "", `{"tag":"` + keyword(t, pool, "Sea") + `"}`,
			"place Pomorskie 2, tag Black Sea 2, camera Canon EOS 5D 2, date 2024 2, uploader " + person + " 1, album Seaside 1, place Poland 2, date July 2024 2, tag Łódź 1"},
	} {
		got := suggested(t, pool, test.userID, test.text, test.kind, test.within)
		if test.text == "" && test.kind == "" {
			// The first one of each kind and then the second ones, whatever they are.
			kinds := func(list string) (kinds []string) {
				for one := range strings.SplitSeq(list, ", ") {
					kinds = append(kinds, strings.Fields(one)[0])
				}
				return kinds
			}
			if !slices.Equal(kinds(got), kinds(test.want)) {
				t.Errorf("without a text: %s, want the kinds of %s", got, test.want)
			}
			continue
		}
		if got != test.want {
			t.Errorf("%q in %q within %s: %s, want %s", test.text, test.kind, test.within, got, test.want)
		}
	}
	// Also when there are too many to look at each of them.
	for text, unused := range map[string]bool{"a": true, "": false} {
		if got := suggested(t, pool, viewer, text, "any-tag", ""); strings.Contains(got+",", " 0,") != unused {
			t.Errorf("%q in all tags: %s", text, got)
		}
	}
	// Those without a photo do not take the place of the others.
	if got := suggested(t, pool, viewer, "a", "tag", ""); got != "tag Sea 3, tag Black Sea 2" {
		t.Errorf("tags of photos with an a: %s", got)
	}
	for words, want := range map[string]string{
		"poland": "0 1", "USA": "", "july": "0 1 2", `"lipca 2023"`: "2", "summer 2024": "0 1", "2023": "2", "jul": "", "december": "",
		"seaside": "1", "search": "", "fujifilm": "0", "canon lato": "1 2", person: "", "zoom": "",
	} {
		// Something before it, so that the words are not alone.
		text, err := json.Marshal(map[string]any{"all": []any{map[string]any{"taken": map[string]string{"from": "2001-01-01"}}, map[string]string{"words": words}}})
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, photo := range walk(t, pool, viewer, photolist.Query{Selection: selection(t, string(text)), Sort: "name", Limit: 100}) {
			found = append(found, strings.TrimSuffix(photo.Name, ".jpg"))
		}
		if got := strings.Join(found, " "); got != want {
			t.Errorf("the words %s find %q, want %q", words, got, want)
		}
	}
	if _, err := photolist.New(pool).Suggestions(t.Context(), viewer, "sea", "colour", photolist.Selection{}); err == nil {
		t.Error("there are colours")
	}
}

// Many names begin with the same letters, and the frequent ones would hide the one
// that somebody has written out.
func TestAnExactNameComesFirst(t *testing.T) {
	pool, gallery := openGallery(t)
	photos := []testsupport.Photo{gallery.AddPhoto(t, testsupport.Original{Name: "0.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "1.jpg"})}
	for index, name := range []string{"Car", "Cart", "Cargo", "Carpet", "Cardinal", "Carnival", "Carol", "Carp", "Carrot", "Cartoon", "Carving", "Łódź", "Łódź by night"} {
		testsupport.Exec(t, pool, `INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES (md5($2)::uuid, $1::uuid, ARRAY[$2], '{}')`, gallery.LibraryID, name)
		for _, photo := range photos[:min(len(photos), index+1)] {
			testsupport.Exec(t, pool, `INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id) VALUES ($1::uuid, md5($2)::uuid, $3::uuid)`, photo.RevisionID, name, gallery.LibraryID)
		}
	}
	testsupport.Exec(t, pool, `INSERT INTO carlina.photo_tags SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now`)
	for text, want := range map[string]string{"car": "Car", " CAR ": "Car", "lodz": "Łódź", "carn": ""} {
		suggestions, err := photolist.New(pool).Suggestions(t.Context(), gallery.UserID, text, "tag", photolist.Selection{})
		if err != nil || len(suggestions) == 0 {
			t.Fatalf("%q: %+v, %v", text, suggestions, err)
		}
		exact := ""
		if suggestions[0].Exact {
			exact = suggestions[0].Label
		}
		if exact != want || slices.ContainsFunc(suggestions[1:], func(one photolist.Suggestion) bool { return one.Exact }) {
			t.Errorf("%q: %+v, want %q alone as the exact one", text, suggestions, want)
		}
	}
}

// Whoever leaves out documents does not want to see receipts.
func TestATagHasThePhotosOfTheTagsBelowIt(t *testing.T) {
	pool, gallery := openGallery(t)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES
			(md5('Document')::uuid, $1::uuid, '{Document}', '{}'), (md5('Receipt')::uuid, $1::uuid, '{Document,Receipt}', ARRAY[md5('Document')::uuid]),
			(md5('Restaurant')::uuid, $1::uuid, '{Document,Receipt,Restaurant}', ARRAY[md5('Document')::uuid, md5('Receipt')::uuid]),
			(md5('Restaurant elsewhere')::uuid, $1::uuid, '{Places,Restaurant}', ARRAY[md5('Places')::uuid]), (md5('Group')::uuid, $1::uuid, '{Subject}', '{}')`, gallery.LibraryID)
	// A library begins with groups of tags. This one is called like a keyword, and has another tag in it.
	testsupport.Exec(t, pool, `
		UPDATE carlina.file_keywords SET path = ARRAY[(SELECT label FROM carlina.active_tags WHERE library_id = $1::uuid AND facet = 'subject' AND ancestors = '{}')]
		WHERE keyword_id = md5('Group')::uuid`, gallery.LibraryID)
	var group string
	if err := pool.QueryRow(t.Context(), `SELECT path[1] FROM carlina.file_keywords WHERE keyword_id = md5('Group')::uuid`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	for index, names := range [][]string{{"Document"}, {"Document", "Receipt", "Restaurant"}, {"Receipt"}, {"Restaurant elsewhere"}, {"Group"}, {}} {
		photo := gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprintf("%d.jpg", index)})
		testsupport.Exec(t, pool, `
			INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id)
			SELECT $1::uuid, md5(name)::uuid, $2::uuid FROM unnest($3::text[]) AS name`, photo.RevisionID, gallery.LibraryID, names)
		if len(names) == 0 {
			testsupport.Exec(t, pool, `
				INSERT INTO carlina.photo_tags (asset_id, tag_id, origin)
				SELECT $1::uuid, node_id, 'ai' FROM carlina.active_tags WHERE library_id = $2::uuid AND label = 'Animals'`, photo.AssetID, gallery.LibraryID)
		}
	}
	testsupport.Exec(t, pool, `INSERT INTO carlina.photo_tags SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now`)

	for text, want := range map[string]string{
		"document": "tag Document 3", "receipt": "tag Receipt 2", "restaurant": "tag Restaurant 2", "animals": "tag Animals 1", group: "tag " + group + " 1",
		// A photo with a tag and another one below it is still one photo.
		"": "tag Document 3, tag Receipt 2, tag Restaurant 2, tag Animals 1, tag " + group + " 1",
	} {
		got := suggested(t, pool, gallery.UserID, text, "tag", "")
		if text == "" {
			parts := strings.Split(got, ", ")
			slices.Sort(parts[3:])
			got = strings.Join(parts, ", ")
		}
		if got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
	for condition, want := range map[string]int{
		`{"not":{"tag":"` + keyword(t, pool, "Document") + `","below":true}}`: 3, `{"not":{"tag":"` + keyword(t, pool, "Document") + `"}}`: 4,
		`{"tag":"` + keyword(t, pool, "Group") + `","below":true}`: 1,
	} {
		if got := len(walk(t, pool, gallery.UserID, photolist.Query{Selection: selection(t, condition), Limit: 100})); got != want {
			t.Errorf("%s finds %d photos, want %d", condition, got, want)
		}
	}
	// The name of a tag below it is a name of its own.
	labels, err := photolist.New(pool).Labels(t.Context(), gallery.UserID, `{"all":[{"tag":"`+keyword(t, pool, "Receipt")+`","below":true},{"tag":"`+keyword(t, pool, "Restaurant elsewhere")+`"}]}`)
	if err != nil || len(labels) != 2 || labels[0].Label != "Receipt" || labels[1].Label != "Restaurant" {
		t.Errorf("labels: %+v, %v", labels, err)
	}
}

func TestThingsOfTheSameNameAreToldApart(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.places (place_id, name, other_names, search, country, region_id, population, position) VALUES
			(2, 'Opolskie', '{}', 'opolskie', 'PL', 2, 0, NULL), (21, 'Hel', '{}', 'hel', 'PL', 2, 30, ST_MakePoint(17.90, 50.60)::geography)`)
	photos := []testsupport.Photo{gallery.AddPhoto(t, testsupport.Original{Name: "0.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "1.jpg"})}
	locate(t, pool, photos[0], 18.80, 54.60)
	locate(t, pool, photos[1], 17.90, 50.60)
	makers := []string{gallery.UserID, gallery.AddMember(t, "second", "contributor")}
	var names []string
	for index, maker := range makers {
		testsupport.Exec(t, pool, `
			WITH album AS (INSERT INTO carlina.albums (library_id, created_by, private, name) VALUES ($1::uuid, $2::uuid, FALSE, 'Seaside') RETURNING album_id)
			INSERT INTO carlina.album_photos (album_id, asset_id, position) SELECT album_id, $3::uuid, 1 FROM album`, gallery.LibraryID, maker, photos[index].AssetID)
		name := ""
		if err := pool.QueryRow(t.Context(), `SELECT display_name FROM carlina.users WHERE user_id = $1::uuid`, maker).Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, "album Seaside ("+name+") 1")
	}
	// Both are in the same library, so its name would not help.
	got := strings.Split(suggested(t, pool, gallery.UserID, "seaside", "", ""), ", ")
	if slices.Sort(got); !slices.Equal(got, slices.Sorted(slices.Values(names))) {
		t.Errorf("albums %q, want %q", got, names)
	}
	if got := suggested(t, pool, gallery.UserID, "hel", "", ""); got != "place Hel (Opolskie) 1, place Hel (Pomorskie) 1" && got != "place Hel (Pomorskie) 1, place Hel (Opolskie) 1" {
		t.Errorf("towns: %s", got)
	}
}

func TestAMakerStandsForAllItsCameras(t *testing.T) {
	pool, gallery := openGallery(t)
	for index, camera := range [][2]string{{"Canon", "EOS R6"}, {"CANON", "Canon EOS 5D"}, {"FUJIFILM", "X-T4"}, {"", "Scanner"}, {"", "Scanner 2"}} {
		photo := gallery.AddPhoto(t, testsupport.Original{Name: strconv.Itoa(index) + ".jpg"})
		testsupport.Exec(t, pool, `
			INSERT INTO carlina.photo_details (revision_id, library_id, camera_make, camera_model)
			SELECT revision_id, library_id, NULLIF($2, ''), $3 FROM carlina.asset_revisions WHERE revision_id = $1::uuid
			ON CONFLICT (revision_id) DO UPDATE SET camera_make = EXCLUDED.camera_make, camera_model = EXCLUDED.camera_model`, photo.RevisionID, camera[0], camera[1])
		testsupport.Relist(t, pool, photo.AssetID)
	}
	for text, want := range map[string]string{
		"canon": "camera CANON 2, camera Canon EOS 5D 1, camera Canon EOS R6 1", "fuji": "camera FUJIFILM X-T4 1",
		"x-t4": "camera FUJIFILM X-T4 1", "scanner": "camera Scanner 1, camera Scanner 2 1",
	} {
		if got := suggested(t, pool, gallery.UserID, text, "", ""); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}

// Most sources have a folder for the year.
func TestAWinterBeginsInTheYearBefore(t *testing.T) {
	pool, gallery := openGallery(t)
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "snow.jpg"})
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = '2024-01-15 12:00' WHERE revision_id = $1::uuid`, photo.RevisionID)
	testsupport.Relist(t, pool, photo.AssetID)
	if got := suggested(t, pool, gallery.UserID, "winter", "", ""); got != "date Winter 2023/24 1" {
		t.Errorf("winter: %s", got)
	}
}

func TestFoldersOfTheSameNameSayWhereTheyAre(t *testing.T) {
	library := testlibrary.New(t, 3000)
	same := 0
	for year := 2010; year < 2027; year++ {
		folders := strings.Split(suggested(t, library.Pool, testlibrary.ID("person", 2), strconv.Itoa(year), "folder", ""), ", ")
		names := map[string]bool{}
		for _, folder := range folders {
			name := folder[:strings.LastIndex(folder, " ")+1]
			if names[name] {
				t.Errorf("two folders are called %q", name)
			}
			names[name] = true
			if strings.Contains(name, "(") {
				same++
			}
		}
	}
	if same < 2 {
		t.Error("the library has no example")
	}
}

func keyword(t *testing.T, pool *pgxpool.Pool, name string) (id string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `SELECT md5($1)::uuid::text`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The name of a tag, a folder or an album can say what is on a hidden photo.
func TestNobodyLearnsANameWithoutAPhoto(t *testing.T) {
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
			addPlaces(t, pool)
			photo := gallery.AddFolderPhoto(t, testsupport.Original{Name: "0.jpg", SHA256: strings.Repeat("a", 64)})
			addNames(t, pool, gallery, photo)
			locate(t, pool, photo, 18.80, 54.60)
			testsupport.Exec(t, pool, `
				WITH album AS (INSERT INTO carlina.albums (library_id, created_by, private, name) VALUES ($1::uuid, $2::uuid, FALSE, 'Secret') RETURNING album_id)
				INSERT INTO carlina.album_photos (album_id, asset_id, position) SELECT album_id, $3::uuid, 1 FROM album`, gallery.LibraryID, gallery.UserID, photo.AssetID)
			gallery.AddFace(t, photo, gallery.AddPerson(t, "Somebody Secret"), 0.5)
			viewer := gallery.AddMember(t, "viewer", "viewer")
			// A second photo without any names, so that the first one's names say something.
			gallery.AddPhoto(t, testsupport.Original{Name: "other.jpg"})
			repository := photolist.New(pool)
			if shown := mapOf(t, pool, viewer, "", "", 5); shown.Photos != 1 || shown.Groups[0].Photo.ID != photo.AssetID {
				t.Fatalf("the map before: %+v", shown)
			}
			before, err := repository.Suggestions(t.Context(), viewer, "", "", photolist.Selection{})
			if err != nil || len(before) != 9 {
				t.Fatalf("before: %+v, %v", before, err)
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
			if shown := mapOf(t, pool, viewer, "", "", 5); shown.Photos != 0 || len(shown.Groups) != 0 {
				t.Errorf("the map after: %+v", shown)
			}
			after, err := repository.Suggestions(t.Context(), viewer, "", "", photolist.Selection{})
			if err != nil || len(after) != 0 {
				t.Errorf("after: %+v, %v", after, err)
			}
			for _, suggestion := range before {
				if some, err := repository.Suggestions(t.Context(), viewer, suggestion.Label, suggestion.Kind, photolist.Selection{}); err != nil || len(some) != 0 {
					t.Errorf("%s: %+v, %v", suggestion.Label, some, err)
				}
				if suggestion.Kind != "tag" && suggestion.Kind != "folder" && suggestion.Kind != "album" && suggestion.Kind != "person" && suggestion.Kind != "uploader" {
					continue
				}
				condition, _ := json.Marshal(suggestion.Condition)
				// The first label is of the photo itself, which this person did see before.
				labels, err := repository.Labels(t.Context(), viewer, string(condition))
				want := photolist.Label{Kind: suggestion.Kind, Condition: condition, Missing: true}
				if change == "" && suggestion.Kind != "person" {
					want.Missing = false // Everybody sees the trash. People have no photos there.
					want.Label = suggestion.Label
				}
				if err != nil || len(labels) != 1 || fmt.Sprintf("%+v", labels[0]) != fmt.Sprintf("%+v", want) {
					t.Errorf("%s is called %+v, %v", condition, labels, err)
				}
			}
		})
	}
}

func TestLabelsNameEachPartOfASelection(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	const unknown = `"00000000-0000-4000-8000-000000000001"`
	labels, err := photolist.New(pool).Labels(t.Context(), gallery.UserID, `{"all":[{"place":11},{"place":99},{"tag":`+unknown+`},{"album":`+unknown+
		`},{"folder":`+unknown+`,"subfolders":true},{"taken":"2024"},{"taken":"2024-07-19"},{"taken":{"from":"2024-01-01"}},{"camera":"X-T4"},{"favourite":"mine"},{"rating":{"min":4}},{"not":{"place":11}},{"not":{"tag":`+unknown+`}},{"not":{"type":"jpg"}},{"not":{"all":[{"place":11}]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(labels)
	if want := `[{"kind":"place","label":"Hel","condition":{"place":11}},{"kind":"place","condition":{"place":99},"missing":true},` +
		`{"kind":"tag","condition":{"tag":` + unknown + `},"missing":true},{"kind":"album","condition":{"album":` + unknown + `},"missing":true},` +
		`{"kind":"folder","condition":{"folder":` + unknown + `,"subfolders":true},"missing":true},{"kind":"date","label":"2024","condition":{"taken":"2024"}},` +
		`{"kind":"date","label":"19 July 2024","condition":{"taken":"2024-07-19"}},{"kind":"date","condition":{"taken":{"from":"2024-01-01"}}},` +
		`{"kind":"camera","label":"X-T4","condition":{"camera":"X-T4"}},{"kind":"favourite","condition":{"favourite":"mine"}},` +
		`{"kind":"rating","condition":{"rating":{"min":4}}},{"kind":"place","label":"Hel","condition":{"not":{"place":11}},"not":true},` +
		`{"kind":"tag","condition":{"not":{"tag":` + unknown + `}},"missing":true,"not":true},{"kind":"type","condition":{"not":{"type":"jpg"}},"not":true},` +
		`{"kind":"not","condition":{"not":{"all":[{"place":11}]}},"not":true}]`; string(got) != want {
		t.Errorf("labels %s\nwant %s", got, want)
	}
	for text, want := range map[string]int{"": 0, `{"all":[]}`: 0, `{"place":11}`: 1} {
		if labels, err := photolist.New(pool).Labels(t.Context(), gallery.UserID, text); err != nil || len(labels) != want {
			t.Errorf("%s: %+v, %v", text, labels, err)
		}
	}
	if _, err := photolist.New(pool).Labels(t.Context(), gallery.UserID, `{"colour":"red"}`); err == nil {
		t.Error("a selection that does not exist has a name")
	}
}
