//go:build integration

package api

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// undoLatest takes back the last thing that a program has done.
func (gallery *realGallery) undoLatest(t *testing.T, key string) (status int, answer string) {
	t.Helper()
	response := gallery.send(key, http.MethodPost, "/api/v1/changes/"+gallery.changes(t, "")[0].ID+"/undo", "{}")
	return response.Code, response.Body.String()
}

func TestAProgramSetsUpTheGalleryWithTools(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeAdmin, identity.ScopeImportRead)
	friend := gallery.AddMember(t, "friend", "viewer")
	newcomer := gallery.query(t, `INSERT INTO carlina.users (username, display_name) VALUES ('newcomer', 'Newcomer') RETURNING user_id::text`)
	session := connect(t, gallery.handler, gallery.key)
	type object = map[string]any
	setUp := func() string {
		t.Helper()
		text, _, failed := use(t, session, "check_setup", nil)
		if failed {
			t.Fatal(text)
		}
		// How much is free changes all the time.
		return regexp.MustCompile(`"free_(memory|disk)_gb":[\d.]+`).ReplaceAllString(text, "")
	}
	member := func(person, role, locations string) string {
		return `{"person":"` + person + `","role":"` + role + `","locations":"` + locations + `"}`
	}
	first := setUp()
	for _, want := range []string{`"photos":2`, `"in":"photos"`, `"largest_file_mb":1`, `"rescan_minutes":15`, `"processors":`, `"name":"Photos"`, member(friend, "viewer", "exact"), "People with an account and no library: 1."} {
		if !strings.Contains(first, want) {
			t.Errorf("want %s in %s", want, first)
		}
	}
	if strings.Contains(first, gallery.photos) || strings.Contains(first, gallery.folder) {
		t.Errorf("it says where folders are on the server: %s", first)
	}

	library := func(input object) object { input["library"] = gallery.LibraryID; return input }
	for _, test := range []struct {
		tool         string
		input        object
		before, with string
		// since is what somebody else does with the same setting.
		since string
	}{
		{"change_settings", object{"rescan_minutes": 60, "largest_file_mb": 2}, `"largest_file_mb":1,`, `"largest_file_mb":2,`,
			`UPDATE carlina.settings SET value = value || '{"rescan_minutes":30}' WHERE topic = 'importing'`},
		{"change_settings", object{"pace": "background"}, `"pace":"full"`, `"pace":"background"`,
			`UPDATE carlina.settings SET value = value || '{"rescan_minutes":45}' WHERE topic = 'importing'`},
		{"change_settings", object{"large_previews_in_advance": true}, `"large_previews_in_advance":false,"faces"`, `"large_previews_in_advance":true,"faces"`,
			`UPDATE carlina.settings SET value = value || '{"round":7}' WHERE topic = 'previews'`},
		{"change_settings", object{"preview_format": "jxl"}, `"preview_format":"jpeg","preview_quality":"balanced","large_previews_in_advance":false,"faces"`,
			`"preview_format":"jxl","preview_quality":"balanced","large_previews_in_advance":false,"faces"`,
			`UPDATE carlina.settings SET value = value || '{"round":8}' WHERE topic = 'previews'`},
		{"change_settings", object{"faces": true}, `"faces":false`, `"faces":true`, `UPDATE carlina.settings SET value = '{"enabled":false}' WHERE topic = 'faces'`},
		{"change_settings", object{"map_style": "https://maps.example.com/a.json?key=hidden"}, `"map_style":""`, `"map_style":"https://maps.example.com/..."`,
			`UPDATE carlina.settings SET value = '{"style_url":"/map.json"}' WHERE topic = 'map'`},
		{"change_settings", object{"nextcloud": "https://cloud.example.com"}, `"nextcloud":""`, `"nextcloud":"https://cloud.example.com"`,
			`UPDATE carlina.settings SET value = '{"url":"https://other.example.com","own_network":false}' WHERE topic = 'nextcloud'`},
		{"change_library", library(object{"name": "Ours"}), `"name":"Photos"`, `"name":"Ours"`, `UPDATE carlina.libraries SET name = 'Theirs' WHERE library_id = LIBRARY`},
		{"change_library", library(object{"time_zone": "Asia/Tokyo"}), `"time_zone":"UTC"`, `"time_zone":"Asia/Tokyo"`,
			`UPDATE carlina.libraries SET time_zone = 'Europe/Paris' WHERE library_id = LIBRARY`},
		{"change_library", library(object{"search": true}), `"search":{"on":false`, `"search":{"on":true`, `UPDATE carlina.library_search SET enabled = FALSE WHERE library_id = LIBRARY`},
		{"change_library", library(object{"person": friend, "role": "manager", "locations": "coarse"}), member(friend, "viewer", "exact"), member(friend, "manager", "coarse"),
			`UPDATE carlina.library_memberships SET location_precision = 'hidden' WHERE library_id = LIBRARY AND role = 'manager'`},
		{"change_library", library(object{"person": newcomer, "role": "viewer"}), `"name":"Newcomer"`, member(newcomer, "viewer", "exact"),
			`UPDATE carlina.library_memberships SET role = 'contributor' WHERE library_id = LIBRARY AND role = 'viewer' AND location_precision = 'exact'`},
		{"change_library", library(object{"person": friend, "role": "none"}), member(friend, "viewer", "exact"), `"photos":2`,
			`UPDATE carlina.library_memberships SET state = 'active', revoked_at = NULL WHERE library_id = LIBRARY`},
	} {
		state := setUp()
		if !strings.Contains(state, test.before) || test.before != test.with && test.with != `"photos":2` && strings.Contains(state, test.with) {
			t.Errorf("before %v: %s", test.input, state)
		}
		number := len(gallery.changes(t, ""))
		change := func() {
			t.Helper()
			if text, _, failed := use(t, session, test.tool, test.input); failed || !strings.Contains(text, "This is done") {
				t.Fatalf("%v: %s", test.input, text)
			}
		}
		change()
		if after := setUp(); !strings.Contains(after, test.with) || test.with == `"photos":2` && strings.Contains(after, test.before) {
			t.Errorf("after %v: %s", test.input, after)
		}
		if more := len(gallery.changes(t, "")) - number; more != 1 {
			t.Errorf("%v: %d entries in the log", test.input, more)
		}
		if status, answer := gallery.undoLatest(t, gallery.key); status != http.StatusOK || !strings.Contains(setUp(), test.before) {
			t.Errorf("%v taken back: %d %s, and now %s", test.input, status, answer, setUp())
		}
		if len(gallery.changes(t, "")) != number+1 || gallery.changes(t, "")[0].Undo == "possible" {
			t.Errorf("%v: the log now says %+v", test.input, gallery.changes(t, "")[0])
		}

		// Whatever somebody else has done since then stays.
		change()
		testsupport.Exec(t, gallery.pool, strings.Replace(test.since, "LIBRARY", "'"+gallery.LibraryID+"'", 1))
		now := setUp()
		if status, answer := gallery.undoLatest(t, ""); status != http.StatusConflict || !strings.Contains(answer, "changed_since") || setUp() != now {
			t.Errorf("%v, changed since: %d %s", test.input, status, answer)
		}
		testsupport.Exec(t, gallery.pool, `DELETE FROM carlina.settings WHERE topic <> 'importing'`)
		testsupport.Exec(t, gallery.pool, `UPDATE carlina.settings SET value = '{"largest_file_bytes":1048576}'`)
		testsupport.Exec(t, gallery.pool, `UPDATE carlina.libraries SET name = 'Photos', time_zone = 'UTC'`)
		testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_search SET enabled = FALSE`)
		testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'viewer', location_precision = 'exact' WHERE user_id = $1::uuid`, friend)
		testsupport.Exec(t, gallery.pool, `DELETE FROM carlina.library_memberships WHERE user_id = $1::uuid`, newcomer)
	}
	if log := gallery.send(gallery.key, http.MethodGet, "/api/v1/changes", "").Body.String(); strings.Contains(log, "hidden\"") || !strings.Contains(log, `"of":"map"`) {
		t.Errorf("the log says %s", log)
	}

	// A library stays, because deleting one would be for good.
	made, _, _ := use(t, session, "change_library", object{"new": "Holidays", "owner": friend})
	if id := regexp.MustCompile(`the ID (\S+)\. `).FindStringSubmatch(made); id == nil || !strings.Contains(setUp(), id[1]) {
		t.Errorf("a new library: %s", made)
	}
	if latest := gallery.changes(t, "")[0]; latest.Undo != "impossible" || !strings.Contains(string(latest.Change), `"what":"created"`) {
		t.Errorf("the log says %+v", latest)
	}

	if text, _, failed := use(t, session, "change_library", library(object{"person": gallery.manager, "locations": "hidden"})); !failed || !strings.Contains(text, "a program cannot change what its own person may see") {
		t.Errorf("the program's own person: %s", text)
	}
}

