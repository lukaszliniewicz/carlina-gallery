//go:build integration

package people

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// album is a gallery of which the tests say who is in the photos.
type album struct {
	*gallery
	names  map[string]string // of the people, by their IDs
	folder testsupport.Photo
}

// somebody adds a person with a face in each of the photos.
func (album *album) somebody(t *testing.T, called, name string, photos ...testsupport.Photo) string {
	t.Helper()
	id := album.AddPerson(t, name)
	for _, photo := range photos {
		album.AddFace(t, photo, id, 0)
	}
	album.names[id] = called
	return id
}

func (album *album) photos(t *testing.T, number int) (photos []testsupport.Photo) {
	t.Helper()
	for range number {
		photos = append(photos, album.AddPhoto(t, testsupport.Original{}))
	}
	return photos
}

func newAlbum(t *testing.T) *album {
	t.Helper()
	album := &album{gallery: newGallery(t), names: map[string]string{}}
	album.folder = album.AddFolderPhoto(t, testsupport.Original{SHA256: strings.Repeat("a", 64)})
	return album
}

func (album *album) list(people []Person) string {
	var list []string
	for _, person := range people {
		list = append(list, fmt.Sprintf("%s %d/%d", album.names[person.ID], person.Photos, person.Unsure))
	}
	return strings.Join(list, ", ")
}

func (album *album) listGroups(groups []Group) string {
	people := make([]Person, len(groups))
	for index, group := range groups {
		people[index] = group.Person
	}
	return album.list(people)
}

func TestWhatSomebodySeesOfPeople(t *testing.T) {
	g := newAlbum(t)
	viewer, contributor := g.AddMember(t, "viewer", "viewer"), g.AddMember(t, "contributor", "contributor")
	photos := g.photos(t, 5)
	anna := g.somebody(t, "Anna", "Anna", photos[0], photos[1], photos[2], g.folder)
	large := g.somebody(t, "large", "", photos[0], photos[1], photos[2], photos[3], photos[3])
	three := g.somebody(t, "three", "", photos[1], photos[2], photos[3])
	small := g.somebody(t, "small", "", photos[2], photos[3], g.folder)
	asked := g.somebody(t, "asked", "", photos[1])
	stranger := g.somebody(t, "stranger", "Stranger", photos[0])
	hidden := g.somebody(t, "hidden", "", photos[0])
	secret := g.somebody(t, "secret", "Secret", g.folder)
	trashed := g.somebody(t, "trashed", "Trashed", photos[4])
	testsupport.Exec(t, g.pool, `UPDATE carlina.people SET hidden = TRUE WHERE person_id IN ($1::uuid, $2::uuid)`, stranger, hidden)
	testsupport.Exec(t, g.pool, `UPDATE carlina.person_faces SET confirmed = TRUE WHERE person_id = $1::uuid AND asset_id = $2::uuid`, anna, photos[0].AssetID)
	g.SetTrashed(t, photos[4].AssetID, true)
	g.WithdrawFolder(t)
	for likeness, pair := range [][2]string{{anna, stranger}, {three, secret}, {large, three}, {anna, large}, {small, hidden}, {large, asked}} {
		testsupport.Exec(t, g.pool, `UPDATE carlina.people_pairs SET likeness = $2 WHERE pair_id = $1::uuid`, g.ask(t, pair[0], pair[1]), 0.1*float64(likeness))
	}
	testsupport.Exec(t, g.pool, `UPDATE carlina.people_pairs SET different = TRUE WHERE pair_id = $1::uuid`, g.ask(t, anna, three))

	for userID, want := range map[string]struct{ people, groups, doubts, small, hidden string }{
		g.UserID:    {"Anna 3/2", "large 4/5, three 3/3", "asked large, Anna large, large three", "asked 1/1, small 2/2", "hidden 1/1, stranger 1/1"},
		contributor: {"Anna 3/2", "large 4/5, three 3/3", "asked large, Anna large, large three", "asked 1/1, small 2/2", "hidden 1/1, stranger 1/1"},
		viewer:      {"Anna 3/2", "", "", "", "stranger 1/1"},
	} {
		everybody, err := g.Everybody(t.Context(), userID)
		if err != nil {
			t.Fatal(err)
		}
		var doubts []string
		for _, doubt := range everybody.Doubts {
			names := []string{g.names[doubt.One.ID], g.names[doubt.Other.ID]}
			slices.Sort(names)
			doubts = append(doubts, strings.Join(names, " "))
			if doubt.One.Photos == 0 || len(doubt.One.Sample) == 0 || doubt.Other.Cover == nil {
				t.Errorf("the doubt %+v is not complete", doubt)
			}
		}
		if got := g.list(everybody.People); got != want.people || everybody.People[0].Cover == nil {
			t.Errorf("%s sees the people %s, want %s", userID, got, want.people)
		}
		if got := g.listGroups(everybody.Groups); got != want.groups {
			t.Errorf("%s sees the groups %s, want %s", userID, got, want.groups)
		}
		if got := strings.Join(doubts, ", "); got != want.doubts {
			t.Errorf("%s is asked about %s, want %s", userID, got, want.doubts)
		}
		for which, others := range map[string]struct {
			number int
			want   string
		}{"small": {everybody.Small, want.small}, "hidden": {everybody.Hidden, want.hidden}} {
			page, err := g.Others(t.Context(), userID, which, "")
			if err != nil {
				t.Fatal(err)
			}
			// Two with one photo each come in the order of their IDs.
			names := strings.Split(g.listGroups(page.Groups), ", ")
			slices.Sort(names)
			if got := strings.Join(names, ", "); got != others.want || others.number != len(page.Groups) || page.Next != "" {
				t.Errorf("%s sees %d %s: %s, want %s", userID, others.number, which, got, others.want)
			}
		}
		for _, id := range []string{anna, large, small, asked, stranger, hidden, secret, trashed, g.UserID, "x"} {
			sees := slices.Contains([]string{anna, stranger}, id) || userID != viewer && slices.Contains([]string{large, small, asked, hidden}, id)
			person, err := g.Person(t.Context(), userID, id)
			if sees && (err != nil || person.ID != id || person.Library != g.LibraryID || len(person.Sample) == 0) || !sees && !errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("%s sees %s: %+v, %v", userID, g.names[id], person, err)
			}
			faces, err := g.Unsure(t.Context(), userID, id, 48)
			if sees && (err != nil || len(faces) != person.Unsure) || !sees && !errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("%s sees the faces of %s: %+v, %v", userID, g.names[id], faces, err)
			}
		}
	}

	nobody := g.AddMember(t, "nobody", "contributor")
	testsupport.Exec(t, g.pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, nobody)
	if everybody, err := g.Everybody(t.Context(), nobody); err != nil || len(everybody.People)+len(everybody.Groups)+everybody.Small+everybody.Hidden != 0 || everybody.People == nil {
		t.Errorf("somebody who has left sees %+v, %v", everybody, err)
	}
}

