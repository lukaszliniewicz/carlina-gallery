package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
)

type stubQueue struct {
	err  error
	last string
	// batches are for programs, one after the other, and outcomes for what they hand in.
	batches  []queue.Batch
	outcomes []queue.Outcome
	// model is that of every claim. Without one, nobody knows the claim any more.
	model string
}

func (stub *stubQueue) did(format string, arguments ...any) error {
	stub.last = strings.TrimPrefix(stub.last+", "+fmt.Sprintf(format, arguments...), ", ")
	return stub.err
}

func (stub *stubQueue) Entries(context.Context, string) ([]queue.Entry, error) {
	return []queue.Entry{}, stub.did("entries")
}

func (stub *stubQueue) Entry(_ context.Context, _, id string) (queue.Entry, error) {
	return queue.Entry{ID: id, Working: []queue.Working{}}, stub.did("entry %s", id)
}

func (stub *stubQueue) Forecast(_ context.Context, _ string, order queue.Order) (queue.Forecast, error) {
	return queue.Forecast{Photos: 300, Finished: 40, Samples: []photolist.Photo{}}, stub.did("forecast %s", order.Name)
}

func (stub *stubQueue) Add(_ context.Context, actor queue.Actor, order queue.Order, expected int) (string, error) {
	text, err := json.Marshal(order)
	if err != nil {
		return "", err
	}
	return "new", stub.did("add %s with %d for %t", text, expected, actor.SessionID != "" && actor.CSRFHash != "")
}

func (stub *stubQueue) Change(_ context.Context, _ queue.Actor, id string, change queue.Change) error {
	text, err := json.Marshal(change)
	if err != nil {
		return err
	}
	return stub.did("change %s %s", id, text)
}

func (stub *stubQueue) Retry(_ context.Context, _ queue.Actor, id string) (int, error) {
	return 1, stub.did("retry %s", id)
}

func (stub *stubQueue) Remove(_ context.Context, _ queue.Actor, id string, discard bool) error {
	return stub.did("remove %s, discard %t", id, discard)
}

func (stub *stubQueue) Results(_ context.Context, _, id, state, after string) (queue.Results, error) {
	return queue.Results{Photos: []queue.Result{}, Next: "more"}, stub.did("results %s %s %s", id, state, after)
}

func (stub *stubQueue) TryAgain(_ context.Context, provider string) error {
	return stub.did("try %s again", provider)
}

func (stub *stubQueue) Decide(_ context.Context, _ queue.Actor, decision queue.Decision) error {
	return stub.did("decide %+v", decision)
}

func (stub *stubQueue) Next(_ context.Context, worker queue.Worker, wanted queue.Wanted) (queue.Batch, error) {
	batch := queue.Batch{Photos: []queue.Task{}}
	if len(stub.batches) > 0 {
		batch, stub.batches = stub.batches[0], stub.batches[1:]
	}
	return batch, stub.did("next %q for %s, %d for %d minutes", wanted.Entry, worker.Model, wanted.Photos, wanted.Minutes)
}

func (stub *stubQueue) Claimed(context.Context, queue.Worker, string) (entry, model string, err error) {
	if stub.model == "" {
		return "", "", stub.err
	}
	return "1", stub.model, stub.err
}

func (stub *stubQueue) HandIn(_ context.Context, _ queue.Worker, claim string, answers []queue.Answer) ([]queue.Outcome, error) {
	text, err := json.Marshal(answers)
	if err != nil {
		return nil, err
	}
	return stub.outcomes, stub.did("hand in %s %s", claim, text)
}

func (stub *stubQueue) Keep(_ context.Context, _ queue.Worker, claim string, minutes int) (int, error) {
	return 8, stub.did("keep %s %d", claim, minutes)
}

func (stub *stubQueue) GiveBack(_ context.Context, _ queue.Worker, claim string, minutes int, numbers ...int) error {
	return stub.did("give back %s %v for %d", claim, numbers, minutes)
}

