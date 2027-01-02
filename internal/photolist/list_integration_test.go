//go:build integration

package photolist_test

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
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

func selection(t *testing.T, text string) photolist.Selection {
	t.Helper()
	selection, err := photolist.ParseSelection(text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return selection
}

// walk reads a whole list page by page, once forwards and once backwards.
func walk(t *testing.T, pool *pgxpool.Pool, userID string, query photolist.Query) []photolist.Photo {
	t.Helper()
	return walkIn(t, photolist.New(pool), userID, query)
}

func walkIn(t *testing.T, repository *photolist.Repository, userID string, query photolist.Query) []photolist.Photo {
	t.Helper()
	read := func() photolist.Page {
		page, err := repository.Page(t.Context(), userID, query)
		if err != nil {
			t.Fatalf("%+v: %v", query, err)
		}
		return page
	}
	var forwards, backwards []photolist.Photo
	page := read()
	for {
		forwards = append(forwards, page.Photos...)
		if page.Next == nil {
			break
		}
		if len(page.Photos) != query.Limit {
			t.Fatalf("a page before the end has %d photos, want %d", len(page.Photos), query.Limit)
		}
		query.After = *page.Next
		page = read()
	}
	query.After = ""
	backwards = page.Photos
	for page.Previous != nil {
		query.Before = *page.Previous
		page = read()
		backwards = slices.Concat(page.Photos, backwards)
	}
	if !slices.Equal(ids(forwards), ids(backwards)) {
		t.Fatalf("%+v: %d photos forwards and %d backwards, or in another order", query, len(forwards), len(backwards))
	}
	return forwards
}

func ids(list []photolist.Photo) []string {
	ids := make([]string, len(list))
	for index, photo := range list {
		ids[index] = photo.ID
	}
	return ids
}

// visible works out without the list which photos a person may see.
func visible(t *testing.T, pool *pgxpool.Pool, userID, condition string, arguments ...any) []string {
	t.Helper()
	rows, _ := pool.Query(t.Context(), `
		SELECT asset.asset_id::text FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id
		JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id = revision.blob_id
		JOIN carlina.library_memberships AS membership ON membership.library_id = asset.library_id AND membership.user_id = $1::uuid
		LEFT JOIN carlina.source_objects AS file ON file.source_object_id =
			(SELECT source_object_id FROM carlina.source_assets WHERE asset_id = asset.asset_id)
		LEFT JOIN carlina.photo_details AS details ON details.revision_id = revision.revision_id
		WHERE asset.state = 'active' AND `+access.CurrentAssetSourceVisibilitySQL+` AND (`+condition+`)
		ORDER BY 1`, append([]any{userID}, arguments...)...)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("%s: %v", condition, err)
	}
	return ids
}

func sorted(ids []string) []string { return slices.Sorted(slices.Values(ids)) }

func TestEveryoneSeesTheirPhotosOnceAndInOrder(t *testing.T) {
	library := testlibrary.New(t, 2000)
	repository := photolist.New(library.Pool)
	taken := func(photo photolist.Photo) string {
		if photo.Taken == nil {
			return ""
		}
		return *photo.Taken
	}
	for person := 1; person <= 5; person++ {
		userID := testlibrary.ID("person", person)
		want := visible(t, library.Pool, userID, "TRUE")
		for sort, order := range map[string]func(a, b photolist.Photo) int{
			"":             func(a, b photolist.Photo) int { return cmp.Compare(taken(b), taken(a)) },
			"added":        func(a, b photolist.Photo) int { return b.Added.Compare(a.Added) },
			"added_oldest": func(a, b photolist.Photo) int { return a.Added.Compare(b.Added) },
			"taken_oldest": func(a, b photolist.Photo) int {
				return cmp.Compare(cmp.Or(taken(a), "none"), cmp.Or(taken(b), "none"))
			},
			"name": nil,
		} {
			list := walk(t, library.Pool, userID, photolist.Query{Sort: sort, Limit: 97})
			if got := sorted(ids(list)); !slices.Equal(got, want) {
				t.Fatalf("person %d sees %d photos by %q, want %d", person, len(got), sort, len(want))
			}
			if order != nil && !slices.IsSortedFunc(list, order) {
				t.Errorf("the list by %q is out of order", sort)
			}
			if sort != "" && sort != "added" {
				continue
			}
			// The numbers beside the list, and each month on its own.
			months, err := repository.Months(t.Context(), userID, photolist.Selection{}, sort)
			if err != nil {
				t.Fatal(err)
			}
			groups := map[string][]photolist.Photo{}
			for _, photo := range list {
				month := taken(photo)
				if sort == "added" {
					month = photo.Added.UTC().Format(time.RFC3339)
				}
				month = cmp.Or(month, "none   ")[:7]
				groups[strings.TrimSpace(month)] = append(groups[strings.TrimSpace(month)], photo)
			}
			if months.Undated.Photos > 0 {
				months.Months = append(months.Months, photolist.Month{Month: "none", Photos: months.Undated.Photos, Width: months.Undated.Width})
			}
			if len(months.Months) != len(groups) {
				t.Errorf("%d months, want %d", len(months.Months), len(groups))
			}
			for _, month := range months.Months {
				group, width, days := groups[month.Month], 0.0, map[string]bool{}
				for _, photo := range group {
					width += min(2.5, max(0.5, float64(photo.Width)/float64(photo.Height)))
					if sort == "added" {
						days[photo.Added.UTC().Format(time.DateOnly)] = true
					} else if photo.Taken != nil {
						days[(*photo.Taken)[:10]] = true
					}
				}
				if month.Photos != len(group) || month.Days != len(days) || math.Abs(month.Width-width) > 0.001 {
					t.Errorf("month %+v by %q, want %d photos on %d days with %f", month, sort, len(group), len(days), width)
				}
				if part := walk(t, library.Pool, userID, photolist.Query{Sort: sort, Month: month.Month, Limit: 7}); !slices.Equal(ids(part), ids(group)) {
					t.Errorf("%d photos in %s by %q, want %d", len(part), month.Month, sort, len(group))
				}
			}
		}
	}
}

