//go:build integration

package api

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// send asks with a key, or as the person in a browser without one.
func (gallery *realGallery) send(key, method, address, body string) *httptest.ResponseRecorder {
	request := authenticatedRequest(method, address, body, true)
	if key != "" {
		request = programRequest(method, address, body)
		request.Header.Set("Authorization", "Bearer "+key)
	}
	request.Header.Set("Idempotency-Key", rand.Text())
	response := httptest.NewRecorder()
	gallery.handler.ServeHTTP(response, request)
	return response
}

func (gallery *realGallery) changes(t *testing.T, key string) (changes []changelist.Change) {
	t.Helper()
	response := gallery.send(key, http.MethodGet, "/api/v1/changes", "")
	var page changelist.Page
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || response.Code != http.StatusOK {
		t.Fatalf("the log: %d %s", response.Code, response.Body)
	}
	return page.Changes
}

// The table of rights has every address that is open to programs. Those that change
// something write into the log, whichever way the program goes, and the person in a
// browser does not.
func TestEveryChangeOfAProgramIsInTheLog(t *testing.T) {
	gallery := newRealGallery(t, identity.Scopes...)
	photo := gallery.own.AssetID
	answer := gallery.send("", http.MethodPost, "/api/v1/albums", `{"name":"Holiday"}`)
	album := regexp.MustCompile(`"id":"([^"]+)"`).FindStringSubmatch(answer.Body.String())
	if album == nil {
		t.Fatalf("an album: %d %s", answer.Code, answer.Body)
	}
	testsupport.Exec(t, gallery.pool, `
		INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, text, tag_ids, proposed, model, shown)
		SELECT asset_id, current_revision_id, 'tags', '', '{}', '{kite,ship}', 'flash', TRUE FROM carlina.assets WHERE asset_id = $1::uuid`, photo)
	testsupport.Exec(t, gallery.pool, `INSERT INTO carlina.settings (topic, value) VALUES ('faces', '{"enabled":true}') ON CONFLICT (topic) DO UPDATE SET value = excluded.value`)
	somebody := gallery.AddPerson(t, "")
	face := gallery.AddFace(t, gallery.own, somebody, 0)
	subject := gallery.query(t, `SELECT node_id::text FROM carlina.active_tags WHERE facet = 'subject' AND ancestors = '{}'`)
	newTag := func(generation int, name string) string {
		return fmt.Sprintf(`{"expected_generation":%d,"operation":"create","parent_node_id":%q,"label":%q}`, generation, subject, name)
	}
	bodies := map[string][2]string{
		"POST /api/v1/libraries/{libraryID}/taxonomy/commands": {newTag(1, "Pier"), newTag(2, "Whale")},

		"PATCH /api/v1/people/{personID}":       {`{"name":"Anna"}`, `{"name":"Ben"}`},
		"POST /api/v1/people/{personID}/{what}": {`{"are":["` + face + `"]}`, `{"are":["` + face + `"]}`},
		"POST /api/v1/people/doubts/{doubtID}":  {}, // the same as before
		"POST /api/v1/people/faces":             {`{"faces":["` + face + `"],"name":"Cora"}`, `{"faces":["` + face + `"],"name":"Dora"}`},
		"POST /api/v1/people/photos":            {`{"photos":["` + photo + `"],"name":"Eva"}`, `{"photos":["` + photo + `"],"name":"Fay"}`},
		"POST /api/v1/photos/{photoID}/faces":   {`{"area":{"x":0.6,"y":0.6,"width":0.2,"height":0.2},"name":"Gil"}`, `{"area":{"x":0.1,"y":0.6,"width":0.2,"height":0.2},"name":"Hugo"}`},
		// See TestAProgramPutsPeopleTogether.
		"POST /api/v1/people/join": {}, "POST /api/v1/people/doubts": {},

		"POST /api/v1/photos/changes":          {`{"photos":["` + photo + `"],"change":{"rating":4}}`, `{"photos":["` + photo + `"],"change":{"rating":3}}`},
		"POST /api/v1/albums":                  {`{"name":"New"}`, `{"name":"Another"}`},
		"PATCH /api/v1/albums/{albumID}":       {`{"name":"Sea"}`, `{"name":"Beach"}`},
		"POST /api/v1/albums/{albumID}/order":  {`{"photos":["` + photo + `"]}`, `{"photos":["` + gallery.inFolder.AssetID + `"]}`},
		"DELETE /api/v1/albums/{albumID}":      {},
		"POST /api/v1/changes/{changeID}/undo": {}, // it is noted beside the change
		"POST /api/v1/uploads":                 {}, // see TestWhatAProgramUploadsIsInTheLog
		"POST /api/v1/queue":                   {orderOf("Mine", nil, 2), orderOf("Its", nil, 2)},
		"PATCH /api/v1/queue/{entryID}":        {`{"state":"paused"}`, `{"state":"running"}`},
		"POST /api/v1/queue/{entryID}/retry":   {`{}`, `{}`},
		"DELETE /api/v1/queue/{entryID}":       {},
		"POST /api/v1/queue/tags":              {`{"name":"kite","as":"ignore"}`, `{"name":"ship","as":"new"}`},

		// See TestAProgramLooksAfterTheFoldersWithTools, which takes each of them back.
		"POST /api/v1/sources": {}, "DELETE /api/v1/sources/{sourceID}": {}, "POST /api/v1/sources/{sourceID}/selection/{policyID}/activate": {},
		// See TestAProgramSetsUpTheGalleryWithTools, which does the same.
		"PUT /api/v1/admin/settings/importing": {}, "PUT /api/v1/admin/settings/nextcloud": {}, "PUT /api/v1/admin/settings/previews": {},
		"POST /api/v1/admin/settings/previews/remake": {}, "PUT /api/v1/admin/settings/faces": {}, "PUT /api/v1/admin/settings/map": {}, "PUT /api/v1/admin/settings/ai/search": {},
		// Package aisettings notes this one itself.
		"POST /api/v1/admin/settings/ai/search/own": {},
		"POST /api/v1/admin/libraries":              {}, "PUT /api/v1/libraries/{libraryID}/name": {}, "PUT /api/v1/libraries/{libraryID}/time-zone": {}, "PUT /api/v1/libraries/{libraryID}/search": {},
		"PUT /api/v1/admin/libraries/{libraryID}/members/{userID}": {}, "DELETE /api/v1/admin/libraries/{libraryID}/members/{userID}": {},
	}
	changesNothing := []string{"/mcp", "POST /api/v1/photos/summary", "POST /api/v1/photos/archive", "POST /api/v1/previews/requests", "POST /api/v1/uploads/known",
		// What a model has seen says itself where it comes from, and the queue counts it.
		"POST /api/v1/queue/claims", "PATCH /api/v1/queue/claims/{claimID}", "POST /api/v1/queue/claims/{claimID}/results",
		"POST /api/v1/connectors/nextcloud/{connectorID}/directories", "POST /api/v1/sources/local-roots/{rootID}/directories",
		"POST /api/v1/sources/{sourceID}/scan", "POST /api/v1/sources/{sourceID}/retry", "POST /api/v1/sources/{sourceID}/selection/preview",
		// Something that has failed is tried again.
		"POST /api/v1/admin/settings/previews/retry", "POST /api/v1/admin/settings/faces/retry", "POST /api/v1/libraries/{libraryID}/search/retry",
		"POST /api/v1/admin/settings/ai/providers/{key}/check", "POST /api/v1/admin/settings/nextcloud/test",
		// These are rules that nobody uses yet, or not any more.
		"POST /api/v1/sources/{sourceID}/selection", "POST /api/v1/sources/{sourceID}/selection/activations/{workID}/cancel"}
	for pattern, right := range rights {
		if _, known := bodies[pattern]; right.closed == "" && !strings.HasPrefix(pattern, "GET ") && !known && !slices.Contains(changesNothing, pattern) {
			t.Errorf("%s: does it change something, and does the log know?", pattern)
		}
	}
	gallery.send("", http.MethodPost, "/api/v1/photos/changes", `{"photos":["`+photo+`","`+gallery.inFolder.AssetID+`"],"change":{"add_to_album":"`+album[1]+`"}}`)
	queued := gallery.describe(t, "Hel", nil, 2)
	for _, pattern := range []string{"PATCH /api/v1/people/{personID}", "POST /api/v1/people/{personID}/{what}",
		"POST /api/v1/people/photos", "POST /api/v1/photos/{photoID}/faces", "POST /api/v1/people/faces",
		"POST /api/v1/libraries/{libraryID}/taxonomy/commands", "POST /api/v1/photos/changes", "POST /api/v1/albums", "PATCH /api/v1/albums/{albumID}", "POST /api/v1/albums/{albumID}/order", "DELETE /api/v1/albums/{albumID}",
		"POST /api/v1/queue", "PATCH /api/v1/queue/{entryID}", "POST /api/v1/queue/{entryID}/retry", "DELETE /api/v1/queue/{entryID}", "POST /api/v1/queue/tags"} {
		method, address, _ := strings.Cut(pattern, " ")
		address = strings.NewReplacer("{albumID}", album[1], "{libraryID}", gallery.LibraryID, "{personID}", somebody, "{what}", "faces", "{photoID}", photo).Replace(address)
		if address = strings.Replace(address, "{entryID}", queued, 1); pattern == "DELETE /api/v1/queue/{entryID}" {
			address += "?results=keep"
		}
		before := len(gallery.changes(t, ""))
		if method != http.MethodDelete {
			if response := gallery.send("", method, address, bodies[pattern][0]); response.Code/100 != 2 || len(gallery.changes(t, "")) != before {
				t.Errorf("%s by a person: %d %s, %d entries more", pattern, response.Code, response.Body, len(gallery.changes(t, ""))-before)
			}
		}
		if response := gallery.send(gallery.key, method, address, bodies[pattern][1]); response.Code/100 != 2 || len(gallery.changes(t, "")) != before+1 {
			t.Errorf("%s by a program: %d %s, %d entries more", pattern, response.Code, response.Body, len(gallery.changes(t, ""))-before)
		}
	}
	var said []string
	for _, change := range gallery.changes(t, "")[:5] {
		said = append(said, change.About+" "+string(change.Change)+" "+change.Undo)
	}
	if want := []string{
		`tag {"name":"ship","what":"created"} possible`, `description {"name":"Hel","what":"deleted"} impossible`,
		`description {"name":"Hel","what":"changed"} impossible`, `description {"name":"Hel","what":"changed"} impossible`,
		`description {"name":"Its","what":"created"} impossible`,
	}; !slices.Equal(said, want) {
		t.Errorf("the log says %q, want %q", said, want)
	}
}

