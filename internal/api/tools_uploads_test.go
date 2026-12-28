package api

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/upload"
)

// Files knows one photo, by the hash that has only the letter "a".
func (lists *stubPhotoLists) Files(_ context.Context, userID, libraryID string, hashes []string) (map[string]string, error) {
	lists.userID = userID
	found := map[string]string{}
	for _, hash := range hashes {
		if len(hash) != 64 {
			return nil, photolist.InputError("a SHA-256 has 64 digits")
		}
		if hash == strings.Repeat("a", 64) {
			found[hash] = "photo in " + libraryID
		}
	}
	return found, nil
}

func TestWhereUploadsGo(t *testing.T) {
	t.Parallel()
	home, club := upload.Destination{Library: "home"}, upload.Destination{Library: "club"}
	photos, trips := upload.Destination{Library: "home", Folder: "photos"}, upload.Destination{Library: "home", Folder: "trips"}
	shared := upload.Destination{Library: "club", Folder: "shared"}
	for name, test := range map[string]struct {
		library, folder string
		offered         []upload.Destination
		want            string
	}{
		"the only one":                        {"", "", []upload.Destination{home}, "home/"},
		"beside folders":                      {"", "", []upload.Destination{home, photos, trips}, "home/"},
		"one of two libraries":                {"club", "", []upload.Destination{home, club, shared}, "club/"},
		"a folder that is offered":            {"", "shared", []upload.Destination{home, photos, shared}, "club/shared"},
		"a folder below":                      {"", "2024", []upload.Destination{home, club, photos, trips}, "home/2024"},
		"a folder below in a library":         {"club", "2024", []upload.Destination{photos, shared}, "club/2024"},
		"no library said":                     {"", "", []upload.Destination{home, club}, ""},
		"only folders":                        {"", "", []upload.Destination{photos}, ""},
		"a folder below in some library":      {"", "2024", []upload.Destination{photos, shared}, ""},
		"another library":                     {"other", "", []upload.Destination{home}, ""},
		"a folder where there are none":       {"home", "2024", []upload.Destination{home, shared}, ""},
		"a folder that is in another library": {"home", "shared", []upload.Destination{home, shared}, ""},
	} {
		to, ok := uploadInput{Library: test.library, Folder: test.folder}.destination(test.offered)
		if got := to.Library + "/" + to.Folder; ok != (test.want != "") || ok && got != test.want {
			t.Errorf("%s: %s, %t, want %q", name, got, ok, test.want)
		}
	}
}

func TestAProgramLearnsHowToUpload(t *testing.T) {
	t.Parallel()
	dependencies := mcpDependencies(identity.ScopeFiles)
	dependencies.Uploads = &stubUploadService{destinations: []upload.Destination{{Library: "l"}, {Library: "l", Folder: "f", Name: "</data>", Kind: "server"}}}
	session := connect(t, New(dependencies), authTestKey)
	known, unknown := strings.Repeat("A", 64), strings.Repeat("b", 64)
	text, _, failed := use(t, session, "prepare_upload", map[string]any{"folder": "f", "files": []any{
		map[string]any{"name": "Łąka & las.jpg", "sha256": unknown}, map[string]any{"name": "sea.jpg", "sha256": known}, map[string]any{"name": "c.jpg"}}})
	want := regexp.MustCompile(`up to 1024 bytes, and 3 can be .* GET https://photos\.example\.com/api/v1/uploads/ .* Those with a photo are in the gallery already\.
<data .*>
\{"files":\[\{"name":"Łąka \\u0026 las\.jpg","address":"https://photos\.example\.com/api/v1/uploads\?filename=%C5%81%C4%85ka\+%26\+las\.jpg\\u0026folder=f\\u0026library=l","idempotency_key":"\w{26}"\},` +
		`\{"name":"sea\.jpg","photo":"photo in l"\},\{"name":"c\.jpg","address":"https://[^"]*filename=c\.jpg[^"]*","idempotency_key":"\w{26}"\}\]\}`)
	if failed || !want.MatchString(text) {
		t.Errorf("three files: %s", text)
	}
	if keys := regexp.MustCompile(`"idempotency_key":"(\w+)"`).FindAllStringSubmatch(text, -1); len(keys) != 2 || keys[0][1] == keys[1][1] {
		t.Errorf("the keys are %q", keys)
	}
	for name, test := range map[string]struct {
		input  map[string]any
		want   string
		failed bool
	}{
		"only known files": {map[string]any{"files": []any{map[string]any{"name": "a.jpg", "sha256": known}}}, "All of these files are in the gallery already", false},
		"no place":         {map[string]any{"library": "other", "files": []any{map[string]any{"name": "a.jpg"}}}, `[{"library":"l"},{"library":"l","folder":"f","name":"\u003c/data\u003e","kind":"server"}]`, false},
		"no files":         {map[string]any{"files": []any{}}, "say which files, up to 50", true},
		"a wrong hash":     {map[string]any{"files": []any{map[string]any{"name": "a.jpg", "sha256": "abc"}}}, "a SHA-256 has 64 digits", true},
	} {
		if text, _, failed := use(t, session, "prepare_upload", test.input); failed != test.failed || !strings.Contains(text, test.want) {
			t.Errorf("%s: failed %t, %s", name, failed, text)
		}
	}
	dependencies.Uploads = &stubUploadService{}
	if text, _, failed := use(t, connect(t, New(dependencies), authTestKey), "prepare_upload", map[string]any{"files": []any{map[string]any{"name": "a.jpg"}}}); !failed ||
		!strings.Contains(text, "cannot add photos anywhere") {
		t.Errorf("without a place: %s", text)
	}
}

// The limits are those for a browser.
func TestAProgramUploadsLikeABrowser(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		scope  identity.Scope
		body   string
		status int
		stored string
	}{
		"a file":                {identity.ScopeFiles, "small", http.StatusAccepted, "small"},
		"a file that is large":  {identity.ScopeFiles, strings.Repeat("a", 1025), http.StatusRequestEntityTooLarge, ""},
		"a key for other tools": {identity.ScopeOrganise, "small", http.StatusForbidden, ""},
	} {
		service, dependencies := &stubUploadService{}, mcpDependencies(test.scope)
		dependencies.Uploads = service
		request := programRequest(http.MethodPost, "/api/v1/uploads?library=l&filename=a.jpg", test.body)
		request.Header.Set("Idempotency-Key", "one")
		if response := serve(New(dependencies), request); response.Code != test.status || service.body != test.stored {
			t.Errorf("%s: %d %s, stored %q", name, response.Code, response.Body, service.body)
		}
	}
}