func TestEveryConditionFindsWhatItSays(t *testing.T) {
	library := testlibrary.New(t, 3000)
	// Ben, who sees the first two libraries.
	userID := testlibrary.ID("person", 2)
	album, tag := testlibrary.ID("album", 3), testlibrary.ID("tag of library 1", 1)
	var phone, archive string
	if err := library.Pool.QueryRow(t.Context(), `
		SELECT max(folder_id::text) FILTER (WHERE path = '/photos/library-1/Phone/Camera'), max(folder_id::text) FILTER (WHERE path = '/photos/library-1/Archive')
		FROM carlina.source_folders`).Scan(&phone, &archive); err != nil {
		t.Fatal(err)
	}
	const (
		shown   = `(SELECT taken_at FROM carlina.listed_photos WHERE asset_id = asset.asset_id AND taken_from <> 'import')`
		mine    = `(SELECT %s FROM carlina.asset_preference_states WHERE asset_id = asset.asset_id AND scope_user_id = $1::uuid)`
		point   = `(SELECT %s(point) FROM carlina.asset_locations WHERE revision_id = revision.revision_id)`
		tags    = `asset.asset_id IN (SELECT asset_id FROM carlina.photo_tags JOIN carlina.active_tags AS tag ON tag.node_id = tag_id WHERE %s)`
		caption = `COALESCE((SELECT caption FROM carlina.photo_corrections WHERE asset_id = asset.asset_id),
			(SELECT text FROM carlina.photo_descriptions WHERE revision_id = revision.revision_id), '')`
	)
	name := `lower(revision.source_filename)`
	all := 0
	for _, test := range []struct{ selection, condition string }{
		{``, "TRUE"},
		{`{"all":[]}`, "TRUE"},
		{`{"any":[]}`, "FALSE"},
		{`{"library":"` + testlibrary.ID("library", 2) + `"}`, `asset.library_id = '` + testlibrary.ID("library", 2) + `'`},
		{`{"source":"` + testlibrary.ID("source", 2) + `"}`, `file.source_binding_id = '` + testlibrary.ID("source", 2) + `'`},
		{`{"source":"gallery"}`, "file.source_object_id IS NULL"},
		{`{"source":"nextcloud"}`, "file.source_grant_id IS NOT NULL"},
		{`{"source":"server"}`, "file.source_object_id IS NOT NULL AND file.source_grant_id IS NULL"},
		{`{"folder":"` + phone + `"}`, `file.folder_id = '` + phone + `'`},
		{`{"folder":"` + archive + `"}`, "FALSE"},
		{`{"folder":"` + archive + `","subfolders":true}`, `file.path LIKE '/photos/library-1/Archive/%'`},
		{`{"album":"` + album + `"}`, `asset.asset_id IN (SELECT asset_id FROM carlina.album_photos WHERE album_id = '` + album + `')`},
		{`{"not":{"album":"` + album + `"}}`, `asset.asset_id NOT IN (SELECT asset_id FROM carlina.album_photos WHERE album_id = '` + album + `')`},
		// The other library has a tag of the same name.
		{`{"tag":"` + tag + `"}`, fmt.Sprintf(tags, "label = 'Tag 1'")},
		{`{"tag":"` + tag + `","below":true}`, fmt.Sprintf(tags, "ancestors || node_id && ARRAY(SELECT node_id FROM carlina.active_tags WHERE label = 'Tag 1')")},
		{`{"tag":"` + tag + `","from":"people"}`, fmt.Sprintf(tags, "label = 'Tag 1'")},
		{`{"tag":"` + tag + `","from":"ai"}`, "FALSE"},
		{`{"taken":"2019"}`, "EXTRACT(year FROM " + shown + ") = 2019"},
		{`{"taken":"2019-07"}`, "to_char(" + shown + ", 'YYYY-MM') = '2019-07'"},
		{`{"taken":"2019-winter"}`, "to_char(" + shown + ", 'YYYY-MM') IN ('2019-12', '2020-01', '2020-02')"},
		{`{"taken":{"from":"2019-07-03T12:00:00","before":"2021-01-01"}}`, shown + " >= '2019-07-03 12:00' AND " + shown + " < '2021-01-01'"},
		{`{"taken":{"before":"2005-01-01"}}`, shown + " < '2005-01-01'"},
		{`{"not":{"taken":{"from":"1900-01-01"}}}`, shown + " IS NULL"},
		{`{"added":{"from":"2000-01-01"}}`, "TRUE"},
		{`{"added":"2001"}`, "FALSE"},
		{`{"corrected":true}`, "asset.asset_id IN (SELECT asset_id FROM carlina.capture_date_correction_states)"},
		{`{"corrected":false}`, "asset.asset_id NOT IN (SELECT asset_id FROM carlina.capture_date_correction_states)"},
		{`{"located":true}`, fmt.Sprintf(point, "ST_X") + " IS NOT NULL"},
		{`{"located":false}`, fmt.Sprintf(point, "ST_X") + " IS NULL"},
		{`{"place":{"west":15,"south":50,"east":18,"north":53}}`, fmt.Sprintf(point, "ST_X") + " BETWEEN 15 AND 18 AND " + fmt.Sprintf(point, "ST_Y") + " BETWEEN 50 AND 53"},
		{`{"place":{"west":20,"south":50,"east":15,"north":53}}`, fmt.Sprintf(point, "ST_X") + " NOT BETWEEN 15 AND 20 AND " + fmt.Sprintf(point, "ST_Y") + " BETWEEN 50 AND 53"},
		{`{"camera":"iphone 13"}`, "details.camera_model = 'iPhone 13'"},
		{`{"camera":"Canon EOS R6"}`, "details.camera_model = 'EOS R6'"},
		{`{"camera":"canon"}`, "details.camera_make = 'Canon'"},
		{`{"has":"date"}`, shown + " IS NOT NULL"},
		{`{"has":"place"}`, fmt.Sprintf(point, "ST_X") + " IS NOT NULL"},
		{`{"has":"camera"}`, "details.camera_model IS NOT NULL"},
		{`{"has":"tag"}`, `asset.asset_id IN (SELECT asset_id FROM carlina.photo_tags)`},
		{`{"has":"text"}`, "asset.asset_id IN (SELECT asset_id FROM carlina.photo_corrections WHERE text <> '')"},
		{`{"type":"raw"}`, "revision.source_filename LIKE '%.cr2'"},
		{`{"type":"jpeg"}`, "revision.source_filename LIKE '%.jpg'"},
		{`{"uploader":"` + userID + `"}`, "file.source_grant_id IS NOT NULL"},
		{`{"favourite":"mine"}`, fmt.Sprintf(mine, "favorite")},
		{`{"rating":{"min":2}}`, "COALESCE(" + fmt.Sprintf(mine, "rating") + ", details.rating) >= 2"},
		{`{"name":"IMG_2019"}`, name + ` LIKE 'img\_2019%'`},
		{`{"name":"cr2 dsc"}`, name + " LIKE 'dsc%cr2'"},
		{`{"words":"garden red"}`, caption + " = 'A red garden' OR " + caption + " LIKE '% red %' AND file.path LIKE '% Garden %/%'"},
		{`{"words":"\"red garden\""}`, caption + " = 'A red garden'"},
		{`{"words":"garden cr2"}`, "(file.path LIKE '% Garden %/%' OR " + caption + " LIKE '%garden') AND " + name + " LIKE '%cr2'"},
		{`{"words":"\"our garden\""}`, caption + " = 'Our garden'"},
		{`{"words":"welcome lighthouse"}`, "asset.asset_id IN (SELECT asset_id FROM carlina.photo_corrections WHERE text = 'Welcome' AND landmarks = 'Old lighthouse')"},
		{`{"words":"archive"}`, "file.path LIKE '%/Archive/%'"},
		{`{"described":{"model":"example-large"}}`, `revision.revision_id IN (SELECT revision_id FROM carlina.photo_descriptions WHERE model = 'example-large')`},
		{`{"words":"\"tag 7\""}`, fmt.Sprintf(tags, "label LIKE 'Tag 7%'")},
		{`{"photos":["` + testlibrary.ID("photo", 1) + `","` + testlibrary.ID("photo", 2999) + `"]}`, `asset.asset_id = '` + testlibrary.ID("photo", 1) + `'`},
		{`{"any":[{"rating":{"min":5}},{"all":[{"album":"` + album + `"},{"not":{"type":"jpg"}}]}]}`,
			"COALESCE(" + fmt.Sprintf(mine, "rating") + `, details.rating) = 5 OR revision.source_filename NOT LIKE '%.jpg' AND asset.asset_id IN (SELECT asset_id FROM carlina.album_photos WHERE album_id = '` + album + `')`},
	} {
		want := visible(t, library.Pool, userID, test.condition)
		if len(want) == 0 && test.condition != "FALSE" {
			t.Errorf("%s: the library has no example", test.selection)
		}
		list := walk(t, library.Pool, userID, photolist.Query{Selection: selection(t, test.selection), Limit: 211})
		if got := sorted(ids(list)); !slices.Equal(got, want) {
			t.Errorf("%s: %d photos, want %d", test.selection, len(got), len(want))
		}
		months, err := photolist.New(library.Pool).Months(t.Context(), userID, selection(t, test.selection), "")
		total := months.Undated.Photos
		for _, month := range months.Months {
			total += month.Photos
		}
		if err != nil || total != len(want) || months.Missing != nil {
			t.Errorf("%s: %d photos in all months, %v, want %d", test.selection, total, err, len(want))
		}
		if test.selection == "" {
			all = len(want)
			continue
		}
		// What a condition does not know about a photo must not hide it from the opposite.
		months, err = photolist.New(library.Pool).Months(t.Context(), userID, selection(t, `{"not":`+test.selection+`}`), "")
		total = months.Undated.Photos
		for _, month := range months.Months {
			total += month.Photos
		}
		if err != nil || total != all-len(want) {
			t.Errorf("not %s: %d photos in all months, %v, want %d", test.selection, total, err, all-len(want))
		}
	}
	// A photo shows the stars that the condition looks at.
	for _, photo := range walk(t, library.Pool, userID, photolist.Query{Selection: selection(t, `{"rating":{"min":2}}`), Limit: 500}) {
		if photo.Rating < 2 {
			t.Fatalf("a photo with %d stars is among those with 2", photo.Rating)
		}
	}
}