func TestTheLogKnowsNewTags(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeOrganise, identity.ScopeQueue, identity.ScopeTagList)
	testsupport.Exec(t, gallery.pool, `
		INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, text, tag_ids, proposed, model, shown)
		SELECT asset_id, current_revision_id, 'tags', '', '{}', '{kite,Pier,blur}', 'flash', TRUE FROM carlina.assets WHERE asset_id = $1::uuid`, gallery.own.AssetID)
	tagging := func(photo testsupport.Photo, name string) string {
		return `{"photos":["` + photo.AssetID + `"],"change":{"add_tags":["` + name + `"]}}`
	}
	for _, test := range []struct {
		key, address, body string
		want               []string
	}{
		{"", "/api/v1/photos/changes", tagging(gallery.own, "Pier"), nil},
		{gallery.key, "/api/v1/photos/changes", tagging(gallery.own, "Lighthouse"),
			[]string{`photos {"add_tags":["Lighthouse"]}`, `tag {"name":"Lighthouse","what":"created"}`}},
		{gallery.key, "/api/v1/photos/changes", tagging(gallery.inFolder, "Lighthouse"), []string{`photos {"add_tags":["Lighthouse"]}`}},
		{gallery.key, "/api/v1/queue/tags", `{"name":"kite","as":"new"}`, []string{`tag {"name":"kite","what":"created"}`}},
		{gallery.key, "/api/v1/queue/tags", `{"name":"Pier","as":"new"}`, []string{`tag {"name":"Pier","what":"changed"}`}},
		{gallery.key, "/api/v1/queue/tags", `{"name":"blur","as":"ignore"}`, []string{`tag {"name":"blur","what":"ignored"}`}},
	} {
		before := len(gallery.changes(t, ""))
		response := gallery.send(test.key, http.MethodPost, test.address, test.body)
		var said []string
		changes := gallery.changes(t, "")
		for _, change := range changes[:len(changes)-before] {
			said = append(said, change.About+" "+string(change.Change))
		}
		if response.Code/100 != 2 || !slices.Equal(said, test.want) {
			t.Errorf("%s: %d %s, the log says %q, want %q", test.body, response.Code, response.Body, said, test.want)
		}
	}
}

