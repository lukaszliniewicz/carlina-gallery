//go:build integration

package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestAProgramWorksWithAGallery(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopePictures, identity.ScopeOriginals)
	session := connect(t, gallery.handler, gallery.key)
	photos := []string{gallery.own.AssetID, gallery.inFolder.AssetID}
	everything := map[string]any{"all": []any{}}
	for _, test := range []struct {
		tool  string
		input map[string]any
		want  []string
	}{
		{"find_photos", map[string]any{}, []string{"own.jpg", "folder.jpg", photos[0], photos[1]}},
		{"find_photos", map[string]any{"selection": map[string]any{"source": "server"}}, []string{"folder.jpg"}},
		{"find_photos", map[string]any{"limit": 1}, []string{`"next":"`}},
		{"look_up", map[string]any{"kind": "folder", "text": "nothing like it"}, []string{`{"found":[]}`}},
		{"look_up", map[string]any{"kind": "album"}, []string{`{"found":[]}`}},
		{"sum_up_photos", map[string]any{"by": "month"}, []string{`"photos":2`}},
		{"sum_up_photos", map[string]any{"by": "tag", "selection": everything}, []string{`"photos":2`}},
		{"sum_up_photos", map[string]any{"by": "area"}, []string{`"photos":2`}},
		{"get_photos", map[string]any{"photos": photos}, []string{`"type":"image/jpeg"`, `"may":{"change":true`}},
	} {
		text, _, failed := use(t, session, test.tool, test.input)
		for _, want := range test.want {
			if failed || !strings.Contains(text, want) {
				t.Errorf("%s of %v: failed %t, want %s in %s", test.tool, test.input, failed, want, text)
			}
		}
	}
	if text, _, failed := use(t, session, "download_photos", map[string]any{"selection": everything}); !failed || !strings.Contains(text, `"expected"`) {
		t.Errorf("a download without a number: %s", text)
	}
	if text, pictures, _ := use(t, session, "view_photos", map[string]any{"photos": photos}); len(pictures) != 2 || string(pictures[1]) != "medium" {
		t.Errorf("%d pictures, %s", len(pictures), text)
	}

	fetch := func(address, key string) (int, []byte) {
		t.Helper()
		parsed, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodGet, parsed.RequestURI(), nil)
		if key != "" {
			request.Header.Set("Authorization", "Bearer "+key)
		}
		response := httptest.NewRecorder()
		gallery.handler.ServeHTTP(response, request)
		body, _ := io.ReadAll(response.Body)
		return response.Code, body
	}
	text, _, _ := use(t, session, "download_photos", map[string]any{"photos": photos[:1]})
	address, _, _ := strings.Cut(text, "\n")
	if status, body := fetch(address, gallery.key); status != http.StatusOK || string(body) != "original" {
		t.Errorf("the original at %s: %d, %.200s", address, status, body)
	}
	if status, _ := fetch(address, ""); status != http.StatusUnauthorized {
		t.Errorf("the original without the key: %d", status)
	}
	text, _, _ = use(t, session, "download_photos", map[string]any{"selection": map[string]any{"photos": photos}, "expected": 2})
	address, _, _ = strings.Cut(text, "\n")
	status, body := fetch(address, gallery.key)
	if archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body))); err != nil || archive.File[0].Name != "own.jpg" {
		t.Errorf("the ZIP file at %s: %d, %v", address, status, err)
	}

	testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, gallery.manager)
	for tool, input := range map[string]map[string]any{
		"find_photos": {}, "look_up": {"kind": "folder"}, "sum_up_photos": {"by": "tag"}, "get_photos": {"photos": photos}, "view_photos": {"photos": photos},
		"download_photos": {"photos": photos},
	} {
		text, pictures, _ := use(t, session, tool, input)
		if len(pictures) != 0 || strings.Contains(text, ".jpg") || strings.Contains(text, `"photos":1`) || strings.Contains(text, "https://") {
			t.Errorf("without the library, %s says %s", tool, text)
		}
	}
}

// A model goes on with what it has found, so each condition has to find as many photos
// as the tool has said.
func TestConditionsFromToolsFindTheirPhotos(t *testing.T) {
	library := testlibrary.New(t, 2000)
	library.AddPlaces(t)
	library.AddFaces(t)
	handler, key, _ := connectToDatabase(t, library.Pool, t.TempDir(), t.TempDir(), testlibrary.ID("person", 1), testlibrary.ID("session", 1), []identity.Scope{identity.ScopeView})
	session := connect(t, handler, key)
	ask := func(tool string, input map[string]any, answer any) {
		t.Helper()
		text, _, failed := use(t, session, tool, input)
		inside := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(text), dataBegins), dataEnds)
		if err := json.Unmarshal([]byte(inside), answer); failed || err != nil {
			t.Fatalf("%s of %v: %v, %s", tool, input, err, text)
		}
	}
	number := func(condition selection) int {
		t.Helper()
		var answer struct{ Photos int }
		ask("sum_up_photos", map[string]any{"selection": condition}, &answer)
		return answer.Photos
	}
	for _, kind := range []string{"tag", "album", "folder", "place", "person", "group", "uploader", "camera"} {
		var things struct{ Found []thing }
		ask("look_up", map[string]any{"kind": kind}, &things)
		if len(things.Found) == 0 {
			t.Errorf("there is no %s", kind)
		}
		for _, found := range things.Found[:min(len(things.Found), 8)] {
			if photos := number(found.Condition); found.Photos != 0 && photos != found.Photos {
				t.Errorf("the %s %s has %d photos, and its condition finds %d", kind, found.Name, found.Photos, photos)
			}
		}
	}
	year := selection{"taken": map[string]any{"from": "2015-01-01"}}
	for _, by := range []string{"tag", "album", "area"} {
		var answer struct {
			Photos int     `json:"photos"`
			Things []thing `json:"most_frequent"`
		}
		ask("sum_up_photos", map[string]any{"by": by, "selection": year}, &answer)
		if answer.Photos == 0 || len(answer.Things) < 3 {
			t.Errorf("by %s: %+v", by, answer)
		}
		for _, found := range answer.Things[:min(len(answer.Things), 8)] {
			if photos := number(selection{"all": []any{year, found.Condition}}); photos != found.Photos {
				t.Errorf("the %s %q has %d photos, and its condition finds %d", by, found.Name, found.Photos, photos)
			}
		}
	}
	var first, second struct {
		Photos []shownPhoto
		Next   string
	}
	ask("find_photos", map[string]any{"limit": 20}, &first)
	ask("find_photos", map[string]any{"limit": 20, "after": first.Next}, &second)
	if len(first.Photos) != 20 || len(second.Photos) != 20 || first.Photos[19].ID == second.Photos[0].ID {
		t.Errorf("two pages with %d and %d photos", len(first.Photos), len(second.Photos))
	}
}