func TestTheFacesOfAPerson(t *testing.T) {
	g := newAlbum(t)
	viewer := g.AddMember(t, "viewer", "viewer")
	group := g.AddPerson(t, "")
	var faces []string // the more typical, the later
	for index, photo := range append(g.photos(t, 14), g.folder) {
		faces = append(faces, g.AddFace(t, photo, group, 0))
		testsupport.Exec(t, g.pool, `UPDATE carlina.person_faces SET likeness = $2 WHERE face_id = $1::uuid`, faces[index], 0.5+0.01*float64(index))
	}
	id := func(face photolist.Face) string { return face.ID }
	cover := func(face string) { // chosen by somebody
		testsupport.Exec(t, g.pool, `UPDATE carlina.people SET cover_id = $2::uuid WHERE person_id = $1::uuid`, group, face)
	}

	person, err := g.Person(t.Context(), g.UserID, group)
	if err != nil {
		t.Fatal(err)
	}
	typical := slices.Clone(faces[3:])
	slices.Reverse(typical)
	if got := each(person.Sample, id); !slices.Equal(got, typical) || person.Cover.ID != faces[14] {
		t.Errorf("the faces are %v with %s in front, want %v", got, person.Cover.ID, typical)
	}
	cover(faces[0])
	if person, err = g.Person(t.Context(), g.UserID, group); err != nil || person.Cover.ID != faces[0] || !slices.Equal(each(person.Sample, id), typical) {
		t.Errorf("with another cover: %+v, %v", person, err)
	}

	testsupport.Exec(t, g.pool, `UPDATE carlina.person_faces SET confirmed = TRUE WHERE face_id = $1::uuid`, faces[1])
	unsure, err := g.Unsure(t.Context(), g.UserID, group, 3)
	if want := []string{faces[0], faces[2], faces[3]}; err != nil || !slices.Equal(each(unsure, id), want) {
		t.Errorf("the least certain faces are %v, %v, want %v", unsure, err, want)
	}
	for _, limit := range []int{0, maximumFaces + 1} {
		if _, err := g.Unsure(t.Context(), g.UserID, group, limit); err == nil {
			t.Errorf("there can be %d faces", limit)
		}
	}

	file, err := g.Picture(t.Context(), g.UserID, faces[14])
	if err != nil || file.ObjectKey != "faces/"+faces[14][:2]+"/"+faces[14]+".jpg" || file.Bytes != 4 || file.BackendKey != "people" || file.Format != media.PreviewJPEG {
		t.Errorf("the picture is %+v, %v", file, err)
	}
	cover(faces[14])
	g.WithdrawFolder(t)
	if person, err = g.Person(t.Context(), g.UserID, group); err != nil || person.Cover.ID != faces[13] || person.Photos != 14 {
		t.Errorf("without the photo of the cover: %+v, %v", person, err)
	}
	for face, userID := range map[string]string{faces[14]: g.UserID, faces[1]: viewer, group: g.UserID, "x": g.UserID} {
		if _, err := g.Picture(t.Context(), userID, face); !errors.Is(err, photolist.ErrNotFound) {
			t.Errorf("%s gets the picture of %s: %v", userID, face, err)
		}
	}
	testsupport.Exec(t, g.pool, `UPDATE carlina.people SET name = 'Anna' WHERE person_id = $1::uuid`, group)
	if _, err := g.Picture(t.Context(), viewer, faces[1]); err != nil {
		t.Errorf("a viewer does not get the picture of Anna: %v", err)
	}
}

