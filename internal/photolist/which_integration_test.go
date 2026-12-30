//go:build integration

package photolist_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestASummaryIsWhatThePhotosHaveInCommon(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := photolist.New(pool)
	var ids []string
	for number := range 4 {
		ids = append(ids, gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(number, ".jpg"), Bytes: 1000}).AssetID)
	}
	other := testsupport.NewGallery(t, pool, "other")
	foreign := other.AddPhoto(t, testsupport.Original{Name: "foreign.jpg", Bytes: 5000}).AssetID
	ben := gallery.AddMember(t, "ben", "contributor")
	var dog string
	if err := pool.QueryRow(t.Context(), `SELECT md5('Dog')::uuid::text`).Scan(&dog); err != nil {
		t.Fatal(err)
	}
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors)
		VALUES (md5('Sea')::uuid, $1::uuid, '{Sea}', '{}'), (md5('Dog')::uuid, $1::uuid, '{Animal,Dog}', ARRAY[md5('Animal')::uuid])`, gallery.LibraryID)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id)
		SELECT asset.current_revision_id, keyword.keyword_id, asset.library_id FROM carlina.assets AS asset, carlina.file_keywords AS keyword
		WHERE asset.asset_id = $1::uuid OR asset.asset_id = $2::uuid AND keyword.path = '{Sea}'`, ids[0], ids[1])
	testsupport.Exec(t, pool, `INSERT INTO carlina.photo_tags SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now`)
	for name, private := range map[string]bool{"Ours": false, "Mine": true} {
		testsupport.Exec(t, pool, `
			WITH album AS (INSERT INTO carlina.albums (library_id, created_by, private, name) VALUES ($1::uuid, $2::uuid, $3, $4) RETURNING album_id)
			INSERT INTO carlina.album_photos (album_id, asset_id, position) SELECT album_id, $5::uuid, 1 FROM album`,
			gallery.LibraryID, gallery.UserID, private, name, ids[2])
	}

	summary := func(userID string, which photolist.Which) string {
		t.Helper()
		summary, err := repository.Summary(t.Context(), userID, which)
		if err != nil {
			return err.Error()
		}
		text := fmt.Sprintf("%d photos, %d bytes", summary.Photos, summary.Bytes)
		for _, given := range slices.Concat(summary.Tags, summary.Albums) {
			text += fmt.Sprintf(", %s %d", given.Name, given.Photos)
		}
		return text
	}
	selected := func(text string, expected int) photolist.Which {
		return photolist.Which{Selection: json.RawMessage(text), Expected: &expected}
	}
	trashed := gallery.AddPhoto(t, testsupport.Original{Name: "trashed.jpg", Bytes: 300}).AssetID
	gallery.SetTrashed(t, trashed, true)
	many := []string{trashed}
	for number := range 9_999 {
		many = append(many, fmt.Sprintf("00000000-0000-4000-8000-%012d", number))
	}
	for _, test := range []struct {
		userID string
		which  photolist.Which
		want   string
	}{
		{gallery.UserID, photolist.Which{Photos: append([]string{foreign, ids[0]}, ids...)}, "4 photos, 4000 bytes, Sea 2, Dog 1, Mine 1, Ours 1"},
		{ben, photolist.Which{Photos: ids}, "4 photos, 4000 bytes, Sea 2, Dog 1, Ours 1"},
		{other.UserID, photolist.Which{Photos: ids}, "0 photos, 0 bytes"},
		{gallery.UserID, photolist.Which{Photos: many}, "1 photos, 300 bytes"},
		{gallery.UserID, selected(`{"tag":"`+dog+`"}`, 1), "1 photos, 1000 bytes, Dog 1, Sea 1"},
		{gallery.UserID, selected(`{"all":[]}`, 3), photolist.OtherNumber(4).Error()},
		{gallery.UserID, photolist.Which{Selection: json.RawMessage(`{"all":[{"tag":"` + dog + `"},{"photos":["` + ids[0] + `","` + ids[1] + `"]}]}`)}, "1 photos, 1000 bytes, Dog 1, Sea 1"},
	} {
		if got := summary(test.userID, test.which); got != test.want {
			t.Errorf("%+v: %s, want %s", test.which, got, test.want)
		}
	}
	for _, test := range []struct {
		userID string
		photos []string
		within string
		want   []string
	}{
		{gallery.UserID, append([]string{foreign, trashed}, ids...), "", ids},
		{gallery.UserID, ids[1:], `{"any":[{"tag":"` + dog + `"},{"name":"2"}]}`, ids[2:3]},
		{gallery.UserID, append(many[:9_999:9_999], ids[0]), `{"trashed":true}`, []string{trashed}},
		{other.UserID, ids, `{"all":[]}`, []string{}},
	} {
		got, err := repository.Within(t.Context(), test.userID, photolist.Which{Photos: test.photos, Selection: json.RawMessage(test.within)})
		if slices.Sort(got); err != nil || !slices.Equal(got, slices.Sorted(slices.Values(test.want))) {
			t.Errorf("%d photos within %s: %v, %v, want %v", len(test.photos), test.within, got, err, test.want)
		}
	}
	for _, which := range []photolist.Which{{}, {Photos: []string{"a"}}, {Photos: ids, Selection: json.RawMessage(`{"colour":"red"}`)}} {
		if _, err := repository.Within(t.Context(), gallery.UserID, which); err == nil {
			t.Errorf("%d photos within %s are accepted", len(which.Photos), which.Selection)
		}
	}
	for _, which := range []photolist.Which{
		{}, {Photos: []string{"a"}}, {Selection: json.RawMessage(`{"all":[]}`)}, selected(`{"colour":"red"}`, 1), {Photos: ids, Selection: json.RawMessage(`{"all":[]}`)},
		{Photos: make([]string, 10_001)},
	} {
		if _, err := repository.Choose(t.Context(), gallery.UserID, which); err == nil {
			t.Errorf("%d photos and %s are accepted", len(which.Photos), which.Selection)
		} else if _, explained := errors.AsType[photolist.InputError](err); !explained {
			t.Errorf("nobody can read %q", err)
		}
	}
	if chosen, err := repository.Choose(t.Context(), ben, selected(`{"not":{"name":"0"}}`, 3)); err != nil || len(chosen) != 3 || slices.Contains(chosen, ids[0]) {
		t.Errorf("chosen %v, %v", chosen, err)
	}
}