// What is gone and what somebody may not see look the same.
func TestASelectionNamesWhatIsMissing(t *testing.T) {
	library := testlibrary.New(t, 1000)
	david := testlibrary.ID("person", 4) // sees only the first library
	hidden := testlibrary.ID("nothing", 1)
	var folder string
	if err := library.Pool.QueryRow(t.Context(), `
		SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid LIMIT 1`, testlibrary.ID("source", 5)).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	for kind, foreign := range map[string]string{
		"library": testlibrary.ID("library", 2), "source": testlibrary.ID("source", 5), "folder": folder, "tag": testlibrary.ID("tag of library 2", 1), "album": hidden,
	} {
		for _, id := range []string{foreign, hidden} {
			text := fmt.Sprintf(`{%q:%q}`, kind, id)
			page, err := photolist.New(library.Pool).Page(t.Context(), david, photolist.Query{Selection: selection(t, text), Limit: 10})
			if err != nil || len(page.Photos) != 0 || len(page.Missing) != 1 || page.Missing[0][kind] != id {
				t.Errorf("%s: %d photos, missing %v, %v", text, len(page.Photos), page.Missing, err)
			}
		}
	}
	// Without this, "not" a camera with a wrong name would quietly mean all photos.
	for _, text := range []string{`{"camera":"Nokia 3310"}`, `{"not":{"camera":"Nokia 3310"}}`} {
		page, err := photolist.New(library.Pool).Page(t.Context(), david, photolist.Query{Selection: selection(t, text), Limit: 10})
		if err != nil || len(page.Missing) != 1 || page.Missing[0]["camera"] != "Nokia 3310" {
			t.Errorf("%s: missing %v, %v", text, page.Missing, err)
		}
		if chosen, err := photolist.New(library.Pool).Selected(t.Context(), david, text); err == nil {
			t.Errorf("%s: %d photos could be changed", text, len(chosen))
		}
	}
}