func TestALogBelongsToOnePerson(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopeOrganise)
	photo := gallery.own.AssetID
	_, other := gallery.connect(t, "Another", identity.ScopeOrganise, identity.ScopeCorrect, identity.ScopeFiles)
	_, looker := gallery.connect(t, "Another", identity.ScopeView)
	change := func(key, change string) string {
		t.Helper()
		var result struct{ ID string }
		response := gallery.send(key, http.MethodPost, "/api/v1/photos/changes", `{"photos":["`+photo+`"],"change":`+change+`}`)
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.ID == "" {
			t.Fatalf("%s: %d %s", change, response.Code, response.Body)
		}
		return result.ID
	}
	rated, trashed := change(gallery.key, `{"rating":4}`), change(other, `{"trash":true}`)
	undo := func(id string) string { return "/api/v1/changes/" + id + "/undo" }

	all := gallery.changes(t, "")
	if len(all) != 2 || all[0].ID != trashed || all[0].Program.Name != "Another" || all[1].ID != rated || len(all[1].Sample) != 1 || all[1].Sample[0].Name != "own.jpg" {
		t.Errorf("the person sees %+v", all)
	}
	// Its key is not for looking at photos.
	if own := gallery.changes(t, other); len(own) != 1 || own[0].ID != trashed || len(own[0].Sample) != 0 {
		t.Errorf("a program sees %+v", own)
	}
	for name, test := range map[string]struct {
		key, method, address string
		status               int
	}{
		"the change of another program":     {gallery.key, http.MethodPost, undo(trashed), http.StatusNotFound},
		"by a program that only looks":      {looker, http.MethodPost, undo(rated), http.StatusForbidden},
		"the log for a program that looks":  {looker, http.MethodGet, "/api/v1/changes", http.StatusForbidden},
		"something that is not in the log":  {gallery.key, http.MethodPost, undo(photo), http.StatusNotFound},
		"something that is not even an ID":  {gallery.key, http.MethodPost, undo("all"), http.StatusNotFound},
		"before something else than a page": {"", http.MethodGet, "/api/v1/changes?before=x", http.StatusBadRequest},
	} {
		if response := gallery.send(test.key, test.method, test.address, "{}"); response.Code != test.status {
			t.Errorf("%s: %d %s", name, response.Code, response.Body)
		}
	}

	// Another person of the same library signs in, who even administers the gallery.
	admin := gallery.AddMember(t, "admin", "owner")
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, admin)
	session := gallery.SignIn(t, admin)
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.sessions SET token_hash = md5(token_hash) || md5(token_hash) WHERE token_hash = $1`, authTestHash(authTestSecret(2)))
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.sessions SET token_hash = $2, csrf_hash = $3 WHERE session_id = $1::uuid`,
		session.SessionID, authTestHash(authTestSecret(2)), authTestHash(authTestSecret(1)))
	if theirs := gallery.changes(t, ""); len(theirs) != 0 {
		t.Errorf("an administrator sees %+v", theirs)
	}
	if page := gallery.send("", http.MethodGet, "/api/v1/changes?before="+trashed, ""); strings.Contains(page.Body.String(), rated) {
		t.Errorf("an administrator sees %s", page.Body)
	}
	for _, id := range []string{rated, trashed} {
		if response := gallery.send("", http.MethodPost, undo(id), "{}"); response.Code != http.StatusNotFound {
			t.Errorf("an administrator undoes it: %d %s", response.Code, response.Body)
		}
	}
	if own := gallery.changes(t, other); own[0].Undo != "possible" {
		t.Errorf("the entry is %+v", own[0])
	}

	// The program takes its change back, as long as its key works.
	if response := gallery.send(other, http.MethodPost, undo(trashed), "{}"); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"changed":1`) {
		t.Errorf("its own change: %d %s", response.Code, response.Body)
	}
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'disconnected' WHERE kind = 'program'`)
	if response := gallery.send(gallery.key, http.MethodPost, undo(rated), "{}"); response.Code != http.StatusUnauthorized {
		t.Errorf("without a key: %d %s", response.Code, response.Body)
	}
}

