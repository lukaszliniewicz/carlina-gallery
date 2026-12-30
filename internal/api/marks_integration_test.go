//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestMarkingByHandThroughTheAPI(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopePictures, identity.ScopeOrganise)
	testsupport.Exec(t, gallery.pool, `
		INSERT INTO carlina.settings (topic, value) VALUES ('faces', '{"enabled":true}')
		ON CONFLICT (topic) DO UPDATE SET value = excluded.value`)
	address := "/api/v1/photos/" + gallery.own.AssetID + "/faces"
	body := `{"area":{"x":0.1,"y":0.1,"width":0.2,"height":0.3},"name":"Anna"}`
	response := gallery.send("", http.MethodPost, address, body)
	if response.Code != http.StatusOK {
		t.Fatalf("marking: %d %s", response.Code, response.Body)
	}
	var answer struct {
		Face struct {
			Face struct {
				ID      string `json:"id"`
				Photo   string `json:"photo"`
				Picture string `json:"picture"`
			} `json:"face"`
			Area struct {
				X, Y, Width, Height float32
			} `json:"area"`
			Person struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"person"`
			ByHand bool `json:"by_hand"`
		} `json:"face"`
		Undo string `json:"undo"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || answer.Face.Face.ID == "" || answer.Face.Face.Photo != gallery.own.AssetID ||
		answer.Face.Face.Picture != "" || !answer.Face.ByHand || answer.Face.Person.Name != "Anna" || answer.Undo == "" {
		t.Fatalf("the answer of marking is %s, %v", response.Body, err)
	}
	if answer.Face.Area.X != 0.1 || answer.Face.Area.Y != 0.1 || answer.Face.Area.Width != 0.2 || answer.Face.Area.Height != 0.3 {
		t.Errorf("the area is %+v", answer.Face.Area)
	}

	details := gallery.send("", http.MethodGet, "/api/v1/photos/"+gallery.own.AssetID, "")
	if details.Code != http.StatusOK || !strings.Contains(details.Body.String(), `"by_hand":true`) ||
		!strings.Contains(details.Body.String(), `"area":{"x":0.1,"y":0.1,"width":0.2,"height":0.3}`) ||
		strings.Contains(details.Body.String(), `/api/v1/faces/`+answer.Face.Face.ID+`/picture`) {
		t.Errorf("the details are %d %s", details.Code, details.Body)
	}
	if picture := gallery.send("", http.MethodGet, "/api/v1/faces/"+answer.Face.Face.ID+"/picture", ""); picture.Code != http.StatusNotFound {
		t.Errorf("a mark without a cut-out has a picture: %d %s", picture.Code, picture.Body)
	}
	if again := gallery.send("", http.MethodPost, address, body); again.Code != http.StatusConflict || !strings.Contains(again.Body.String(), `"code":"somebody_there"`) {
		t.Errorf("marking the same named face again: %d %s", again.Code, again.Body)
	}
	for _, invalid := range []string{
		`{"area":{"x":0.1,"y":0.1,"width":0,"height":0.3},"name":"Ben"}`,
		`{"area":{"x":0.1,"y":0.1,"width":0.2,"height":0.3}}`,
		`{"area":{"x":0.1,"y":0.1,"width":0.2,"height":0.3},"name":"Ben","person":"` + answer.Face.Person.ID + `"}`,
	} {
		if refused := gallery.send("", http.MethodPost, address, invalid); refused.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", invalid, refused.Code, refused.Body)
		}
	}

	// Faces turned off refuse both addresses.
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.settings SET value = '{"enabled":false}' WHERE topic = 'faces'`)
	if off := gallery.send("", http.MethodPost, address, `{"area":{"x":0.5,"y":0.1,"width":0.2,"height":0.3},"name":"Ben"}`); off.Code != http.StatusConflict || !strings.Contains(off.Body.String(), `"code":"faces_off"`) {
		t.Errorf("marking with faces off: %d %s", off.Code, off.Body)
	}
	if off := gallery.send("", http.MethodDelete, "/api/v1/faces/"+answer.Face.Face.ID, ""); off.Code != http.StatusConflict || !strings.Contains(off.Body.String(), `"code":"faces_off"`) {
		t.Errorf("deleting a mark with faces off: %d %s", off.Code, off.Body)
	}
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.settings SET value = '{"enabled":true}' WHERE topic = 'faces'`)

	// Drawing a frame is something for the page; programs are closed to it.
	programBody := `{"area":{"x":0.6,"y":0.1,"width":0.2,"height":0.3},"name":"Ben"}`
	for _, test := range []struct{ method, address, body string }{
		{http.MethodPost, address, programBody},
		{http.MethodDelete, "/api/v1/faces/" + answer.Face.Face.ID, ""},
	} {
		refused := gallery.send(gallery.key, test.method, test.address, test.body)
		if refused.Code != http.StatusForbidden || !strings.Contains(refused.Body.String(), `"not_for_programs"`) {
			t.Errorf("a program at %s %s: %d %s", test.method, test.address, refused.Code, refused.Body)
		}
	}

	// Undo of the first mark takes it away, and its face is gone.
	if undo := gallery.send("", http.MethodPost, "/api/v1/people/undo/"+answer.Undo, ""); undo.Code != http.StatusNoContent {
		t.Errorf("undoing the mark: %d %s", undo.Code, undo.Body)
	}
	details = gallery.send("", http.MethodGet, "/api/v1/photos/"+gallery.own.AssetID, "")
	if strings.Contains(details.Body.String(), `"person":{"id":"`+answer.Face.Person.ID+`"`) {
		t.Errorf("the mark is still in the details: %s", details.Body)
	}
}