func TestOnlySomebodyWhoMayLeaveAFolderOutLearnsItsSource(t *testing.T) {
	library := testlibrary.New(t, 2000)
	repository := photolist.New(library.Pool)
	if _, err := library.Pool.Exec(t.Context(), `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, testlibrary.ID("person", 1)); err != nil {
		t.Fatal(err)
	}
	// An administrator decides about folders on the server, and everybody about their own Nextcloud.
	for person, sources := range map[int][]int{1: {1, 5}, 2: {2, 4}, 3: nil, 4: nil, 5: nil} {
		userID := testlibrary.ID("person", person)
		folders, err := repository.Folders(t.Context(), userID)
		if err != nil || len(folders) == 0 {
			t.Fatalf("person %d: %+v, %v", person, folders, err)
		}
		var got, want []string
		for _, top := range folders {
			folder, err := repository.Folder(t.Context(), userID, top.ID)
			if err != nil {
				t.Fatal(err)
			}
			if folder.Source != "" {
				got = append(got, folder.Source)
			}
		}
		for _, source := range sources {
			want = append(want, testlibrary.ID("source", source))
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("person %d may leave out folders of %v, want %v", person, got, want)
		}
	}

	// Without a password that Nextcloud takes, the photos stay, and nobody can choose folders.
	person, sourceID := testlibrary.ID("person", 2), testlibrary.ID("source", 2)
	var top string
	if err := library.Pool.QueryRow(t.Context(), `
		WITH signed_out AS (
			UPDATE carlina.connector_accounts AS account SET state = 'reauthorization_required'
			FROM carlina.source_grants AS source_grant WHERE source_grant.connector_account_id = account.connector_account_id AND source_grant.source_grant_id = $1::uuid
		)
		SELECT folder_id::text FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, sourceID).Scan(&top); err != nil {
		t.Fatal(err)
	}
	if folder, err := repository.Folder(t.Context(), person, top); err != nil || folder.Source != "" {
		t.Errorf("signed out of Nextcloud: %+v, %v", folder, err)
	}
}