// What somebody may not see any more is not in their log either.
func TestTheLogSaysNothingAboutWhatIsHidden(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeOrganise)
	response := gallery.send(gallery.key, http.MethodPost, "/api/v1/albums", `{"name":"Secret plans"}`)
	album := regexp.MustCompile(`"id":"([^"]+)"`).FindStringSubmatch(response.Body.String())[1]
	for _, change := range []string{`{"add_to_album":"` + album + `"}`, `{"favourite":true}`} {
		gallery.send(gallery.key, http.MethodPost, "/api/v1/photos/changes", `{"photos":["`+gallery.inFolder.AssetID+`"],"change":`+change+`}`)
	}
	if text := gallery.send(gallery.key, http.MethodPatch, "/api/v1/albums/"+album, `{"cover":"`+gallery.inFolder.AssetID+`"}`).Body.String(); !strings.Contains(text, `"cover":[]`) {
		t.Errorf("a program that may not look at photos gets %s", text)
	}
	if text := gallery.send("", http.MethodGet, "/api/v1/changes", "").Body.String(); !strings.Contains(text, "folder.jpg") || !strings.Contains(text, `"names":{"`+album+`":"Secret plans"}`) {
		t.Errorf("before: %s", text)
	}
	gallery.WithdrawFolder(t)
	if text := gallery.send("", http.MethodGet, "/api/v1/changes", "").Body.String(); strings.Contains(text, "folder.jpg") || strings.Count(text, `"photos":1`) != 2 {
		t.Errorf("without the folder: %s", text)
	}
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, gallery.manager)
	if text := gallery.send("", http.MethodGet, "/api/v1/changes", "").Body.String(); strings.Contains(text, `"`+album+`":"Secret plans"`) {
		t.Errorf("as a viewer: %s", text)
	}
}

