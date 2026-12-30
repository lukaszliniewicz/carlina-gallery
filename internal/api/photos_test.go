package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

type stubPhotoLists struct {
	err    error
	calls  int
	userID string
	query  photolist.Query
	which  photolist.Which
}

func (lists *stubPhotoLists) Page(_ context.Context, userID string, query photolist.Query) (photolist.Page, error) {
	lists.calls++
	lists.userID, lists.query = userID, query
	return photolist.Page{Photos: []photolist.Photo{}}, lists.err
}

func (lists *stubPhotoLists) Months(_ context.Context, userID string, _ photolist.Selection, sort string) (photolist.Months, error) {
	lists.calls++
	lists.userID, lists.query = userID, photolist.Query{Sort: sort}
	return photolist.Months{Months: []photolist.Month{}}, lists.err
}

func (lists *stubPhotoLists) Folders(_ context.Context, userID string) ([]photolist.SourceFolder, error) {
	lists.calls++
	lists.userID = userID
	return []photolist.SourceFolder{}, lists.err
}

func (lists *stubPhotoLists) Folder(_ context.Context, userID, id string) (photolist.Folder, error) {
	lists.calls++
	lists.userID = userID
	return photolist.Folder{FolderName: photolist.FolderName{ID: id, Name: "Trips"}, Path: []photolist.FolderName{}, Folders: []photolist.Subfolder{}}, lists.err
}

func (lists *stubPhotoLists) Details(_ context.Context, userID, id string) (photolist.Details, error) {
	lists.calls++
	lists.userID = userID
	return photolist.Details{Photo: photolist.Photo{ID: id}, Tags: []photolist.Tag{}, Albums: []photolist.AlbumName{}}, lists.err
}

func (lists *stubPhotoLists) Albums(_ context.Context, userID string) ([]photolist.Album, error) {
	lists.calls++
	lists.userID = userID
	return []photolist.Album{}, lists.err
}

func (lists *stubPhotoLists) Album(_ context.Context, userID, id string) (photolist.Album, error) {
	lists.calls++
	lists.userID = userID
	return photolist.Album{AlbumName: photolist.AlbumName{ID: id, Name: "Holiday"}, Cover: []photolist.Photo{}}, lists.err
}

func (lists *stubPhotoLists) Moves(_ context.Context, userID string) (photolist.Moves, error) {
	lists.calls++
	lists.userID = userID
	return photolist.Moves{Problems: []photolist.Problem{}}, lists.err
}

func (lists *stubPhotoLists) Summary(_ context.Context, userID string, which photolist.Which) (photolist.Summary, error) {
	lists.calls++
	lists.userID, lists.which = userID, which
	return photolist.Summary{Tags: []photolist.Given{}, Albums: []photolist.Given{}}, lists.err
}

func (lists *stubPhotoLists) Within(_ context.Context, userID string, which photolist.Which) ([]string, error) {
	lists.calls++
	lists.userID, lists.which = userID, which
	return which.Photos[:1], lists.err
}

func (lists *stubPhotoLists) Suggestions(_ context.Context, userID, _, _ string, _ photolist.Selection) ([]photolist.Suggestion, error) {
	lists.calls++
	lists.userID = userID
	return []photolist.Suggestion{}, lists.err
}

func (lists *stubPhotoLists) PlacesOfPhotos(_ context.Context, userID string) ([]photolist.Town, error) {
	lists.calls++
	lists.userID = userID
	return []photolist.Town{}, lists.err
}

func (lists *stubPhotoLists) Labels(_ context.Context, userID, _ string) ([]photolist.Label, error) {
	lists.calls++
	lists.userID = userID
	return []photolist.Label{}, lists.err
}

func (lists *stubPhotoLists) Map(_ context.Context, userID string, _ photolist.Selection, box photolist.Box, zoom int) (photolist.Map, error) {
	lists.calls++
	lists.userID = userID
	return photolist.Map{Photos: zoom, Groups: []photolist.Group{{Box: [4]float64{box.West, box.South, box.East, box.North}}}}, lists.err
}