func TestFoldersCountWhatAPersonSees(t *testing.T) {
	library := testlibrary.New(t, 2000)
	repository := photolist.New(library.Pool)
	type known struct{ parent, name, source string }
	folders := map[string]known{}
	inFolder := map[string]string{}
	var id, photo string
	var folder known
	rows, _ := library.Pool.Query(t.Context(), `
		SELECT folder_id::text, COALESCE(parent_id::text, ''), regexp_replace(path, '.*/', ''), source_binding_id::text FROM carlina.source_folders`)
	if _, err := pgx.ForEachRow(rows, []any{&id, &folder.parent, &folder.name, &folder.source}, func() error { folders[id] = folder; return nil }); err != nil {
		t.Fatal(err)
	}
	rows, _ = library.Pool.Query(t.Context(), `
		SELECT asset_id::text, folder_id::text FROM carlina.source_assets JOIN carlina.source_objects USING (source_object_id)`)
	if _, err := pgx.ForEachRow(rows, []any{&photo, &id}, func() error { inFolder[photo] = id; return nil }); err != nil {
		t.Fatal(err)
	}
	for _, person := range []int{2, 4} {
		userID := testlibrary.ID("person", person)
		direct, below := map[string]int{}, map[string]int{}
		for _, photo := range visible(t, library.Pool, userID, "file.source_object_id IS NOT NULL") {
			direct[inFolder[photo]]++
			for id := inFolder[photo]; id != ""; id = folders[id].parent {
				below[id]++
			}
		}
		if len(direct) == 0 || len(below) == len(folders) {
			t.Fatalf("person %d sees photos in %d folders, and %d of all %d", person, len(direct), len(below), len(folders))
		}
		check := func(found []photolist.Subfolder, parent string) {
			t.Helper()
			names := []string{}
			for _, folder := range found {
				if folder.Photos == 0 || folder.Photos != below[folder.ID] || folder.Name != folders[folder.ID].name || folders[folder.ID].parent != parent {
					t.Errorf("person %d, in %q: %+v, want %d photos and %+v", person, parent, folder, below[folder.ID], folders[folder.ID])
				}
				// Nobody learns of folders in it that they do not see.
				if inside := below[folder.ID] > direct[folder.ID]; folder.HasFolders != inside {
					t.Errorf("person %d: %+v has folders: %t, want %t", person, folder, folder.HasFolders, inside)
				}
				names = append(names, strings.ToLower(folder.Name))
			}
			want := 0
			for id, count := range below {
				if count > 0 && folders[id].parent == parent {
					want++
				}
			}
			if len(found) != want || parent != "" && !slices.IsSorted(names) {
				t.Errorf("person %d, in %q: %d folders %v, want %d", person, parent, len(found), names, want)
			}
		}
		sources, err := repository.Folders(t.Context(), userID)
		if err != nil {
			t.Fatal(err)
		}
		tops := []photolist.Subfolder{}
		for _, source := range sources {
			tops = append(tops, source.Subfolder)
		}
		check(tops, "")
		for id := range folders {
			got, err := repository.Folder(t.Context(), userID, id)
			if below[id] == 0 {
				if !errors.Is(err, photolist.ErrNotFound) {
					t.Errorf("person %d sees the folder %+v, %v", person, got, err)
				}
				continue
			}
			if err != nil || got.ID != id || got.Name != folders[id].name || got.Photos != direct[id] {
				t.Errorf("person %d: %+v, %v, want %+v with %d photos", person, got, err, folders[id], direct[id])
			}
			check(got.Folders, id)
			parent := folders[id].parent
			for _, above := range slices.Backward(got.Path) {
				if above.ID != parent || above.Name != folders[parent].name {
					t.Errorf("person %d: %+v is above %s, want %s", person, above, id, parent)
				}
				parent = folders[parent].parent
			}
			if parent != "" {
				t.Errorf("person %d: the path %+v of %s does not begin at the top", person, got.Path, id)
			}
		}
	}
	for _, id := range []string{"", "folder", testlibrary.ID("nothing", 1)} {
		if _, err := repository.Folder(t.Context(), testlibrary.ID("person", 2), id); !errors.Is(err, photolist.ErrNotFound) {
			t.Errorf("folder %q: %v", id, err)
		}
	}
}

