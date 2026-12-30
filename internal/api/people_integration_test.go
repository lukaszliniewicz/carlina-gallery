//go:build integration

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The pages rely on these answers.
func TestPeopleAsThePagesGetThem(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView)
	anna := gallery.AddPerson(t, "Anna")
	id := gallery.AddFace(t, gallery.own, anna, 0.25)
	testsupport.WriteFaceFile(t, gallery.folder, id)
	face := fmt.Sprintf(`{"id":%q,"photo":%q,"picture":"/api/v1/faces/%s/picture?v=`, id, gallery.own.AssetID, id)
	person := fmt.Sprintf(`{"id":%q,"library":%q,"name":"Anna","cover":%s`, anna, gallery.LibraryID, face)
	for address, want := range map[string]string{
		"/api/v1/people":                                            `{"people":[` + person,
		"/api/v1/people/others?which=hidden":                        `{"groups":[]}`,
		"/api/v1/people/" + anna:                                    person,
		"/api/v1/people/" + anna + "/faces?unsure=true":             `{"faces":[` + face,
		"/api/v1/photos/" + gallery.own.AssetID:                     `"faces":[{"face":` + face,
		"/api/v1/photos/suggestions?text=ann":                       `{"suggestions":[{"kind":"person","label":"Anna","condition":{"person":"` + anna + `"},"photos":1}]`,
		`/api/v1/photos/labels?selection={"person":"` + anna + `"}`: `"label":"Anna"`,
		"/api/v1/faces/" + id + "/picture":                          "face",
	} {
		if response := gallery.send("", http.MethodGet, address, ""); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
			t.Errorf("%s: %d %s, want %s", address, response.Code, response.Body, want)
		}
	}
	everybody := gallery.send("", http.MethodGet, "/api/v1/people", "").Body.String()
	if want := `"photos":1,"unsure":1,"hidden":false}],"groups":[],"small":0,"hidden":0,"doubts":[]}`; !strings.HasSuffix(strings.TrimSpace(everybody), want) {
		t.Errorf("the page with all people gets %s, want %s at the end", everybody, want)
	}
}

