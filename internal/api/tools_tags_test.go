package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

func (service *stubTagsService) TakeBack(_ context.Context, actor tags.Actor, entry changelog.Entry) error {
	service.taxonomyActor, service.takenBack = actor, entry.ID
	return service.taxonomyErr
}

// someTags has a group with a few tags, of which one is hidden and one is a part of
// another, and two with the same name.
func someTags() tags.TaxonomyStatus {
	id := func(number int) string { return authTestUUID(70 + number) }
	return tags.TaxonomyStatus{Generation: 7, Nodes: []tags.TaxonomyNode{
		{ID: id(0), Label: "subject"}, {ID: id(1), Label: "Scene"},
		{ID: id(2), ParentID: id(0), Label: "Ship", Description: "<b>at sea</b>"},
		{ID: id(3), ParentID: id(2), Label: "Boat", Deprecated: true, Merged: true},
		{ID: id(4), ParentID: id(0), Label: "Żaba", Deprecated: true},
		{ID: id(5), ParentID: id(0), Label: "Orange"}, {ID: id(6), ParentID: id(1), Label: "Orange"},
		{ID: id(7), ParentID: id(1), Label: "Ship", Deprecated: true},
	}}
}

func TestChangesOfTagsBecomeSteps(t *testing.T) {
	t.Parallel()
	list := tagList{7, someTags().Nodes}
	subject, scene, ship, boat, frog := authTestUUID(70), authTestUUID(71), authTestUUID(72), authTestUUID(73), authTestUUID(74)
	node := func(operation, id string) string {
		return `{"node_id":"` + id + `","operation":"` + operation + `"}`
	}
	for change, want := range map[string]string{
		`{"name":" Harbour ","below":"SUBJECT"}`:                       `[{"label":"Harbour","operation":"create","parent_node_id":"` + subject + `"}]`,
		`{"name":"Harbour","below":"ship","description":"with ships"}`: `[{"description":"with ships","label":"Harbour","operation":"create","parent_node_id":"` + ship + `"}]`,
		`{"tag":"ship","name":"Vessel"}`:                               `[{"label":"Vessel","node_id":"` + ship + `","operation":"rename"}]`,
		`{"tag":"ship","description":""}`:                              `[{"description":"","node_id":"` + ship + `","operation":"describe"}]`,
		`{"tag":"Z\u0307aba","hidden":false}`:                          `[` + node("reactivate", frog) + `]`,
		`{"tag":"` + ship + `","hidden":true}`:                         `[` + node("deprecate", ship) + `]`,
		`{"tag":"ship","merge_into":"` + frog + `"}`:                   `[{"into_node_id":"` + frog + `","node_id":"` + ship + `","operation":"merge"}]`,
		`{"tag":"boat","below":"scene","hidden":false}`:                `[` + node("reactivate", boat) + `,{"node_id":"` + boat + `","operation":"move","parent_node_id":"` + scene + `"}]`,
		`{"tag":"żaba","below":"scene","hidden":false}`:                `[{"node_id":"` + frog + `","operation":"move","parent_node_id":"` + scene + `"},` + node("reactivate", frog) + `]`,

		`{"tag":"ship"}`:                "say what is to change",
		`{"name":"Harbour"}`:            `and "below" for`,
		`{"below":"ship"}`:              `a new tag needs a "name"`,
		`{"tag":"whale","hidden":true}`: `there is no tag "whale"`,

		`{"name":"Harbour","below":"ship","hidden":false}`:      `[{"label":"Harbour","operation":"create","parent_node_id":"` + ship + `"}]`,
		`{"name":"Harbour","below":"ship","hidden":true}`:       "a new tag cannot be hidden or a part of another one",
		`{"name":"Harbour","below":"ship","merge_into":"ship"}`: "a new tag cannot be hidden or a part of another one",
		`{"tag":"ship","below":"Orange"}`:                       `there are 2 tags with the name "Orange"`,
		`{"tag":"ship","merge_into":"whale"}`:                   `there is no tag "whale"`,
	} {
		var input tagChange
		if err := json.Unmarshal([]byte(change), &input); err != nil {
			t.Fatal(err)
		}
		steps, err := input.steps(list)
		text, _ := json.Marshal(steps)
		if got := string(text); err == nil && got != want || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %s, %v, want %s", change, got, err, want)
		}
	}
}

