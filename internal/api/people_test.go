package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type stubPeople struct {
	err  error
	last string
}

// aGroup has one face, and a name if somebody has given one.
func aGroup(id, name string) people.Group {
	return people.Group{Person: people.Person{ID: id, Name: name, Photos: 3, Unsure: 2}, Sample: []photolist.Face{{ID: "f" + id, Photo: "p" + id}}}
}

func (stub *stubPeople) Everybody(context.Context, string) (people.Everybody, error) {
	stub.last = "everybody"
	return people.Everybody{
		People: []people.Person{aGroup("1", injected).Person}, Groups: []people.Group{aGroup("2", "")},
		Doubts: []people.Doubt{{ID: "d", One: aGroup("1", "Anna"), Other: aGroup("2", "")}},
	}, stub.err
}

func (stub *stubPeople) Others(_ context.Context, _, which, after string) (people.PageOfGroups, error) {
	stub.last = fmt.Sprintf("others %s after %q", which, after)
	return people.PageOfGroups{Groups: []people.Group{}, Next: "more"}, stub.err
}

func (stub *stubPeople) Person(_ context.Context, _, id string) (people.Group, error) {
	stub.last = "person " + id
	return aGroup(id, "Anna"), stub.err
}

func (stub *stubPeople) Alike(_ context.Context, _, id string) (people.Alikes, error) {
	stub.last = "alike " + id
	return people.Alikes{Ask: 0.4, People: []people.Alike{
		{Group: aGroup("2", ""), Setting: people.Setting{First: "2003-01-02", Last: "2004-05-06", Places: []string{"Gdańsk"}}, Likeness: 0.3456},
	}}, stub.err
}

func (stub *stubPeople) Unite(_ context.Context, _ changelog.Actor, union people.Union) (string, error) {
	stub.last = fmt.Sprintf("unite %v %q %q", union.People, union.Stays, union.Name)
	return "step", stub.err
}

func (stub *stubPeople) Give(_ context.Context, _ changelog.Actor, faceIDs []string, who people.Who) (string, error) {
	stub.last = fmt.Sprintf("give %v %v %v", faceIDs, who.Name != nil, who.Person != nil)
	return "step", stub.err
}

func (stub *stubPeople) AddTo(_ context.Context, _ changelog.Actor, photoIDs []string, who people.Who) (string, error) {
	stub.last = fmt.Sprintf("add to %v %v %v", photoIDs, who.Name != nil, who.Person != nil)
	return "step", stub.err
}

func (stub *stubPeople) Ask(_ context.Context, _ changelog.Actor, union people.Union, reason string) (string, error) {
	stub.last = fmt.Sprintf("ask %v %q", union.People, reason)
	return "step", stub.err
}

func (stub *stubPeople) Unsure(_ context.Context, _, id string, limit int) ([]photolist.Face, error) {
	stub.last = fmt.Sprintf("unsure %s, %d", id, limit)
	return []photolist.Face{{ID: "u", Photo: "p"}}, stub.err
}

func (stub *stubPeople) Picture(_ context.Context, _, faceID string) (previews.File, error) {
	stub.last = "picture " + faceID
	return previews.File{ID: faceID}, stub.err
}

func (stub *stubPeople) done(what string, arguments ...any) (string, error) {
	stub.last = what + fmt.Sprintf(strings.Repeat(" %v", len(arguments)), arguments...)
	return "step", stub.err
}

func (stub *stubPeople) Change(_ context.Context, _ changelog.Actor, id string, change people.Change) (string, error) {
	text := func(text *string) string {
		if text == nil {
			return "-"
		}
		return *text
	}
	return stub.done("change", id, text(change.Name), text(change.Cover), change.Hidden != nil && *change.Hidden, change.Are, change.AreNot)
}

func (stub *stubPeople) Check(_ context.Context, _ changelog.Actor, id string, faces people.Faces, notIn []string) (string, error) {
	return stub.done("check", id, faces.Are, faces.AreNot, notIn)
}

func (stub *stubPeople) Join(_ context.Context, _ changelog.Actor, id, other string, faces people.Faces) (string, error) {
	return stub.done("join", id, other, faces.Are, faces.AreNot)
}

func (stub *stubPeople) Answer(_ context.Context, _ changelog.Actor, question string, same bool) (string, error) {
	return stub.done("answer", question, same)
}

func (stub *stubPeople) Mark(_ context.Context, _ changelog.Actor, photoID string, input people.MarkInput) (photolist.PhotoFace, string, error) {
	stub.last = fmt.Sprintf("mark %s %v %v %v", photoID, input.Area, input.Name != nil, input.Person != nil)
	return photolist.PhotoFace{Face: photolist.Face{ID: "f", Photo: photoID}, Area: &input.Area, Person: photolist.FacePerson{ID: "p", Name: "Anna"}, ByHand: true}, "step", stub.err
}

func (stub *stubPeople) DeleteMark(_ context.Context, _ changelog.Actor, faceID string) (string, error) {
	return stub.done("delete mark", faceID)
}

