//go:build integration

package photolist_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestPeopleInSelections(t *testing.T) {
	pool, gallery := openGallery(t)
	viewer := gallery.AddMember(t, "viewer", "viewer")
	anna, ben, group, stranger := gallery.AddPerson(t, "Anna"), gallery.AddPerson(t, "Ben"), gallery.AddPerson(t, ""), gallery.AddPerson(t, "")
	secret, gone := gallery.AddPerson(t, "Secret"), gallery.AddPerson(t, "Gone")
	testsupport.Exec(t, pool, `UPDATE carlina.people SET hidden = TRUE WHERE person_id = $1::uuid`, stranger)
	for index, people := range [][]string{{anna}, {anna, ben, anna}, {ben, group}, {stranger}, {}, {gone, anna}} {
		photo := gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprintf("%d.jpg", index)})
		for position, person := range people {
			gallery.AddFace(t, photo, person, 0.1*float64(position))
		}
		if index == 5 {
			gallery.SetTrashed(t, photo.AssetID, true)
		}
	}
	// The folder is the owner's, and it is not connected any more.
	hidden := gallery.AddFolderPhoto(t, testsupport.Original{Name: "hidden.jpg", SHA256: strings.Repeat("a", 64)})
	gallery.AddFace(t, hidden, secret, 0)
	gallery.AddFace(t, hidden, anna, 0.5)
	testsupport.Exec(t, pool, `UPDATE carlina.source_bindings SET state = 'revoked'`)

	formerAnna, formerGroup, formerSecret := gallery.AddJoined(t, anna), gallery.AddJoined(t, group), gallery.AddJoined(t, secret)
	is := func(id string) string { return `{"person":"` + id + `"}` }
	for _, test := range []struct {
		selection, owner, viewer string
		missing                  int // for the viewer
	}{
		{is(anna), "0 1", "0 1", 0},
		{`{"all":[` + is(anna) + `,` + is(ben) + `]}`, "1", "1", 0},
		{`{"any":[` + is(anna) + `,` + is(ben) + `]}`, "0 1 2", "0 1 2", 0},
		{`{"all":[` + is(ben) + `,{"not":` + is(anna) + `}]}`, "2", "2", 0},
		{`{"all":[` + is(anna) + `,{"trashed":true}]}`, "5", "5", 0},
		{is(group), "2", "", 1},
		{is(stranger), "3", "", 1},
		{is(secret), "", "", 1},
		{is(formerAnna), "0 1", "0 1", 0},
		{`{"all":[` + is(formerAnna) + `,` + is(ben) + `]}`, "1", "1", 0},
		{is(formerGroup), "2", "", 1},
		{is(formerSecret), "", "", 1},
		{is(gone), "", "", 1},
		{is("00000000-0000-4000-8000-000000000001"), "", "", 1},
		{`{"person":null}`, "2", "", 0},
		{`{"not":{"person":null}}`, "0 1 3 4", "0 1 2 3 4", 0},
	} {
		for userID, want := range map[string]string{gallery.UserID: test.owner, viewer: test.viewer} {
			query := photolist.Query{Selection: selection(t, test.selection), Sort: "name", Limit: 100}
			page, err := photolist.New(pool).Page(t.Context(), userID, query)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, photo := range page.Photos {
				names = append(names, strings.TrimSuffix(photo.Name, ".jpg"))
			}
			if got := strings.Join(names, " "); got != want {
				t.Errorf("%s has %q for %s, want %q", test.selection, got, userID, want)
			}
			if userID == viewer && len(page.Missing) != test.missing {
				t.Errorf("%s misses %v", test.selection, page.Missing)
			}
		}
	}
	for _, text := range []string{`{"person":"Anna"}`, `{"person":[]}`, `{"person":null,"below":true}`} {
		if _, err := photolist.ParseSelection(text); err == nil {
			t.Errorf("%s is a selection", text)
		}
	}
}