func TestAProgramChangesPhotosAndAlbumsWithTools(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopeOrganise)
	session := connect(t, gallery.handler, gallery.key)
	photos := []string{gallery.own.AssetID, gallery.inFolder.AssetID}
	id := func(text string) string {
		t.Helper()
		found := regexp.MustCompile(`"id":"([^"]+)"`).FindStringSubmatch(text)
		if found == nil {
			t.Fatalf("no ID in %s", text)
		}
		return found[1]
	}
	check := func(tool string, input map[string]any, want string) string {
		t.Helper()
		text, _, _ := use(t, session, tool, input)
		if !strings.Contains(text, want) {
			t.Errorf("%s of %v: want %s in %s", tool, input, want, text)
		}
		return text
	}
	everything := map[string]any{"all": []any{}}
	check("change_photos", map[string]any{"selection": everything, "expected": 3, "change": map[string]any{"rating": 5}}, "the selection has 2 photos by now")
	check("change_photos", map[string]any{"photos": photos, "change": map[string]any{"trash": true}}, `not for this, it would need ["files"]`)
	rated := id(check("change_photos", map[string]any{"selection": everything, "expected": 2, "change": map[string]any{"rating": 5}}, `"changed":2`))

	album := id(check("change_album", map[string]any{"name": "Trip", "description": "To the sea"}, `"description":"To the sea"`))
	// A photo cannot be the cover before it is in the album, and the program learns which one it is.
	check("change_album", map[string]any{"name": "Trees", "cover": photos[0]}, "the album is there now, with the ID ")
	check("change_photos", map[string]any{"photos": photos, "change": map[string]any{"add_to_album": album}}, `"changed":2`)
	check("change_album", map[string]any{"album": album, "photos": []string{photos[1], photos[0]}, "cover": photos[1]}, `"order":"hand","photos":2`)
	check("change_album", map[string]any{"album": album, "delete": true}, "The album is deleted.")
	latest := check("undo_change", map[string]any{}, `"about":"album","change":{"name":"Trip","what":"deleted"}`)
	check("undo_change", map[string]any{"change": id(latest)}, "This has been taken back.")
	check("find_photos", map[string]any{"selection": map[string]any{"album": album}, "sort": "album", "limit": 1}, "folder.jpg")

	check("undo_change", map[string]any{"change": rated}, `"changed":2`)
	if text := check("undo_change", map[string]any{"change": rated}, "changed or taken back since"); strings.Contains(text, dataBegins) {
		t.Errorf("a second time: %s", text)
	}
	check("find_photos", map[string]any{"selection": map[string]any{"rating": map[string]any{"min": 1}}}, `"photos":[]`)
}

