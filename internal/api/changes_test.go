package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// stubChangeLog has a change of photos (60) and one of an album (61).
type stubChangeLog struct {
	asked  changelog.Actor
	before string
	err    error
	done   string
}

func (stub *stubChangeLog) Page(_ context.Context, actor changelog.Actor, before string) (changelist.Page, error) {
	stub.asked, stub.before = actor, before
	return changelist.Page{Changes: []changelist.Change{{
		ID: authTestUUID(60), About: changelog.Photos, Change: json.RawMessage(`{"add_tags":["t"]}`), Names: map[string]string{"t": "Sea"},
		Photos: 3, Undo: "possible", Sample: []photolist.Photo{},
	}}}, stub.err
}

func (stub *stubChangeLog) Files(_ context.Context, actor changelog.Actor, before string) (changelist.Page, error) {
	stub.asked, stub.before = actor, before
	return changelist.Page{Changes: []changelist.Change{{
		ID: authTestUUID(66), About: changelog.Folder, Change: json.RawMessage(`{"what":"created","name":"Beach"}`), Person: &changelist.Person{ID: "p", Name: "Ann"},
		Undo: "possible", Sample: []photolist.Photo{},
	}}}, stub.err
}

func (stub *stubChangeLog) Find(_ context.Context, actor changelog.Actor, id string) (changelog.Entry, error) {
	stub.asked = actor
	switch id {
	case authTestUUID(60):
		return changelog.Entry{ID: "photos", About: changelog.Photos}, stub.err
	case authTestUUID(61):
		return changelog.Entry{ID: "album", About: changelog.Album}, stub.err
	case authTestUUID(63):
		return changelog.Entry{ID: "tag", About: changelog.Tag}, stub.err
	case authTestUUID(65):
		return changelog.Entry{ID: "step", About: changelog.Person}, stub.err
	case authTestUUID(66):
		return changelog.Entry{ID: "folder", About: changelog.Folder}, stub.err
	case authTestUUID(67):
		return changelog.Entry{ID: "rules", About: changelog.Setting, Undo: []changelog.Step{{Change: json.RawMessage(`{"of":"rules","id":"s","before":"old","after":"new"}`)}}}, stub.err
	case authTestUUID(64):
		return changelog.Entry{ID: "setting", About: changelog.Setting, Undo: []changelog.Step{{Change: json.RawMessage(`{"of":"search_model","before":"old","after":"new"}`)}}}, stub.err
	}
	return changelog.Entry{}, photolist.ErrNotFound
}

func (stub *stubChangeLog) Done(_ context.Context, entry changelog.Entry) error {
	stub.done = entry.ID
	return stub.err
}

func TestTheLogOfPrograms(t *testing.T) {
	t.Parallel()
	const undo = "/undo"
	photos, album := "/api/v1/changes/"+authTestUUID(60)+undo, "/api/v1/changes/"+authTestUUID(61)+undo
	for name, test := range map[string]struct {
		method, address, body string
		err                   error
		status                int
		answer, last          string
	}{
		"the list":             {"GET", "/api/v1/changes", "", nil, 200, `{"changes":[{"id":"` + authTestUUID(60) + `","at":"0001-01-01T00:00:00Z","program":null,"photos":3,"refused":0,"sample":[],"undo":"possible","about":"photos","change":{"add_tags":["t"]},"names":{"t":"Sea"}}]}`, ""},
		"photos":               {"POST", photos, "{}", nil, 200, `{"changed":2,"unchanged":0,"refused":[],"refused_total":0,"pending":false}`, "take back photos in " + authTestUUID(1)},
		"an album":             {"POST", album, "{}", nil, 200, `{"changed":0,"unchanged":0,"refused":[],"refused_total":0,"pending":false}`, `take back album with "PROGRAM"`},
		"files":                {"GET", "/api/v1/changes?files=true", "", nil, 200, `"person":{"id":"p","name":"Ann"},`, ""},
		"files or not":         {"GET", "/api/v1/changes?files=maybe", "", nil, 400, `"invalid_query"`, ""},
		"a tag":                {"POST", "/api/v1/changes/" + authTestUUID(63) + undo, "{}", nil, 200, `{"changed":0,"unchanged":0,"refused":[],"refused_total":0,"pending":false}`, "tag"},
		"somebody in photos":   {"POST", "/api/v1/changes/" + authTestUUID(65) + undo, "{}", nil, 200, `{"changed":0,"unchanged":0,"refused":[],"refused_total":0,"pending":false}`, "undo step with IS_PROGRAM"},
		"somebody else":        {"POST", "/api/v1/changes/" + authTestUUID(62) + undo, "{}", nil, 404, `"not_found"`, ""},
		"changed since":        {"POST", photos, "{}", changelog.ErrChangedSince, 409, `"changed_since"`, ""},
		"a key that has ended": {"POST", album, "{}", changelog.ErrEnded, 401, `"authentication_required"`, ""},
		"more than nothing":    {"POST", photos, `{"photos":[]}`, nil, 400, `"invalid_json"`, ""},
	} {
		for _, program := range []string{"", authTestUUID(1)} {
			log, albums, changes, tags, people := &stubChangeLog{err: test.err}, &stubAlbums{}, &stubPhotoChanges{}, &stubTagsService{}, &stubPeople{}
			request := authenticatedRequest(test.method, test.address, test.body, true)
			if program != "" {
				request = programRequest(test.method, test.address, test.body)
			}
			response := httptest.NewRecorder()
			New(Dependencies{Identity: programStub(identity.SystemRoleAdmin, identity.ScopeOrganise), ChangeLog: log, Albums: albums, PhotoChanges: changes, Tags: tags, People: people,
				Logger: slog.New(slog.DiscardHandler)}).ServeHTTP(response, request)
			if response.Code != test.status || !strings.Contains(response.Body.String(), test.answer) {
				t.Errorf("%s: status %d, %s", name, response.Code, response.Body)
			}
			last := strings.NewReplacer("IS_PROGRAM", strconv.FormatBool(program != ""), "PROGRAM", program).Replace(test.last)
			if got := albums.last + changes.last + tags.takenBack + people.last; got != last {
				t.Errorf("%s: %q, want %q", name, got, last)
			}
			who := changelog.Actor{UserID: authTestUUID(4), ProgramID: program}
			if program == "" {
				who.SessionID = authTestUUID(1)
			}
			if test.status != http.StatusBadRequest && log.asked != who {
				t.Errorf("%s: %+v has asked", name, log.asked)
			}
		}
	}
}