func askQueue(t *testing.T, stub *stubQueue, person *stubIdentityService, method, address, body string, csrf bool) *httptest.ResponseRecorder {
	t.Helper()
	handler := New(Dependencies{
		Config:   config.Config{Environment: "test", WebDirectory: t.TempDir()},
		Identity: person, Photos: &stubPhotoLists{}, Queue: stub, AISettings: &stubAISettings{}, Consents: &stubConsents{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return authTestNow },
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, authenticatedRequest(method, "/api/v1/queue"+address, body, csrf))
	return response
}

func member(systemRole, role string) *stubIdentityService {
	person := authenticatedStub(systemRole)
	if role != "" {
		person.memberships = []identity.Membership{{LibraryID: "l", Role: role}}
	}
	return person
}

// The requests are those that the page sends.
func TestTheQueueDoesWhatThePageAsks(t *testing.T) {
	t.Parallel()
	const (
		order = `"name":"Hel","selection":{"album":"hel"},"details":["caption"],"writer":%s,"language":"en","facts":["date"],"size":"medium","trial":50,"live":false,"again":false`
		entry = `{"id":"%s","name":"","selection":null,"details":null,"writer":"programs","language":"","facts":null,"size":"","trial":null,"live":false,"again":false,"by":{"id":"","name":""},"may":{"change":false},"state":"","photos":0,"done":0,"skipped":0,"failed":0,"working":[]}`
		still = `"Name":null,"Instructions":null,`
	)
	programs, provider := fmt.Sprintf(order, `"programs"`), fmt.Sprintf(order, `{"provider":"far","model":"flash"}`)
	for _, test := range []struct{ method, address, body, want, answer string }{
		{"GET", "", "", "entries", `{"entries":[],"writers":[{"provider":"far","name":"Example","models":["flash"],"allowed":{"l":true}}]}`},
		{"GET", "/tags", "", "", `{"tags":[]}`},
		{"GET", "/1/photos?state=done&after=x", "", "results 1 done x", `{"photos":[],"next":"more"}`},
		{"POST", "", "{" + programs + "}", "forecast Hel", `{"photos":300,"finished":40,"samples":[]}`},
		{"POST", "", "{" + programs + `,"expected":300}`, "add {" + programs + "} with 300 for true, entry new", fmt.Sprintf(entry, "new")},
		{"POST", "", "{" + provider + `,"expected":300}`, "add {" + provider + "} with 300 for true, entry new", fmt.Sprintf(entry, "new")},
		{"PATCH", "/1", `{"state":"paused"}`, "change 1 {" + still + `"Paused":true,"GoOn":false,"Place":"","Writer":null}, entry 1`, fmt.Sprintf(entry, "1")},
		{"PATCH", "/1", `{"state":"running","place":"first"}`, "change 1 {" + still + `"Paused":false,"GoOn":false,"Place":"first","Writer":null}, entry 1`, fmt.Sprintf(entry, "1")},
		{"PATCH", "/1", `{"trial":null}`, "change 1 {" + still + `"Paused":null,"GoOn":true,"Place":"","Writer":null}, entry 1`, fmt.Sprintf(entry, "1")},
		{"PATCH", "/1", `{"name":"Sea","instructions":"","writer":"programs"}`,
			`change 1 {"Name":"Sea","Instructions":"","Paused":null,"GoOn":false,"Place":"","Writer":"programs"}, entry 1`, fmt.Sprintf(entry, "1")},
		{"DELETE", "/1?results=keep", "", "remove 1, discard false", ""},
		{"DELETE", "/1?results=discard", "", "remove 1, discard true", ""},
		{"POST", "/1/retry", "{}", "retry 1, entry 1", fmt.Sprintf(entry, "1")},
		{"POST", "/tags", `{"name":"kite","as":"new"}`, "decide {Name:kite Tag: Ignore:false KnownOnly:false}", ""},
		{"POST", "/tags", `{"name":"kite","as":"ignore"}`, "decide {Name:kite Tag: Ignore:true KnownOnly:false}", ""},
		{"POST", "/tags", `{"name":"ship","as":{"tag":"b"}}`, "decide {Name:ship Tag:b Ignore:false KnownOnly:false}", ""},
	} {
		name := test.method + " " + test.address + " " + test.body
		stub := &stubQueue{}
		response := askQueue(t, stub, member(identity.SystemRoleUser, identity.MembershipRoleContributor), test.method, test.address, test.body, true)
		if status := map[bool]int{true: http.StatusNoContent, false: http.StatusOK}[test.answer == ""]; response.Code != status ||
			strings.TrimSpace(response.Body.String()) != test.answer || stub.last != test.want {
			t.Errorf("%s: %d %s, asked for %q", name, response.Code, response.Body, stub.last)
		}
		if test.method != "GET" {
			stub := &stubQueue{}
			if response := askQueue(t, stub, member(identity.SystemRoleUser, identity.MembershipRoleOwner), test.method, test.address, test.body, false); response.Code != http.StatusForbidden || stub.last != "" {
				t.Errorf("%s from another site: %d, %q", name, response.Code, stub.last)
			}
		}
		stub = &stubQueue{}
		if response := askQueue(t, stub, member(identity.SystemRoleUser, identity.MembershipRoleViewer), test.method, test.address, test.body, true); response.Code != http.StatusForbidden || stub.last != "" {
			t.Errorf("%s from a viewer: %d, %q", name, response.Code, stub.last)
		}
		if response := askQueue(t, &stubQueue{}, member(identity.SystemRoleAdmin, ""), test.method, test.address, test.body, true); response.Code/100 != 2 {
			t.Errorf("%s from an administrator without a library: %d %s", name, response.Code, response.Body)
		}
		if test.want != "" {
			if response := askQueue(t, &stubQueue{err: queue.ErrNotFound}, member(identity.SystemRoleUser, identity.MembershipRoleOwner), test.method, test.address, test.body, true); response.Code != http.StatusNotFound {
				t.Errorf("%s for an entry that is gone: %d", name, response.Code)
			}
		}
	}
}

func TestTheQueueRefusesNonsense(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ method, address, body, want string }{
		{"POST", "", `{"name":"a","writer":{},"expected":1}`, "invalid_json"},
		{"POST", "", `{"name":"a","writer":null,"expected":1}`, "invalid_json"},
		{"POST", "", `{"name":"a","writer":{"provider":"near","model":"flash"},"expected":1}`, "no such provider"},
		{"POST", "", `{"name":"a","writer":{"provider":"far","model":"other"},"expected":1}`, "no such provider"},
		{"POST", "", `{"name":"a","colour":"red"}`, "invalid_json"},
		{"PATCH", "/1", `{"state":"finished"}`, "the state can be changed"},
		{"PATCH", "/1", `{"trial":20}`, "a trial can only be ended"},
		{"PATCH", "/1", `{"writer":{"provider":"near","model":"flash"}}`, "no such provider"},
		{"DELETE", "/1", "", "what becomes of the results"},
		{"POST", "/tags", `{"name":"kite","as":"tag"}`, "a name becomes"},
		{"POST", "/tags", `{"name":"kite"}`, "a name becomes"},
		{"GET", "/1/photos?state=done&page=2", "", "unknown or repeated"},
	} {
		stub := &stubQueue{}
		response := askQueue(t, stub, member(identity.SystemRoleUser, identity.MembershipRoleOwner), test.method, test.address, test.body, true)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), test.want) || stub.last != "" {
			t.Errorf("%s %s %s: %d %s, %q", test.method, test.address, test.body, response.Code, response.Body, stub.last)
		}
	}
	response := askQueue(t, &stubQueue{err: photolist.OtherNumber(301)}, member(identity.SystemRoleUser, identity.MembershipRoleOwner), "POST", "", `{"name":"a","writer":"programs","expected":300}`, true)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), `"other_number"`) || !strings.Contains(response.Body.String(), `"photos":301`) {
		t.Errorf("another number of photos: %d %s", response.Code, response.Body)
	}
}

func (stub *stubAISettings) Describers(context.Context) ([]providers.VisionProvider, error) {
	return []providers.VisionProvider{{Key: "far", DisplayName: "Example", Models: []string{"flash"}}}, stub.err
}

func (lists *stubPhotoLists) Proposed(context.Context, string) ([]photolist.Proposed, error) {
	return []photolist.Proposed{}, lists.err
}