func (lists *stubPhotoLists) Originals(_ context.Context, userID string, which photolist.Which) ([]photolist.Original, error) {
	lists.userID = userID
	var originals []photolist.Original
	for _, name := range which.Photos {
		originals = append(originals, photolist.Original{ID: name, Name: name, Bytes: 7, Taken: authTestNow, Unavailable: strings.HasPrefix(name, "gone"),
			PlaceWithheld: strings.HasPrefix(name, "placed")})
	}
	return originals, lists.err
}

func (lists *stubPhotoLists) Places(_ context.Context, text string) ([]placenames.Place, error) {
	lists.calls++
	return []placenames.Place{{ID: 1, Name: text, Country: "PL"}}, lists.err
}

func photoRequest(t *testing.T, lists *stubPhotoLists, address string, signedIn bool) *httptest.ResponseRecorder {
	t.Helper()
	handler := New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Identity: authenticatedStub(identity.SystemRoleUser), Photos: lists,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
	request := httptest.NewRequest(http.MethodGet, address, nil)
	if signedIn {
		request = authenticatedRequest(http.MethodGet, address, "", false)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestListsOfPhotosAreForThePersonWhoIsSignedIn(t *testing.T) {
	t.Parallel()
	for address, sorted := range map[string]bool{"/api/v1/photos": true, "/api/v1/photos/months": true, "/api/v1/folders": false, "/api/v1/folders/1": false, "/api/v1/photos/1": false, "/api/v1/photos/trash/problems": false,
		"/api/v1/photos/suggestions": false, "/api/v1/photos/labels": false, "/api/v1/photos/places": false, "/api/v1/albums": false, "/api/v1/albums/1": false} {
		lists := &stubPhotoLists{}
		if response := photoRequest(t, lists, address, false); response.Code != http.StatusUnauthorized || lists.calls != 0 {
			t.Errorf("%s without a session: %d, %d calls", address, response.Code, lists.calls)
		}
		if response := photoRequest(t, lists, address, true); response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
			lists.userID != authenticatedStub(identity.SystemRoleUser).session.User.ID {
			t.Errorf("%s: %d %s, asked for %+v", address, response.Code, response.Body, lists)
		}
		if response := photoRequest(t, lists, address+"?sort=added", true); (response.Code == http.StatusOK) != sorted || sorted && lists.query.Sort != "added" {
			t.Errorf("%s by adding: %d %s, asked for %+v", address, response.Code, response.Body, lists)
		}
	}
}

func TestTheAddressOfAListSaysWhichPhotos(t *testing.T) {
	t.Parallel()
	lists := &stubPhotoLists{}
	response := photoRequest(t, lists, "/api/v1/photos", true)
	if response.Body.String() != `{"photos":[],"next":null,"previous":null}`+"\n" || lists.query.Limit != 200 {
		t.Errorf("answer = %s, limit %d", response.Body, lists.query.Limit)
	}
	photoRequest(t, lists, "/api/v1/photos?month=2024-07&after=a&before=b&limit=60&selection="+url.QueryEscape(`{"favourite":"mine"}`), true)
	lists.query.Selection = photolist.Selection{}
	if want := (photolist.Query{Month: "2024-07", After: "a", Before: "b", Limit: 60}); lists.query.Month != want.Month ||
		lists.query.After != want.After || lists.query.Before != want.Before || lists.query.Limit != want.Limit {
		t.Errorf("query = %+v, want %+v", lists.query, want)
	}
}

func TestAFolderIsItsNameItsPathAndWhatIsInIt(t *testing.T) {
	t.Parallel()
	if response := photoRequest(t, &stubPhotoLists{}, "/api/v1/folders", true); response.Body.String() != `{"folders":[]}`+"\n" {
		t.Errorf("answer = %s", response.Body)
	}
	if response := photoRequest(t, &stubPhotoLists{}, "/api/v1/folders/1", true); response.Body.String() !=
		`{"id":"1","name":"Trips","library":"","path":[],"folders":[],"photos":0}`+"\n" {
		t.Errorf("answer = %s", response.Body)
	}
	if response := photoRequest(t, &stubPhotoLists{err: photolist.ErrNotFound}, "/api/v1/folders/1", true); response.Code != http.StatusNotFound ||
		!strings.Contains(response.Body.String(), "gone, or you may not see it") {
		t.Errorf("%d %s", response.Code, response.Body)
	}
}

func TestTheMapIsForThePersonWhoIsSignedIn(t *testing.T) {
	t.Parallel()
	lists := &stubPhotoLists{}
	if response := photoRequest(t, lists, "/api/v1/photos/map?zoom=3", false); response.Code != http.StatusUnauthorized || lists.calls != 0 {
		t.Errorf("without a session: %d, %d calls", response.Code, lists.calls)
	}
	for query, want := range map[string]string{
		"zoom=3":                       `{"photos":3,"groups":[{"photos":0,"latitude":0,"longitude":0,"box":[-180,-90,180,90],"photo":`,
		"zoom=3&box=170,-5.5,-170,5.5": `"box":[170,-5.5,-170,5.5]`,
		"zoom=3&box=1,2,3":             `"invalid_query"`,
		"zoom=3.5":                     `"invalid_query"`,
		"":                             `"invalid_query"`,
	} {
		lists.userID = ""
		person := authenticatedStub(identity.SystemRoleUser).session.User.ID
		if strings.Contains(want, "invalid") {
			person = ""
		}
		if response := photoRequest(t, lists, "/api/v1/photos/map?"+query, true); !strings.Contains(response.Body.String(), want) ||
			(response.Code == http.StatusOK) == (person == "") || lists.userID != person {
			t.Errorf("%s: %d %s for %q", query, response.Code, response.Body, lists.userID)
		}
	}
}

func TestPlacesAreForPeopleWhoAreSignedIn(t *testing.T) {
	t.Parallel()
	lists := &stubPhotoLists{}
	if response := photoRequest(t, lists, "/api/v1/places?text=Hel", false); response.Code != http.StatusUnauthorized || lists.calls != 0 {
		t.Errorf("without a session: %d, %d calls", response.Code, lists.calls)
	}
	if response := photoRequest(t, lists, "/api/v1/places?text=Hel", true); response.Body.String() != `{"places":[{"id":1,"name":"Hel","country":"PL"}]}`+"\n" {
		t.Errorf("%d %s", response.Code, response.Body)
	}
}

func TestAListByMeaningSaysThatItCannotAnswer(t *testing.T) {
	t.Parallel()
	lists := &stubPhotoLists{err: fmt.Errorf("read: %w", photolist.ErrNoAnswer)}
	for _, address := range []string{"/api/v1/photos?limit=1", "/api/v1/photos/months", "/api/v1/albums", "/api/v1/photos/suggestions?text=a"} {
		response := photoRequest(t, lists, address, true)
		if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), `"search_unavailable"`) ||
			!strings.Contains(response.Body.String(), "does not answer") {
			t.Errorf("%s: %d %s", address, response.Code, response.Body)
		}
	}
}

