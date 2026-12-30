//go:build integration

package api

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// scan looks through all folders until nothing is left to find out.
func (gallery *realGallery) scan(t *testing.T) {
	t.Helper()
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE state = 'active'`)
	if err := gallery.sources.RunScans(t.Context(), time.Millisecond, true, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestAProgramLooksAfterTheFoldersWithTools(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeView, identity.ScopeImport, identity.ScopeAdmin)
	session := connect(t, gallery.handler, gallery.key)
	check := func(tool string, input map[string]any, want ...string) string {
		t.Helper()
		text, _, _ := use(t, session, tool, input)
		for _, one := range want {
			if !strings.Contains(text, one) {
				t.Errorf("%s of %v: want %s in %s", tool, input, one, text)
			}
		}
		if strings.Contains(text, gallery.photos) {
			t.Errorf("%s says where the folder is on the server: %s", tool, text)
		}
		return text
	}
	undo := func() {
		t.Helper()
		latest := regexp.MustCompile(`"id":"([^"]+)"`).FindStringSubmatch(check("undo_change", nil, `"about":"setting"`))
		check("undo_change", map[string]any{"change": latest[1]}, "This has been taken back.")
	}
	// known lists the files that may come in.
	known := func() string {
		t.Helper()
		return gallery.query(t, `
			SELECT COALESCE(string_agg(file.path, ' ' ORDER BY file.path), '') FROM carlina.source_objects AS file
			JOIN carlina.source_bindings AS source USING (source_binding_id)
			JOIN carlina.source_selection_decisions AS decision ON decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
			WHERE source.root_reference = 'archive' AND source.state = 'active' AND file.state = 'active' AND decision.action = 'include'`)
	}
	type object = map[string]any

	// Photos that are there leave with a rule, and come back.
	photos := func(want int) {
		t.Helper()
		check("sum_up_photos", nil, fmt.Sprintf(`{"photos":%d}`, want))
	}
	ours := gallery.query(t, `SELECT source_binding_id::text FROM carlina.source_bindings WHERE root_reference = 'photos'`)
	hide := object{"folder": ours, "otherwise": "exclude"}
	photos(2)
	check("change_folder", hide, `"photos_that_leave":1`)
	photos(2)
	hide["expected"] = 1
	check("change_folder", hide, "in effect")
	photos(1)
	undo()
	photos(2)

	check("check_folders", nil, `"path":"/","in":"photos","library":"Photos"`, `{"id":"archive","name":"archive"}`)
	check("check_folders", object{"in": "archive"}, `{"path":"/","folders":["/2024","/Garage","/Phone"]}`)
	check("check_folders", object{"in": "archive", "path": "/../photos"}, "invalid")
	rules, names := []object{{"action": "exclude", "matcher": "prefix", "pattern": "/Garage"}}, []string{"screen*"}
	check("change_folder", object{"rules": rules, "names": names, "try": []string{"/2024/sea.jpg", "/Phone/Screenshots/two.png"}},
		`"/2024/sea.jpg":"include (no rule fits)"`, `"/Phone/Screenshots/two.png":"exclude (rule 2, regex (?i).*/screen[^/]*(/.*)?)"`)
	check("change_folder", object{"names": []string{"Screen*"}, "ignore_case": true, "try": []string{"/Phone/SCREENSHOTS/two.png"}}, `two.png":"exclude`)
	check("change_folder", object{"in": "archive", "path": "/", "names": []string{"2024/Hel"}}, "is not a name")
	check("change_folder", object{"in": "archive", "path": "/", "rules": []object{{"action": "exclude", "matcher": "regex", "pattern": "("}}}, "regex pattern is invalid")
	added := check("change_folder", object{"in": "archive", "path": "/", "rules": rules, "names": names}, "The folder is added")
	archive := regexp.MustCompile(`the ID (\S+),`).FindStringSubmatch(added)[1]
	check("change_folder", object{"in": "archive", "path": "/"}, "in the gallery already. Its ID is "+archive)
	gallery.scan(t)
	if files := known(); files != "/2024/sea.jpg" {
		t.Errorf("these may come in: %s", files)
	}
	check("check_folders", object{"folder": archive}, `"matcher":"prefix","pattern":"/Garage"`, `"pattern":"(?i).*/screen[^/]*(/.*)?"`, `"otherwise":"include"`)

	// Other rules only take effect with the right number.
	other := object{"folder": archive, "names": names}
	check("change_folder", other, `"photos_that_come":1`, `"some_that_come":[{"path":"/Garage/camera.jpg"}]`, "Nothing has changed yet", "expected: 1.")
	other["expected"] = 2
	check("change_folder", other, "Nothing has changed yet")
	if files := known(); files != "/2024/sea.jpg" {
		t.Errorf("too early, these may come in: %s", files)
	}
	other["expected"] = 1
	check("change_folder", other, "The new rules are in effect.")
	if files := known(); files != "/2024/sea.jpg /Garage/camera.jpg" {
		t.Errorf("these may come in: %s", files)
	}
	// The folder is not as it was added any more, so adding it cannot be taken back.
	adding := regexp.MustCompile(`"id":"([^"]+)"`).FindAllStringSubmatch(check("undo_change", nil), -1)[1][1]
	check("undo_change", object{"change": adding}, "changed or taken back since")
	if known() == "" {
		t.Error("the folder is gone")
	}
	undo()
	if files := known(); files != "/2024/sea.jpg" {
		t.Errorf("with the rules before, these may come in: %s", files)
	}

	// A folder that comes back has its rules, and the same photos.
	photo := func() string {
		t.Helper()
		return gallery.query(t, `SELECT source_object_id::text FROM carlina.source_objects WHERE path = '/2024/sea.jpg' AND state = 'active'`)
	}
	before := photo()
	testsupport.Exec(t, gallery.pool, `UPDATE carlina.source_bindings SET photos = 5 WHERE source_binding_id = $1::uuid`, archive)
	check("change_folder", object{"folder": archive, "do": "remove"}, "5 photos of this folder would leave", "expected: 5.")
	check("change_folder", object{"folder": archive, "do": "remove", "expected": 5}, "have left the gallery")
	undo()
	gallery.scan(t)
	if after := photo(); after != before || known() != "/2024/sea.jpg" {
		t.Errorf("the photo %s is now %s, and these may come in: %s", before, after, known())
	}

	check("change_folder", object{"folder": archive, "do": "scan"}, "does this now")
	check("change_folder", object{"folder": archive, "do": "retry"}, "does this now")
	check("change_folder", object{"folder": archive, "do": "stop"}, "no new rules")
	check("change_folder", object{"folder": archive}, "say what is to change")
}

// The server's own folders are for administrators, also through a program.
func TestAProgramOfSomebodyElseSeesNoServerFolders(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeImport)
	session := connect(t, gallery.handler, gallery.key)
	for _, test := range []struct {
		tool  string
		input map[string]any
		want  string
	}{
		{"check_folders", nil, `"places":[]`},
		{"check_folders", map[string]any{"in": "photos"}, "not available to the current user"},
		{"change_folder", map[string]any{"in": "photos", "path": "/"}, "not available to the current user"},
		{"change_folder", map[string]any{"in": "missing", "path": "/"}, "not available to the current user"},
	} {
		if text, _, _ := use(t, session, test.tool, test.input); !strings.Contains(text, test.want) {
			t.Errorf("%s of %v: %s", test.tool, test.input, text)
		}
	}
	if response := gallery.send(gallery.key, http.MethodGet, "/api/v1/sources/local-roots", ""); response.Code != http.StatusForbidden {
		t.Errorf("the address itself: %d %s", response.Code, response.Body)
	}
}
