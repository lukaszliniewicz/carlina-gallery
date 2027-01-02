//go:build integration

package photolist_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestWhatAPhotoHas(t *testing.T) {
	pool, gallery := openGallery(t)
	viewer := gallery.AddMember(t, "viewer", "viewer")
	photos := make([]testsupport.Photo, 6)
	for index := range photos {
		photos[index] = gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprintf("%d.jpg", index)})
	}
	for index, file := range map[int][2]string{0: {"", "Written by another program"}, 1: {"Only a title", ""}, 2: {"", "Somebody has removed it"}, 3: {"", ""}} {
		testsupport.Exec(t, pool, `
			INSERT INTO carlina.photo_details (revision_id, library_id, title, description) VALUES ($1::uuid, $2::uuid, NULLIF($3, ''), NULLIF($4, ''))
			ON CONFLICT (revision_id) DO UPDATE SET title = EXCLUDED.title, description = EXCLUDED.description`,
			photos[index].RevisionID, gallery.LibraryID, file[0], file[1])
	}
	for index, said := range map[int][2]string{2: {"", ""}, 4: {"By a person", "On a sign"}} {
		testsupport.Exec(t, pool, `INSERT INTO carlina.photo_corrections (asset_id, caption, text, changed_by) VALUES ($1::uuid, $2, $3, $4::uuid)`, photos[index].AssetID, said[0], said[1], gallery.UserID)
	}
	for index, seen := range map[int][2]string{1: {"text", "A menu"}, 2: {"text", "Wrong"}, 3: {"text", ""}, 5: {"caption", "What a model says"}} {
		testsupport.Exec(t, pool, `
			INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, shown, text, model) VALUES ($1::uuid, $2::uuid, $3, TRUE, $4, 'example')`,
			photos[index].AssetID, photos[index].RevisionID, seen[0], seen[1])
	}
	for name, album := range map[string]struct {
		private bool
		photo   int
	}{"Everybody's": {false, 1}, "Mine": {true, 2}} {
		testsupport.Exec(t, pool, `
			WITH album AS (INSERT INTO carlina.albums (library_id, created_by, private, name) VALUES ($1::uuid, $2::uuid, $3, $4) RETURNING album_id)
			INSERT INTO carlina.album_photos (album_id, asset_id, position) SELECT album_id, $5::uuid, 1 FROM album`,
			gallery.LibraryID, gallery.UserID, album.private, name, photos[album.photo].AssetID)
	}

	// The search for words finds the captions of files too, but not the one that somebody has removed.
	for words, want := range map[string]string{"another program": "0", "TITLE": "1", "removed": "", "written sign": "", "sign": "4"} {
		var found []string
		for _, photo := range walk(t, pool, viewer, photolist.Query{Selection: selection(t, fmt.Sprintf(`{"words":%q}`, words)), Limit: 100}) {
			found = append(found, strings.TrimSuffix(photo.Name, ".jpg"))
		}
		if got := strings.Join(found, " "); got != want {
			t.Errorf("the words %q find %q, want %q", words, got, want)
		}
	}
	gallery.AddFace(t, photos[3], gallery.AddPerson(t, ""), 0.5)

	for _, test := range []struct{ userID, what, want string }{
		{viewer, "caption", "0 1 4"},
		{viewer, "text", "1 4"},
		{gallery.UserID, "album", "1 2"},
		// Nobody learns what is in the private album of somebody else.
		{viewer, "album", "1"},
		{viewer, "people", "3"},
	} {
		for _, form := range []string{`{"has":%q}`, `{"not":{"has":%q}}`} {
			var found []string
			for _, photo := range walk(t, pool, test.userID, photolist.Query{Selection: selection(t, fmt.Sprintf(form, test.what)), Sort: "name", Limit: 100}) {
				found = append(found, strings.TrimSuffix(photo.Name, ".jpg"))
			}
			want := test.want
			if strings.Contains(form, "not") {
				var others []string
				for index := range photos {
					if name := fmt.Sprint(index); !strings.Contains(test.want, name) {
						others = append(others, name)
					}
				}
				want = strings.Join(others, " ")
			}
			if got := strings.Join(found, " "); got != want {
				t.Errorf(form+" finds %q, want %q", test.what, got, want)
			}
		}
	}
}