// The gallery goes on changing the settings of faces by itself after somebody has chosen a
// model. That does not keep the choice from being taken back.
func TestAProgramsChoiceOfAModelForFacesIsTakenBack(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeAdmin)
	const path = "/api/v1/admin/settings/faces"
	settings := func() string {
		return gallery.query(t, `SELECT value::text FROM carlina.settings WHERE topic = 'faces'`)
	}
	put := func(body string) {
		t.Helper()
		if response := gallery.send(gallery.key, http.MethodPut, path, body); response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, response.Code, response.Body)
		}
	}
	put(`{"enabled":true}`)
	put(`{"model":"buffalo_l","terms_accepted":true}`)
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.settings SET value = value || '{"models":["sface","buffalo_l"]}' WHERE topic = 'faces'`)
	if status, answer := gallery.undoLatest(t, gallery.key); status != http.StatusOK {
		t.Fatalf("taken back: %d %s", status, answer)
	}
	// It sees to the rest by itself again: the files have no use, and the model still has vectors.
	if got, want := settings(), `{"models": ["sface", "buffalo_l"], "enabled": true, "leftover": true}`; got != want {
		t.Errorf("settings = %s, want %s", got, want)
	}

	put(`{"model":"buffalo_l","terms_accepted":true}`)
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.settings SET value = value || '{"model":"sface"}' WHERE topic = 'faces'`)
	now := settings()
	if status, answer := gallery.undoLatest(t, gallery.key); status != http.StatusConflict || settings() != now {
		t.Errorf("somebody has chosen another one since: %d %s, %s", status, answer, settings())
	}
}