// The list of photos is behind here: nobody has told it about the change.
func TestAStaleListShowsNothingThatIsNotAllowed(t *testing.T) {
	const trash = `SET LOCAL session_replication_role = replica;
		UPDATE carlina.assets SET state = 'trashed', trashed_at = now() WHERE asset_id = '{photo}'`
	for _, test := range []struct {
		name, change string
		// counted says that the numbers of the months cannot know it either. They
		// follow with the list, in the transaction of the change.
		counted bool
	}{
		{"the person has left", `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = '{viewer}'`, false},
		{"the person is disabled", `UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE user_id = '{viewer}'`, false},
		{"the owner of the source has left", `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = '{owner}'`, false},
		{"the owner of the source may only look", `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = '{owner}'`, false},
		{"the source is disconnected", `UPDATE carlina.source_bindings SET state = 'revoked'`, false},
		{"the photo is in the trash", trash, true},
		{"the file is not chosen any more", `UPDATE carlina.source_selection_decisions SET action = 'exclude'`, true},
		{"the file is gone", `UPDATE carlina.source_objects SET state = 'missing', missing_at = now()`, true},
		{"the file is being moved", `SET LOCAL session_replication_role = replica; UPDATE carlina.source_objects SET mutation_state = 'trashed'`, true},
		{"the copy of the file is gone", `UPDATE carlina.blobs SET state = 'orphaned'`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool, gallery := openGallery(t)
			ctx := t.Context()
			photo := gallery.AddFolderPhoto(t, testsupport.Original{Name: "secret.jpg", SHA256: strings.Repeat("a", 64)})
			viewer := gallery.AddMember(t, "viewer", "viewer")
			testsupport.Exec(t, pool, `
				WITH folder AS (
					INSERT INTO carlina.source_folders (source_binding_id, external_id, path)
					SELECT source_binding_id, 'folder', '/photos/ada/Secret' FROM carlina.source_bindings RETURNING folder_id
				)
				UPDATE carlina.source_objects SET folder_id = folder.folder_id FROM folder`)
			repository := photolist.New(pool)
			folders, err := repository.Folders(ctx, viewer)
			if err != nil || len(folders) != 1 || folders[0].Name != "Secret" || folders[0].Photos != 1 {
				t.Fatalf("folders %+v, %v", folders, err)
			}
			if folder, err := repository.Folder(ctx, viewer, folders[0].ID); err != nil || folder.Name != "Secret" || folder.Photos != 1 {
				t.Fatalf("folder %+v, %v", folder, err)
			}
			read := func() (page photolist.Page, counted int) {
				t.Helper()
				page, err := repository.Page(ctx, viewer, photolist.Query{Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				months, err := repository.Months(ctx, viewer, photolist.Selection{}, "")
				if err != nil {
					t.Fatal(err)
				}
				for _, month := range months.Months {
					counted += month.Photos
				}
				return page, counted + months.Undated.Photos
			}
			if details, err := repository.Details(ctx, viewer, photo.AssetID); err != nil || details.File.Source != "Secret" {
				t.Fatalf("details %+v, %v", details, err)
			}
			if page, counted := read(); len(page.Photos) != 1 || page.Photos[0].ID != photo.AssetID || counted != 1 {
				t.Fatalf("%+v, %d counted at first", page, counted)
			}
			change := strings.NewReplacer("{photo}", photo.AssetID, "{viewer}", viewer, "{owner}", gallery.UserID).Replace(test.change)
			if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				_, err := tx.Conn().PgConn().Exec(ctx, change).ReadAll()
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if behind, err := photos.Differences(ctx, pool); err != nil || (len(behind) == 1) != test.counted {
				t.Fatalf("the list is behind about %d photos, %v", len(behind), err)
			}
			page, counted := read()
			if len(page.Photos) != 0 || page.Next != nil || page.Previous != nil {
				t.Errorf("shown: %+v", page)
			}
			if details, err := repository.Details(ctx, viewer, photo.AssetID); !errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("details: %+v, %v", details, err)
			}
			if test.counted != (counted == 1) {
				t.Errorf("%d counted", counted)
			}
			if folders, err := repository.Folders(ctx, viewer); err != nil || len(folders) != 0 {
				t.Errorf("folders %+v, %v", folders, err)
			}
			if folder, err := repository.Folder(ctx, viewer, folders[0].ID); !errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("folder %+v, %v", folder, err)
			}
			if _, err := photos.Repair(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if _, counted := read(); counted != 0 {
				t.Errorf("%d counted when the list is right", counted)
			}
		})
	}
}