func TestManyGroupsComeInPages(t *testing.T) {
	g := newAlbum(t)
	photos := g.photos(t, 3)
	for number := range largest + 5 {
		g.somebody(t, "", "", photos...)
		g.somebody(t, "", "", photos[:1+number%2]...)
	}
	everybody, err := g.Everybody(t.Context(), g.UserID)
	if err != nil || len(everybody.Groups) != largest || everybody.Small != largest+5 {
		t.Fatalf("%d groups and %d small ones, %v", len(everybody.Groups), everybody.Small, err)
	}
	found := map[string]bool{}
	pages, after, before := 0, "", 3
	for {
		page, err := g.Others(t.Context(), g.UserID, "small", after)
		if err != nil {
			t.Fatal(err)
		}
		for _, group := range page.Groups {
			if found[group.ID] || group.Photos > before {
				t.Errorf("%s with %d photos comes again or too late", group.ID, group.Photos)
			}
			found[group.ID], before = true, group.Photos
		}
		pages++
		if after = page.Next; after == "" {
			break
		}
	}
	if pages != 2 || len(found) != everybody.Small {
		t.Errorf("%d pages have %d groups, want %d", pages, len(found), everybody.Small)
	}
	for which, after := range map[string]string{"large": "", "small": "1", "hidden": "x_" + g.UserID} {
		if _, err := g.Others(t.Context(), g.UserID, which, after); err == nil {
			t.Errorf("there are %s ones after %q", which, after)
		}
	}
}

// Whatever a program does is in the log, and can be taken back from there or like the
// step of a person.
func TestStepsOfAProgram(t *testing.T) {
	g := newAlbum(t)
	photos := g.photos(t, 3)
	group, other := g.somebody(t, "", "", photos...), g.somebody(t, "", "", photos[0])
	program := g.ConnectProgram(t, g.UserID, "helper")
	actor := changelog.Actor{UserID: g.UserID, ProgramID: program.SessionID}
	entry := func(id string) string {
		return g.text(t, `
			SELECT concat_ws(' ', about, change ->> 'what', change ->> 'name', undone_at IS NOT NULL, (SELECT count(*) FROM carlina.change_log_undo WHERE change_id = $1::uuid))
			FROM carlina.change_log WHERE change_id = $1::uuid`, id)
	}
	before, name := g.everything(t), "Anna"
	named, err := g.Change(t.Context(), actor, group, Change{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	joined, err := g.Join(t.Context(), actor, other, group, Faces{})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{joined, named} {
		if got := entry(step); got != "person changed Anna f 1" {
			t.Errorf("the entry is %q", got)
		}
		if err := g.Undo(t.Context(), g.by(t, g.UserID), step); err != nil {
			t.Fatal(err)
		}
		if got := entry(step); got != "person changed Anna t 0" {
			t.Errorf("afterwards, the entry is %q", got)
		}
	}
	if now := g.everything(t); now != before {
		t.Errorf("there is\n%s\nwant\n%s", now, before)
	}

	// Somebody who loses all faces is gone, and the log still says who it was.
	eva := g.somebody(t, "", "Eva", photos[1])
	before = g.everything(t)
	face := g.text(t, `SELECT face_id::text FROM carlina.person_faces WHERE person_id = $1::uuid`, eva)
	emptied, err := g.Check(t.Context(), actor, eva, Faces{AreNot: []string{face}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := entry(emptied); got != "person changed Eva f 1" || g.text(t, `SELECT count(*)::text FROM carlina.people WHERE person_id = $1::uuid`, eva) != "0" {
		t.Errorf("the entry about somebody without a face is %q", got)
	}
	if err := g.Undo(t.Context(), g.by(t, g.UserID), emptied); err != nil {
		t.Fatal(err)
	}

	testsupport.Exec(t, g.pool, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'disconnected' WHERE session_id = $1::uuid`, program.SessionID)
	if _, err := g.Change(t.Context(), actor, group, Change{Name: &name}); !errors.Is(err, changelog.ErrEnded) || g.everything(t) != before {
		t.Errorf("a program whose key has ended gets %v", err)
	}
	owner := g.by(t, g.UserID)
	step, err := g.Change(t.Context(), owner, group, Change{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	before = g.everything(t)
	testsupport.Exec(t, g.pool, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'logout' WHERE session_id = $1::uuid`, owner.SessionID)
	_, changed := g.Join(t.Context(), owner, other, group, Faces{})
	if undone := g.Undo(t.Context(), owner, step); !errors.Is(changed, access.ErrSignedOut) || !errors.Is(undone, access.ErrSignedOut) || g.everything(t) != before {
		t.Errorf("somebody who has signed out gets %v and %v", changed, undone)
	}
}