func TestAListSaysWhatIsWrongWithItsAddress(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]string{
		"colour=red":           `unknown or repeated \"colour\"`,
		"sort=name&sort=added": `unknown or repeated \"sort\"`,
		"sort=%zz":             "not valid",
		"selection=" + url.QueryEscape(`{"colour":"red"}`): "colour",
	} {
		lists := &stubPhotoLists{}
		response := photoRequest(t, lists, "/api/v1/photos?"+query, true)
		if response.Code != http.StatusBadRequest || lists.calls != 0 || !strings.Contains(response.Body.String(), want) ||
			!strings.Contains(response.Body.String(), `"invalid_query"`) {
			t.Errorf("%s: %d %s", query, response.Code, response.Body)
		}
	}
	if response := photoRequest(t, &stubPhotoLists{err: photolist.InputError("no such order")}, "/api/v1/photos", true); response.Code != http.StatusBadRequest ||
		!strings.Contains(response.Body.String(), "no such order") {
		t.Errorf("%d %s", response.Code, response.Body)
	}
	if response := photoRequest(t, &stubPhotoLists{err: errors.New("secret")}, "/api/v1/photos/months", true); response.Code != http.StatusInternalServerError ||
		strings.Contains(response.Body.String(), "secret") {
		t.Errorf("%d %s", response.Code, response.Body)
	}
}