// Photos that may not be shown leave no gap in a page, and no trace in its places.
func TestAStaleListStillFillsItsPages(t *testing.T) {
	pool, gallery := openGallery(t)
	added := map[string]string{}
	for _, name := range []string{"a.jpg", "b.jpg", "hidden-1.jpg", "hidden-2.jpg", "hidden-3.jpg", "z.jpg"} {
		added[name] = gallery.AddPhoto(t, testsupport.Original{Name: name}).AssetID
	}
	if _, err := pool.Exec(t.Context(), `
		UPDATE carlina.blobs SET state = 'orphaned' WHERE blob_id IN (SELECT blob_id FROM carlina.asset_revisions WHERE source_filename LIKE 'hidden%')`); err != nil {
		t.Fatal(err)
	}
	repository := photolist.New(pool)
	page, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Sort: "name", Limit: 2})
	if err != nil || !slices.Equal(ids(page.Photos), []string{added["a.jpg"], added["b.jpg"]}) || page.Next == nil {
		t.Fatalf("%+v, %v", page, err)
	}
	if place, _ := base64.RawURLEncoding.DecodeString(*page.Next); strings.Contains(string(place), "hidden") {
		t.Errorf("the next page begins at %s", place)
	}
	page, err = repository.Page(t.Context(), gallery.UserID, photolist.Query{Sort: "name", Limit: 2, After: *page.Next})
	if err != nil || !slices.Equal(ids(page.Photos), []string{added["z.jpg"]}) || page.Next != nil {
		t.Fatalf("%+v, %v", page, err)
	}
	if _, err := photos.Repair(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
}