func TestTheModelForSearchIsPutBack(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		scope  identity.Scope
		models search.SearchModels
		status int
		calls  []string
	}{
		"in use":             {identity.ScopeAdmin, search.SearchModels{SpaceID: "new"}, http.StatusOK, []string{"models", "choose old"}},
		"on its way":         {identity.ScopeAdmin, search.SearchModels{SpaceID: "old", NextSpaceID: "new"}, http.StatusOK, []string{"models", "choose old"}},
		"changed since":      {identity.ScopeAdmin, search.SearchModels{SpaceID: "other"}, http.StatusConflict, []string{"models"}},
		"with less of a key": {identity.ScopeImport, search.SearchModels{SpaceID: "new"}, http.StatusForbidden, nil},
	} {
		models := &stubAISettings{models: test.models}
		handler := New(Dependencies{Identity: programStub(identity.SystemRoleAdmin, test.scope), ChangeLog: &stubChangeLog{}, AISettings: models, Logger: slog.New(slog.DiscardHandler)})
		if response := serve(handler, programRequest(http.MethodPost, "/api/v1/changes/"+authTestUUID(64)+"/undo", "{}")); response.Code != test.status || !slices.Equal(models.calls, test.calls) {
			t.Errorf("%s: %d %s, %q", name, response.Code, response.Body, models.calls)
		}
	}
}

// With many photos, the rules from before only take effect later, and somebody can stop them.
func TestRulesOfAFolderAreOnlyBackWhenTheyTakeEffect(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		result  source.SelectionActivationResult
		pending bool
		text    string
	}{
		"at once": {source.SelectionActivationResult{Activated: true}, false, "This has been taken back."},
		"later":   {source.SelectionActivationResult{Activation: &source.SelectionActivationWork{State: "queued"}}, true, "take effect all at once in a few minutes"},
	} {
		dependencies := mcpDependencies(identity.ScopeImport)
		log, sources := &stubChangeLog{}, &stubSourceService{activationResult: test.result, selectionState: source.SelectionState{ActivePolicy: source.SelectionPolicyVersion{ID: "new"}, SelectionGeneration: 3}}
		dependencies.ChangeLog, dependencies.Sources = log, sources
		handler := New(dependencies)
		response := serve(handler, programRequest(http.MethodPost, "/api/v1/changes/"+authTestUUID(67)+"/undo", "{}"))
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"pending":true`) != test.pending || (log.done == "") != test.pending {
			t.Errorf("%s: %d %s, and done is %q", name, response.Code, response.Body, log.done)
		}
		if sources.activateSelectionPolicyID != "old" || sources.activateSelectionExpected == nil || *sources.activateSelectionExpected != 3 {
			t.Errorf("%s: %q takes effect in place of %v", name, sources.activateSelectionPolicyID, sources.activateSelectionExpected)
		}
		if text, _, _ := use(t, connect(t, handler, authTestKey), "undo_change", map[string]any{"change": authTestUUID(67)}); !strings.Contains(text, test.text) {
			t.Errorf("%s: %s", name, text)
		}
	}
}