func (stub *stubPeople) Undo(_ context.Context, actor changelog.Actor, id string) error {
	_, err := stub.done("undo", id, "with", actor.ProgramID != "")
	return err
}

func peopleHandler(stub *stubPeople, gallery *stubPreviews) http.Handler {
	return New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), People: stub, Gallery: gallery,
		FaceSettings: &stubFaces{status: faces.Status{Waiting: 7}}, Logger: slog.New(slog.DiscardHandler)})
}

func TestTheAddressesOfPeople(t *testing.T) {
	t.Parallel()
	const undo = `{"undo":"step"}`
	for _, test := range []struct {
		method, address, body, want string
		status                      int
		answer                      string
	}{
		{"GET", "", "", "everybody", 200, `"small":0,"hidden":0,"doubts":[{"id":"d","one":{"id":"1","library":"","name":"Anna","photos":3,"unsure":2,"hidden":false,"sample":[{"id":"f1","photo":"p1"}]}`},
		{"GET", "", "", "everybody", 200, `"unsearched":7}`},
		{"GET", "/others?which=small&after=x", "", `others small after "x"`, 200, `{"groups":[],"next":"more"}`},
		{"GET", "/1", "", "person 1", 200, `{"id":"1","library":"","name":"Anna"`},
		{"GET", "/1/alike", "", "alike 1", 200, `{"ask":0.4,"people":[{"id":"2","library":"","name":"","photos":3`},
		{"GET", "/1/faces?unsure=true&limit=20", "", "unsure 1, 20", 200, `{"faces":[{"id":"u","photo":"p"}]}`},
		{"GET", "/1/faces?unsure=true", "", "unsure 1, 48", 200, `{"faces":[`},
		{"GET", "/1/faces", "", "", 400, "unsure=true"},
		{"GET", "/1/faces?unsure=true&limit=x", "", "unsure 1, 0", 200, ""},
		{"GET", "/1?sort=name", "", "", 400, "unknown"},
		{"PATCH", "/1", `{"name":"Anna","are":["a"],"are_not":["b"]}`, "change 1 Anna - false [a] [b]", 200, undo},
		{"PATCH", "/1", `{"hidden":true,"cover":"p"}`, "change 1 - p true [] []", 200, undo},
		{"PATCH", "/1", `{"age":3}`, "", 400, "invalid_json"},
		{"POST", "/1/join", `{"person":"2","are":["a"]}`, "join 1 2 [a] []", 200, undo},
		{"POST", "/join", `{"people":["1","2"],"stays":"2","name":"Anna"}`, `unite [1 2] "2" "Anna"`, 200, undo},
		{"POST", "/faces", `{"faces":["f"],"name":"Anna"}`, "give [f] true false", 200, undo},
		{"POST", "/photos", `{"photos":["p","q"],"person":"1"}`, "add to [p q] false true", 200, undo},
		{"POST", "/doubts", `{"people":["1","2"],"reason":"the same album"}`, `ask [1 2] "the same album"`, 200, undo},
		{"POST", "/1/faces", `{"are_not":["b"],"not_in":["p"]}`, "check 1 [] [b] [p]", 200, undo},
		{"POST", "/1/split", `{}`, "", 404, "not_found"},
		{"POST", "/doubts/d", `{"same":false}`, "answer d false", 200, undo},
		{"POST", "/doubts/join", `{"same":true}`, "answer join true", 200, undo},
		{"POST", "/doubts/d", `{}`, "", 400, "same"},
		{"POST", "/undo/step", "", "undo step with false", 204, ""},
	} {
		stub := &stubPeople{}
		if test.method != "GET" {
			if refused := serve(peopleHandler(stub, nil), authenticatedRequest(test.method, "/api/v1/people"+test.address, test.body, false)); refused.Code < 400 || stub.last != "" {
				t.Errorf("%s %s without a CSRF token: %d %s", test.method, test.address, refused.Code, stub.last)
			}
		}
		response := serve(peopleHandler(stub, nil), authenticatedRequest(test.method, "/api/v1/people"+test.address, test.body, true))
		if response.Code != test.status || stub.last != test.want || !strings.Contains(response.Body.String(), test.answer) {
			t.Errorf("%s %s: %d %q %s", test.method, test.address, response.Code, stub.last, response.Body)
		}
	}

	for err, want := range map[error]string{
		photolist.ErrNotFound:         `404 "code":"not_found"`,
		photolist.InputError("wrong"): `400 "code":"invalid_query"`,
		people.ErrNotAllowed:          `403 "code":"not_allowed"`,
		people.ErrNameTaken:           `409 "code":"name_taken"`,
		people.ErrChangedSince:        `409 "code":"changed_since"`,
		people.ErrNamesDiffer:         `409 "code":"names_differ"`,
		people.ErrSaidDifferent:       `409 "code":"said_different"`,
		people.ErrFacesOff:            `409 "code":"faces_off"`,
		people.ErrSomebodyThere:       `409 "code":"somebody_there"`,
		people.ErrFoundByGallery:      `409 "code":"found_by_gallery"`,
		changelog.ErrEnded:            `401 "code":"authentication_required"`,
		access.ErrSignedOut:           `401 "code":"authentication_required"`,
		errors.New("no database"):     `500 "code":"photos_failed"`,
	} {
		response := serve(peopleHandler(&stubPeople{err: err}, nil), authenticatedRequest("PATCH", "/api/v1/people/1", "{}", true))
		status, code, _ := strings.Cut(want, " ")
		if fmt.Sprint(response.Code) != status || !strings.Contains(response.Body.String(), code) || strings.Contains(response.Body.String(), "database") {
			t.Errorf("%v: %d %s", err, response.Code, response.Body)
		}
	}
}