func TestAProgramGivesNames(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopePictures, identity.ScopeOrganise)
	session := connect(t, gallery.handler, gallery.key)
	third := gallery.AddPhoto(t, testsupport.Original{})
	group := gallery.AddPerson(t, "")
	var faces []string
	for _, photo := range []testsupport.Photo{gallery.own, gallery.inFolder, third} {
		faces = append(faces, gallery.AddFace(t, photo, group, 0.25))
	}
	testsupport.WriteFaceFile(t, gallery.folder, faces[0])
	small := gallery.AddPerson(t, "")
	gallery.AddFace(t, gallery.own, small, 0.5)
	says := func(tool string, input map[string]any, wants ...string) string {
		t.Helper()
		text, _, _ := use(t, session, tool, input)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s of %v: %s, want %s", tool, input, text, want)
			}
		}
		return text
	}

	says("look_up", map[string]any{"kind": "group"}, `"found":[{"condition":{"person":"`+group+`"},"photos":3,"unsure_faces":3,"faces":[{`, faces[0], faces[1], faces[2])
	if text, pictures, _ := use(t, session, "view_photos", map[string]any{"faces": []string{faces[0], small}}); len(pictures) != 1 || string(pictures[0]) != "face" || !strings.Contains(text, "you may not see it") {
		t.Errorf("%d pictures, %s", len(pictures), text)
	}
	done := says("change_people", map[string]any{"person": group, "name": "Anna", "are": faces[:2], "are_not": faces[2:]}, `{"id":"`)
	_, step, _ := strings.Cut(done, `{"id":"`)
	step, _, _ = strings.Cut(step, `"`)
	says("look_up", map[string]any{"kind": "person"}, `{"found":[{"name":"Anna","condition":{"person":"`+group+`"},"photos":2}]}`)
	says("find_photos", map[string]any{"selection": map[string]any{"person": group}}, "own.jpg", "folder.jpg")
	says("get_photos", map[string]any{"photos": []string{gallery.own.AssetID}}, `"area":{"x":0.25,"y":0.25,"width":0.125,"height":0.25},"person":{"id":"`+group+`","name":"Anna"}`)
	says("change_people", map[string]any{"person": small, "name": "anna"}, "somebody else has this name")
	if log := gallery.changes(t, ""); len(log) != 1 || log[0].ID != step || log[0].About != "person" || string(log[0].Change) != `{"name":"Anna","what":"changed"}` || log[0].Undo != "possible" {
		t.Errorf("the log says %+v", log)
	}

	// The person of the key may only look from now on.
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, gallery.manager)
	if text := says("look_up", map[string]any{"kind": "group"}, `{"found":[]}`); strings.Contains(text, small) {
		t.Errorf("a program sees a group: %s", text)
	}
	if text := says("get_photos", map[string]any{"photos": []string{gallery.own.AssetID}}, "Anna"); strings.Contains(text, small) {
		t.Errorf("a program sees a face without a name: %s", text)
	}
	says("change_people", map[string]any{"person": group, "name": "Ben"}, "you may look at this, but not change it")
	says("change_people", map[string]any{"person": small, "name": "Ben"}, "this is gone, or you may not see it")
	says("undo_change", map[string]any{"change": step}, "you may look at this, but not change it")
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'manager' WHERE user_id = $1::uuid`, gallery.manager)
	says("undo_change", map[string]any{"change": step}, "This has been taken back.")
	says("look_up", map[string]any{"kind": "person"}, `{"found":[]}`)
	says("undo_change", map[string]any{"change": step}, "it has been changed or taken back since")
}

func TestAProgramPutsPeopleTogether(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopeOrganise)
	session := connect(t, gallery.handler, gallery.key)
	one, other, anna := gallery.AddPerson(t, ""), gallery.AddPerson(t, ""), gallery.AddPerson(t, "Anna")
	gallery.AddFace(t, gallery.own, one, 0.25)
	gallery.AddFace(t, gallery.inFolder, other, 0.25)
	gallery.AddFace(t, gallery.inFolder, anna, 0.75)
	says := func(tool string, input map[string]any, wants ...string) (id string) {
		t.Helper()
		text, _, _ := use(t, session, tool, input)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s of %v: %s, want %s", tool, input, text, want)
			}
		}
		_, id, _ = strings.Cut(text, `{"id":"`)
		id, _, _ = strings.Cut(id, `"`)
		return id
	}
	logged := func(want ...string) {
		t.Helper()
		log := gallery.changes(t, "")
		if len(log) != len(want) || log[0].ID != want[0] || log[0].About != "person" {
			t.Errorf("the log says %+v, want %v", log, want)
		}
	}
	asked := says("change_people", map[string]any{"person": one, "same_as": []string{other}, "ask": "Both wear the same hat."}, `{"id":"`)
	logged(asked)
	says("look_up", map[string]any{"kind": "group"}, `"reason":"Both wear the same hat."`)
	joined := says("change_people", map[string]any{"person": one, "same_as": []string{other, anna}}, `{"id":"`)
	logged(joined, asked)
	says("look_up", map[string]any{"kind": "person"}, `{"found":[{"name":"Anna","condition":{"person":"`+anna+`"},"photos":2,"unsure_faces":3}]}`)
	says("undo_change", map[string]any{"change": joined}, "This has been taken back.")
	says("look_up", map[string]any{"kind": "person"}, `{"found":[{"name":"Anna","condition":{"person":"`+anna+`"},"photos":1,"unsure_faces":1}]}`)
}

// The album belongs to somebody else than whoever joins the two, so nobody changes it.
func TestAnAlbumOfSomebodyWhoIsJoinedKeepsItsPhotos(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView)
	group, anna := gallery.AddPerson(t, ""), gallery.AddPerson(t, "Anna")
	gallery.AddFace(t, gallery.own, group, 0.25)
	gallery.AddFace(t, gallery.inFolder, anna, 0.25)
	ask := func(method, address, body, wanted string) string {
		t.Helper()
		response := gallery.send("", method, address, body)
		found := regexp.MustCompile(wanted).FindStringSubmatch(response.Body.String())
		if response.Code >= http.StatusBadRequest || found == nil {
			t.Fatalf("%s: %d %s, want %s", address, response.Code, response.Body, wanted)
		}
		return found[len(found)-1]
	}
	album := ask(http.MethodPost, "/api/v1/albums", `{"name":"Her","selection":{"person":"`+group+`"}}`, `"id":"([^"]+)"`)
	// expect is about the photos of the album and of the ID, and about whom the page shows.
	expect := func(photos int, person string) {
		t.Helper()
		for _, selection := range []string{`{"album":"` + album + `"}`, `{"person":"` + group + `"}`} {
			var page struct{ Photos []struct{ Name string } }
			response := gallery.send("", http.MethodGet, "/api/v1/photos?selection="+url.QueryEscape(selection), "")
			if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || len(page.Photos) != photos {
				t.Errorf("%s has %d photos, want %d: %s", selection, len(page.Photos), photos, response.Body)
			}
		}
		ask(http.MethodGet, "/api/v1/people/"+group, "", `^\{"id":"`+person+`"`)
	}
	expect(1, group)
	undo := ask(http.MethodPost, "/api/v1/people/"+group+"/join", `{"person":"`+anna+`"}`, `"undo":"([^"]+)"`)
	expect(2, anna)
	ask(http.MethodPost, "/api/v1/people/undo/"+undo, "", "")
	expect(1, group)
}