// Whoever has no photo of somebody does not learn their name, and only those who may
// give names learn that there are faces without one.
func TestSuggestedPeople(t *testing.T) {
	pool, gallery := openGallery(t)
	viewer := gallery.AddMember(t, "viewer", "viewer")
	photo, other := gallery.AddPhoto(t, testsupport.Original{Name: "0.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "1.jpg"})
	anna, group, hidden, secret := gallery.AddPerson(t, "Anna Żuk"), gallery.AddPerson(t, ""), gallery.AddPerson(t, "Annoying"), gallery.AddPerson(t, "Annette")
	for _, face := range []struct {
		photo  testsupport.Photo
		person string
	}{{photo, anna}, {photo, anna}, {other, anna}, {photo, group}, {other, hidden}} {
		gallery.AddFace(t, face.photo, face.person, 0)
	}
	testsupport.Exec(t, pool, `UPDATE carlina.people SET hidden = TRUE WHERE person_id = $1::uuid`, hidden)
	former, formerSecret := gallery.AddJoined(t, anna), gallery.AddJoined(t, secret)
	inFolder := gallery.AddFolderPhoto(t, testsupport.Original{SHA256: strings.Repeat("a", 64)})
	gallery.AddFace(t, inFolder, secret, 0)
	gallery.WithdrawFolder(t)

	for _, test := range []struct{ text, kind, within, want string }{
		{"ann", "", "", "person Anna Żuk 2"},
		{"zuk", "person", "", "person Anna Żuk 2"},
		{"ann", "uploader", "", ""},
		{"", "person", "", ""}, // she is in all of them
		{"ann", "", `{"photos":["` + other.AssetID + `"]}`, "person Anna Żuk 1"},
	} {
		for _, userID := range []string{gallery.UserID, viewer} {
			if got := suggested(t, pool, userID, test.text, test.kind, test.within); got != test.want {
				t.Errorf("%q in %q within %s: %s, want %s", test.text, test.kind, test.within, got, test.want)
			}
		}
	}

	// In another library there is somebody of the same name.
	family := testsupport.NewGallery(t, pool, "family")
	testsupport.Exec(t, pool, `UPDATE carlina.libraries SET name = 'Family' WHERE library_id = $1::uuid`, family.LibraryID)
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by) VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid)`, family.LibraryID, viewer)
	namesake := family.AddPerson(t, "Anna Żuk")
	if got := suggested(t, pool, viewer, "anna", "", ""); got != "person Anna Żuk 2" {
		t.Errorf("somebody without a photo makes a difference: %s", got)
	}
	family.AddFace(t, family.AddPhoto(t, testsupport.Original{}), namesake, 0)
	if got := suggested(t, pool, viewer, "anna", "", ""); got != "person Anna Żuk (Photos) 2, person Anna Żuk (Family) 1" {
		t.Errorf("two of the same name are %s", got)
	}

	for _, test := range []struct{ id, owner, viewer string }{
		{`"` + group + `"`, `{"kind":"person","condition":{"person":"` + group + `"}}`, `{"kind":"person","condition":{"person":"` + group + `"},"missing":true}`},
		{`"` + hidden + `"`, `{"kind":"person","label":"Annoying","condition":{"person":"` + hidden + `"}}`, `{"kind":"person","label":"Annoying","condition":{"person":"` + hidden + `"}}`},
		{`"` + secret + `"`, `{"kind":"person","condition":{"person":"` + secret + `"},"missing":true}`, `{"kind":"person","condition":{"person":"` + secret + `"},"missing":true}`},
		{`"` + former + `"`, `{"kind":"person","label":"Anna Żuk","condition":{"person":"` + former + `"}}`, `{"kind":"person","label":"Anna Żuk (Photos)","condition":{"person":"` + former + `"}}`},
		{`"` + formerSecret + `"`, `{"kind":"person","condition":{"person":"` + formerSecret + `"},"missing":true}`, `{"kind":"person","condition":{"person":"` + formerSecret + `"},"missing":true}`},
		{`null`, `{"kind":"person","condition":{"person":null}}`, `{"kind":"person","condition":{"person":null}}`},
	} {
		for userID, want := range map[string]string{gallery.UserID: test.owner, viewer: test.viewer} {
			labels, err := photolist.New(pool).Labels(t.Context(), userID, `{"person":`+test.id+`}`)
			got, _ := json.Marshal(labels)
			if err != nil || string(got) != "["+want+"]" {
				t.Errorf("the label is %s, %v, want %s", got, err, want)
			}
		}
	}
}

func TestPeopleInTheDetailsOfAPhoto(t *testing.T) {
	pool, gallery := openGallery(t)
	viewer := gallery.AddMember(t, "viewer", "viewer")
	photo := gallery.AddPhoto(t, testsupport.Original{})
	anna, group := gallery.AddPerson(t, "Anna"), gallery.AddPerson(t, "")
	right, left := gallery.AddFace(t, photo, anna, 0.5), gallery.AddFace(t, photo, group, 0.25)
	face := func(id, x, person, name string) string {
		return `{"face":{"id":"` + id + `","photo":"` + photo.AssetID + `","picture":"/api/v1/faces/` + id + `/picture?v=0282d9b79f42c74c"},` +
			`"area":{"x":` + x + `,"y":0.25,"width":0.125,"height":0.25},"person":{"id":"` + person + `","name":"` + name + `"},"by_hand":false}`
	}
	for userID, want := range map[string]string{
		gallery.UserID: "[" + face(left, "0.25", group, "") + "," + face(right, "0.5", anna, "Anna") + "]",
		viewer:         "[" + face(right, "0.5", anna, "Anna") + "]",
	} {
		if got, _ := json.Marshal(detailsOf(t, pool, userID, photo.AssetID).Faces); string(got) != want {
			t.Errorf("the faces are %s\nwant %s", got, want)
		}
	}
	testsupport.Exec(t, pool, `UPDATE carlina.people SET hidden = TRUE WHERE person_id = $1::uuid`, group)
	if faces := detailsOf(t, pool, gallery.UserID, photo.AssetID).Faces; len(faces) != 2 || !faces[0].Person.Hidden || faces[1].Person.Hidden {
		t.Errorf("the faces are %+v", faces)
	}
	gallery.SetTrashed(t, photo.AssetID, true)
	if faces := detailsOf(t, pool, gallery.UserID, photo.AssetID).Faces; len(faces) != 0 {
		t.Errorf("a photo in the trash has %+v", faces)
	}
}