func TestTheAddressesOfMarkedFaces(t *testing.T) {
	t.Parallel()
	handler := func(stub *stubPeople) http.Handler { return peopleHandler(stub, nil) }
	stub := &stubPeople{}
	body := `{"area":{"x":0.1,"y":0.1,"width":0.2,"height":0.2},"name":"Anna"}`
	if refused := serve(handler(stub), authenticatedRequest(http.MethodPost, "/api/v1/photos/p/faces", body, false)); refused.Code != http.StatusForbidden {
		t.Errorf("posting without CSRF: %d", refused.Code)
	}
	response := serve(handler(stub), authenticatedRequest(http.MethodPost, "/api/v1/photos/p/faces", body, true))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"face":{`) || !strings.Contains(response.Body.String(), `"by_hand":true`) ||
		!strings.Contains(response.Body.String(), `"undo":"step"`) || !strings.HasPrefix(stub.last, "mark p ") {
		t.Errorf("marking: %d %q %s", response.Code, stub.last, response.Body)
	}
	for _, invalid := range []string{`{"name":"Anna"}`, `{"area":null}`} {
		before := stub.last
		refused := serve(handler(stub), authenticatedRequest(http.MethodPost, "/api/v1/photos/p/faces", invalid, true))
		if refused.Code != http.StatusBadRequest || stub.last != before {
			t.Errorf("%s: %d %s", invalid, refused.Code, refused.Body)
		}
	}
	stub = &stubPeople{}
	response = serve(handler(stub), authenticatedRequest(http.MethodDelete, "/api/v1/faces/f", "", true))
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"undo":"step"}` || stub.last != "delete mark f" {
		t.Errorf("deleting a mark: %d %q %s", response.Code, stub.last, response.Body)
	}
	if refused := serve(handler(stub), authenticatedRequest(http.MethodDelete, "/api/v1/faces/f", "", false)); refused.Code != http.StatusForbidden {
		t.Errorf("deleting without CSRF: %d", refused.Code)
	}
}

func TestThePictureOfAFace(t *testing.T) {
	t.Parallel()
	const address = "/api/v1/faces/f/picture?v=1"
	response := serve(peopleHandler(&stubPeople{}, &stubPreviews{}), authenticatedRequest("GET", address, "", false))
	if response.Code != http.StatusOK || response.Body.String() != "a picture" || response.Header().Get("Cache-Control") != previewCacheControl ||
		response.Header().Get("Content-Type") != "image/jpeg" || response.Header().Get("Vary") != "Cookie, Accept" {
		t.Errorf("%d %v %s", response.Code, response.Header(), response.Body)
	}
	for name, test := range map[string]struct {
		people  error
		gallery error
	}{
		"a face of somebody else": {people: photolist.ErrNotFound}, "a lost file": {gallery: storage.ErrObjectNotFound}, "no file": {gallery: catalog.ErrNotFound},
	} {
		response := serve(peopleHandler(&stubPeople{err: test.people}, &stubPreviews{openErr: test.gallery}), authenticatedRequest("GET", address, "", false))
		if response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v", name, response.Code, response.Header())
		}
	}
	for want, broken := range map[int]error{http.StatusNotFound: nil, http.StatusInternalServerError: errors.New("no connection")} {
		asked := &stubFaces{err: broken}
		handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), People: &stubPeople{},
			Gallery: &stubPreviews{openErr: storage.ErrObjectNotFound}, FaceSettings: asked, Logger: slog.New(slog.DiscardHandler)})
		if response := serve(handler, authenticatedRequest("GET", address, "", false)); response.Code != want || !slices.Equal(asked.calls, []string{"lost f"}) {
			t.Errorf("a lost file: %d after %q, want %d", response.Code, asked.calls, want)
		}
	}
}

func TestThePagesOfPeopleAreThereWithTheSearchForFaces(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), People: &stubPeople{},
			FaceSettings: &stubFaces{status: faces.Status{Enabled: enabled}}, Logger: slog.New(slog.DiscardHandler)})
		response := serve(handler, authenticatedRequest("GET", "/api/v1/config/public", "", false))
		if !strings.Contains(response.Body.String(), fmt.Sprintf(`"people":%t`, enabled)) {
			t.Errorf("enabled %t: %s", enabled, response.Body)
		}
	}
}