func TestPhotosArriveWhileSomebodyScrolls(t *testing.T) {
	pool, gallery := openGallery(t)
	ctx := t.Context()
	taken := func(photo testsupport.Photo, day int) {
		testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = timestamp '2024-01-01' + $2 * interval '1 day' WHERE asset_id = $1::uuid`, photo.AssetID, day)
	}
	want := []string{}
	for index := range 12 {
		photo := gallery.AddPhoto(t, testsupport.Original{})
		taken(photo, index/2*10) // two at each moment
		want = append(want, photo.AssetID)
	}
	query := photolist.Query{Limit: 3}
	seen := []string{}
	for round := 0; ; round++ {
		page, err := photolist.New(pool).Page(ctx, gallery.UserID, query)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, ids(page.Photos)...)
		if page.Next == nil {
			break
		}
		query.After = *page.Next
		for _, day := range []int{100, round * 13} {
			taken(gallery.AddPhoto(t, testsupport.Original{}), day)
		}
	}
	for _, id := range want {
		if count := len(slices.DeleteFunc(slices.Clone(seen), func(other string) bool { return other != id })); count != 1 {
			t.Errorf("a photo that was there all the time came %d times", count)
		}
	}
}

// Trying out boxes must not find a place that somebody may only know roughly.
func TestAPlaceIsOnlyAsExactAsThePersonMayKnow(t *testing.T) {
	pool, gallery := openGallery(t)
	gallery.AddPhoto(t, testsupport.Original{})
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point)
		SELECT revision_id, asset_id, library_id, 'exif', 'exif.v1', ST_SetSRID(ST_MakePoint(18.8001, 54.6001), 4326) FROM carlina.asset_revisions`)
	var longitude, latitude float64
	if err := pool.QueryRow(t.Context(), `
		SELECT ST_X(middle), ST_Y(middle) FROM (SELECT ST_Centroid(ST_GeomFromGeoHash(ST_GeoHash(point, 5))) AS middle FROM carlina.asset_locations) AS area`,
	).Scan(&longitude, &latitude); err != nil {
		t.Fatal(err)
	}
	around := func(longitude, latitude float64) []string {
		return []string{
			fmt.Sprintf(`{"place":{"west":%f,"south":%f,"east":%f,"north":%f}}`, longitude-0.001, latitude-0.001, longitude+0.001, latitude+0.001),
			fmt.Sprintf(`{"place":{"latitude":%f,"longitude":%f,"radius_km":0.1}}`, latitude, longitude),
		}
	}
	found := func(text string) bool {
		page, err := photolist.New(pool).Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Photos) == 1
	}
	for _, test := range []struct {
		person, photo           string
		house, middle, anywhere bool
	}{
		{"exact", "exact", true, false, true},
		{"coarse", "exact", false, true, true},
		{"exact", "coarse", false, true, true},
		{"hidden", "exact", false, false, false},
		{"exact", "hidden", false, false, false},
	} {
		testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET location_precision = $1`, test.person)
		testsupport.Exec(t, pool, `UPDATE carlina.asset_locations SET release_policy = $1`, test.photo)
		for _, text := range around(18.8001, 54.6001) {
			if found(text) != test.house {
				t.Errorf("person %s, photo %s: %s finds the house: %v", test.person, test.photo, text, !test.house)
			}
		}
		for _, text := range around(longitude, latitude) {
			if found(text) != test.middle {
				t.Errorf("person %s, photo %s: %s finds the middle: %v", test.person, test.photo, text, !test.middle)
			}
		}
		if found(`{"located":true}`) != test.anywhere || found(`{"located":false}`) == test.anywhere {
			t.Errorf("person %s, photo %s: has a place: %v", test.person, test.photo, !test.anywhere)
		}
	}
}

func TestWhatAListSaysAboutAPhoto(t *testing.T) {
	pool, gallery := openGallery(t)
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "IMG_1.jpg", Width: 4000, Height: 3000})
	small := gallery.AddPreview(t, photo, "small")
	testsupport.Exec(t, pool, `UPDATE carlina.assets SET created_at = '2026-12-27T10:00:00Z'`)
	read := func() string {
		page, err := photolist.New(pool).Page(t.Context(), gallery.UserID, photolist.Query{Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		text, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	want := `{"photos":[{"id":"` + photo.AssetID + `","version":"` + photo.RevisionID + `","library":"` + gallery.LibraryID + `","name":"IMG_1.jpg","kind":"photo",` +
		`"width":4000,"height":3000,"taken":%s,"offset":%s,"day_only":%t,"added":"2026-12-27T10:00:00Z","favourite":false,` +
		`"previews":{"small":{"id":"` + small + `","width":768,"height":512}}}],"next":null,"previous":null}`
	if got := read(); got != fmt.Sprintf(want, "null", "null", false) {
		t.Errorf("without a date: %s", got)
	}
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET name_date = '2024-07-19', name_date_is_day = TRUE`)
	if got := read(); got != fmt.Sprintf(want, `"2024-07-19T00:00:00"`, "null", true) {
		t.Errorf("with a day: %s", got)
	}
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = '2024-07-19T14:03:00', captured_offset_minutes = 120`)
	if got := read(); got != fmt.Sprintf(want, `"2024-07-19T14:03:00"`, "120", false) {
		t.Errorf("with a time: %s", got)
	}
}