func TestAProgramTidiesUpTheTagsWithTools(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopeTagList)
	session := connect(t, gallery.handler, gallery.key)
	check := func(tool string, input map[string]any, want string) string {
		t.Helper()
		text, _, _ := use(t, session, tool, input)
		if !strings.Contains(text, want) {
			t.Errorf("%s of %v: want %s in %s", tool, input, want, text)
		}
		return text
	}
	change := func(want string, changes ...map[string]any) {
		t.Helper()
		check("change_tag_list", map[string]any{"changes": changes}, want)
	}
	const done = "This is done."
	change(done, map[string]any{"name": "Boat", "below": "What it shows", "description": "swims"}, map[string]any{"name": "Sail", "below": "boat"}, map[string]any{"name": "Ship", "below": "Place and time"})
	for photo, tag := range map[string]string{gallery.own.AssetID: "Boat", gallery.inFolder.AssetID: "Ship"} {
		if response := gallery.send("", http.MethodPost, "/api/v1/photos/changes", `{"photos":["`+photo+`"],"change":{"add_tags":["`+tag+`"]}}`); response.Code != http.StatusOK {
			t.Fatalf("a tag: %d %s", response.Code, response.Body)
		}
	}
	with := func(tag string) map[string]any {
		return map[string]any{"selection": map[string]any{"tag": gallery.query(t, `SELECT node_id::text FROM carlina.active_tags WHERE COALESCE(own_name, label) = '`+tag+`'`)}}
	}
	check("sum_up_photos", with("Ship"), `{"photos":1}`)
	change("change 1: a tag cannot be below itself.", map[string]any{"tag": "boat", "merge_into": "sail"})
	change(done, map[string]any{"tag": "boat", "merge_into": "ship"})
	check("change_tag_list", map[string]any{}, `{"name":"Ship","tags":[{"name":"Boat","description":"swims","merged":true},{"name":"Sail"}]}`)
	check("sum_up_photos", with("Ship"), `{"photos":2}`)
	check("sum_up_photos", with("Boat"), `{"photos":2}`)

	log := check("undo_change", map[string]any{}, `"about":"tag","change":{"to":"Ship","how":"merge","name":"Boat","what":"changed"},"undo":"possible"`)
	merged := regexp.MustCompile(`"id":"([^"]+)"`).FindStringSubmatch(log)[1]
	check("undo_change", map[string]any{"change": merged}, "This has been taken back.")
	check("undo_change", map[string]any{"change": merged}, "changed or taken back since")
	check("change_tag_list", map[string]any{}, `{"name":"Boat","description":"swims","tags":[{"name":"Sail"}]}`)
	check("sum_up_photos", with("Ship"), `{"photos":1}`)

	// The person takes something back in the browser, and must still be allowed to.
	change(done, map[string]any{"tag": "ship", "hidden": true})
	hidden := "/api/v1/changes/" + gallery.changes(t, "")[0].ID + "/undo"
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'contributor' WHERE user_id = $1::uuid`, gallery.manager)
	if response := gallery.send("", http.MethodPost, hidden, "{}"); response.Code != http.StatusForbidden {
		t.Errorf("as a contributor: %d %s", response.Code, response.Body)
	}
	change("the taxonomy operation is not permitted", map[string]any{"tag": "boat", "name": "Raft"})
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'manager' WHERE user_id = $1::uuid`, gallery.manager)
	if response := gallery.send("", http.MethodPost, hidden, "{}"); response.Code != http.StatusOK {
		t.Errorf("as a manager: %d %s", response.Code, response.Body)
	}
	check("change_tag_list", map[string]any{}, `{"name":"Ship"}`)
	testsupport.CheckPhotoTags(t, gallery.pool)
}