func TestAProgramSeesAndChangesTheTagList(t *testing.T) {
	t.Parallel()
	dependencies := mcpDependencies(identity.ScopeTagList)
	service := &stubTagsService{taxonomy: someTags(), taxonomyApply: tags.TaxonomyStatus{Generation: 8, Nodes: someTags().Nodes}}
	dependencies.Tags = service
	session := connect(t, New(dependencies), authTestKey)
	text, _, _ := use(t, session, "change_tag_list", map[string]any{})
	if want := `{"groups":[{"name":"subject","tags":[{"name":"Ship","id":"` + authTestUUID(72) + `","description":"\u003cb\u003eat sea\u003c/b\u003e","tags":[{"name":"Boat","merged":true}]},` +
		`{"name":"Żaba","hidden":true},{"name":"Orange","id":"` + authTestUUID(75) + `"}]},{"name":"Scene","tags":[{"name":"Orange","id":"` + authTestUUID(76) + `"},` +
		`{"name":"Ship","id":"` + authTestUUID(77) + `","hidden":true}]}]}`; !strings.Contains(text, want) {
		t.Errorf("the list is %s, want %s", text, want)
	}

	text, _, failed := use(t, session, "change_tag_list", map[string]any{"changes": []any{
		map[string]any{"tag": "Orange", "hidden": true}, map[string]any{"tag": "Ship", "hidden": true}}})
	if !failed || !strings.HasPrefix(text, `change 1: there are 2 tags with the name "Orange"`) || service.taxonomyApplyCalls != 0 {
		t.Errorf("a wrong change: %s", text)
	}
	text, _, failed = use(t, session, "change_tag_list", map[string]any{"changes": []any{
		map[string]any{"tag": "Ship", "name": "Vessel", "description": "large"}, map[string]any{"tag": "whale", "hidden": true}}})
	if !failed || text != "change 2: there is no tag \"whale\". What comes before it is done\n" || service.taxonomyApplyCalls != 2 ||
		service.taxonomyInput.Operation != tags.TaxonomyDescribe || service.taxonomyInput.ExpectedGeneration != 8 || service.taxonomyInput.Description != "large" {
		t.Errorf("the second one is wrong: %s, after %d steps, the last %+v", text, service.taxonomyApplyCalls, service.taxonomyInput)
	}
	service.taxonomyApplyErr = tags.Problem("tags are at most 8 levels deep")
	if text, _, failed = use(t, session, "change_tag_list", map[string]any{"changes": []any{map[string]any{"tag": "ship", "below": "scene"}}}); !failed ||
		!strings.HasPrefix(text, "change 1: tags are at most 8 levels deep.") {
		t.Errorf("a change that cannot be: %s", text)
	}

	person := programStub(identity.SystemRoleUser, identity.ScopeTagList)
	person.memberships = []identity.Membership{{LibraryID: "a", LibraryName: "Home"}, {LibraryID: "b", LibraryName: "Club"}}
	dependencies.Identity = person
	if text, _, failed = use(t, connect(t, New(dependencies), authTestKey), "change_tag_list", map[string]any{}); !failed || !strings.Contains(text, `"Home" is a. "Club" is b.`) {
		t.Errorf("with two libraries: %s", text)
	}
}

func TestTheNewStepsOfTheTagList(t *testing.T) {
	t.Parallel()
	one, two := authTestUUID(20), authTestUUID(21)
	for body, want := range map[string]*tags.TaxonomyInput{
		`"operation":"merge","node_id":"` + one + `","into_node_id":"` + two + `"`:                     {Operation: tags.TaxonomyMerge, NodeID: one, ParentNodeID: two},
		`"operation":"describe","node_id":"` + one + `","description":""`:                              {Operation: tags.TaxonomyDescribe, NodeID: one},
		`"operation":"create","parent_node_id":"` + one + `","label":"Sea","description":"salt water"`: {Operation: tags.TaxonomyCreate, ParentNodeID: one, Label: "Sea", Description: "salt water"},
		`"operation":"merge","node_id":"` + one + `","parent_node_id":"` + two + `"`:                   nil,
		`"operation":"merge","node_id":"` + one + `"`:                                                  nil,
		`"operation":"describe","node_id":"` + one + `"`:                                               nil,
		`"operation":"describe","node_id":"` + one + `","description":null`:                            nil,
		`"operation":"create","parent_node_id":"` + one + `","label":"Sea","text":"salt water"`:        nil,
		`"operation":"rename","node_id":"` + one + `","label":"Sea","description":"salt water"`:        nil,
		`"operation":"undo"`: nil,
	} {
		service := &stubTagsService{}
		handler := New(Dependencies{Identity: authenticatedStub(identity.SystemRoleUser), Tags: service, Logger: slog.New(slog.DiscardHandler)})
		request := authenticatedRequest(http.MethodPost, "/api/v1/libraries/"+authTestUUID(9)+"/taxonomy/commands", `{"expected_generation":2,`+body+`}`, true)
		request.Header.Set("Idempotency-Key", "once")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if want == nil {
			if response.Code != http.StatusBadRequest || service.taxonomyApplyCalls != 0 {
				t.Errorf("%s: %d %s", body, response.Code, response.Body)
			}
			continue
		}
		want.LibraryID, want.ExpectedGeneration, want.IdempotencyKey = authTestUUID(9), 2, "once"
		if response.Code != http.StatusOK || service.taxonomyInput != *want {
			t.Errorf("%s: %d %s, %+v", body, response.Code, response.Body, service.taxonomyInput)
		}
	}
}