// The rights for the set-up end with those of the person, whatever the key says.
func TestOnlyProgramsOfAdministratorsSetUpTheGallery(t *testing.T) {
	gallery := newRealGallery(t, identity.Scopes...)
	setUpTools := []string{"check_setup", "change_settings", "change_library"}
	listed := func(key string) (found []string) {
		t.Helper()
		list, err := connect(t, gallery.handler, key).ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range list.Tools {
			if slices.Contains(setUpTools, tool.Name) {
				found = append(found, tool.Name)
			}
		}
		return found
	}
	closed := func(who, key string) {
		t.Helper()
		if tools := listed(key); len(tools) != 0 {
			t.Errorf("%s has %q", who, tools)
		}
		for _, tool := range setUpTools {
			if answer, err := connect(t, gallery.handler, key).CallTool(t.Context(), &mcp.CallToolParams{Name: tool}); err == nil {
				t.Errorf("%s uses %s: %+v", who, tool, answer)
			}
		}
		const everything = `SELECT count(*)::text || (SELECT count(*) FROM carlina.libraries) || (SELECT string_agg(role, ' ' ORDER BY role) FROM carlina.library_memberships) FROM carlina.settings`
		before := gallery.query(t, everything)
		for pattern, right := range rights {
			if !slices.Contains(setUpTools, right.tool) {
				continue
			}
			method, address := addressOf(pattern)
			address = strings.Replace(address, "/libraries/"+authTestUUID(9), "/libraries/"+gallery.LibraryID, 1)
			if response := gallery.send(key, method, address, "{}"); response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"scope_missing"`) {
				t.Errorf("%s at %s: %d %s", who, pattern, response.Code, response.Body)
			}
		}
		if after := gallery.query(t, everything); after != before {
			t.Errorf("%s has changed %s to %s", who, before, after)
		}
	}
	if tools := listed(gallery.key); len(tools) != len(setUpTools) {
		t.Fatalf("an administrator's program has %q", tools)
	}
	_, other := gallery.connect(t, "Tagger", identity.Scopes[:len(identity.Scopes)-2]...)
	closed("a program that is not for it", other)

	if response := gallery.send(gallery.key, http.MethodPut, "/api/v1/admin/settings/faces", `{"enabled":true}`); response.Code != http.StatusOK {
		t.Fatalf("faces: %d %s", response.Code, response.Body)
	}
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.users SET system_role = 'user' WHERE user_id = $1::uuid`, gallery.manager)
	closed("a program whose person is no administrator any more", gallery.key)
	for who, key := range map[string]string{"the program": gallery.key, "the person": ""} {
		if status, answer := gallery.undoLatest(t, key); status != http.StatusForbidden {
			t.Errorf("%s takes back a setting: %d %s", who, status, answer)
		}
	}
	if enabled := gallery.query(t, `SELECT value ->> 'enabled' FROM carlina.settings WHERE topic = 'faces'`); enabled != "true" {
		t.Errorf("faces are now %s", enabled)
	}
}
