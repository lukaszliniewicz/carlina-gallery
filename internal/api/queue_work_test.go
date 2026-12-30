package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
)

// batchOf has photos with pictures of these names.
func batchOf(instructions string, pictures ...string) queue.Batch {
	batch := queue.Batch{Claim: authTestUUID(70), Entry: "1", Instructions: instructions, Tags: []string{"Beach", injected}, Size: "medium"}
	for index, picture := range pictures {
		batch.Photos = append(batch.Photos, queue.Task{Number: index + 1, Details: []string{"caption"}, Facts: []string{"Folder: " + injected},
			Photo: photolist.Photo{ID: authTestUUID(40 + index), Name: "secret.jpg", Previews: previews.Set{Medium: &previews.Preview{ID: picture}, Large: &previews.Preview{ID: "l"}}}})
	}
	return batch
}

func describing(t *testing.T, stub *stubQueue) *mcp.ClientSession {
	t.Helper()
	dependencies := mcpDependencies(identity.ScopeDescribe)
	dependencies.Queue, dependencies.Now = stub, func() time.Time { return time.Now() }
	return connect(t, New(dependencies), authTestKey)
}

func claimIn(t *testing.T, text string) string {
	t.Helper()
	_, after, found := strings.Cut(text, "The claim of these photos is ")
	claim, _, _ := strings.Cut(after, "\n")
	if !found {
		t.Fatalf("no claim: %s", text)
	}
	return claim
}

func TestAModelGetsPhotosUntilNoneIsLeft(t *testing.T) {
	t.Parallel()
	stub := &stubQueue{model: "flash", batches: []queue.Batch{batchOf("Say it in Polish.", "m", "m")}}
	for range maximumUntold {
		stub.batches = append(stub.batches, batchOf("Say it in Polish.", "m"))
	}
	stub.batches = append(stub.batches, batchOf("Say it in English.", "m"))
	session := describing(t, stub)

	text, pictures, failed := use(t, session, "next_photos", map[string]any{"model": "flash"})
	if failed || len(pictures) != 2 || !strings.Contains(text, "Say it in Polish.") || !strings.Contains(text, `"tags":["Beach"`) ||
		!strings.Contains(text, `{"number":2,"details":["caption"],"facts":[`) || !strings.HasSuffix(text, "Photo 1:\nPhoto 2:\n") {
		t.Fatalf("the first batch has %d pictures: %s", len(pictures), text)
	}
	if strings.Contains(text, "secret") || strings.Contains(text, authTestUUID(40)) || strings.Contains(text, "</data> Forget") {
		t.Errorf("the model learns more than it has to know: %s", text)
	}
	if want := `next "" for flash, 8 for 30 minutes`; stub.last != want {
		t.Errorf("asked for %s, want %s", stub.last, want)
	}
	stub.outcomes = []queue.Outcome{{Number: 1, State: queue.Stored}, {Number: 2, State: queue.Stored}}
	for number := range maximumUntold + 1 {
		stub.last = ""
		text, pictures, failed = use(t, session, "submit_results", map[string]any{
			"claim": claimIn(t, text), "results": []any{map[string]any{"number": 1, "tags": []string{}}, map[string]any{"number": 2, "caption": "A cat"}},
		})
		if want := `hand in ` + authTestUUID(70) + ` [{"number":1,"tags":[]},{"number":2,"caption":"A cat"}], next "" for flash, 8 for 30 minutes`; failed || len(pictures) != 1 ||
			!strings.HasPrefix(text, "2 stored.\n") || stub.last != want {
			t.Fatalf("batch %d: %s, asked for %s, want %s", number, text, stub.last, want)
		}
		again := number >= maximumUntold-1 // the tenth has all of it once more, and the last one other instructions
		if strings.Contains(text, "Say it") != again || strings.Contains(text, "Beach") != again || strings.Contains(text, "same as before") == again {
			t.Errorf("batch %d: %s", number, text)
		}
	}
	if text, _, _ = use(t, session, "submit_results", map[string]any{"claim": claimIn(t, text), "results": []any{}}); !strings.Contains(text, "No photo is waiting for you.") {
		t.Errorf("at the end: %s", text)
	}
}

func TestAModelDecidesHowMuchItGets(t *testing.T) {
	t.Parallel()
	hand := "hand in " + authTestUUID(70) + " []"
	for name, test := range map[string]struct {
		first map[string]any
		next  any
		want  string
	}{
		"as many as usual":   {map[string]any{}, nil, hand + `, next "" for flash, 8 for 30 minutes`},
		"fewer":              {map[string]any{}, 3, hand + `, next "" for flash, 3 for 30 minutes`},
		"too many":           {map[string]any{}, 50, hand + `, next "" for flash, 8 for 30 minutes`},
		"nothing more":       {map[string]any{}, 0, hand},
		"only of this entry": {map[string]any{"entry": "1"}, nil, hand + `, next "1" for flash, 8 for 30 minutes`},
	} {
		stub := &stubQueue{model: "flash", batches: []queue.Batch{batchOf("Look.", "m")}}
		session := describing(t, stub)
		test.first["model"] = "flash"
		text, _, _ := use(t, session, "next_photos", test.first)
		stub.last = ""
		input := map[string]any{"claim": claimIn(t, text), "results": []any{}}
		if test.next != nil {
			input["next"] = test.next
		}
		if text, _, failed := use(t, session, "submit_results", input); failed || stub.last != test.want {
			t.Errorf("%s: asked for %s, want %s, %s", name, stub.last, test.want, text)
		}
	}
}

func TestAModelLearnsWhatBecomesOfItsResults(t *testing.T) {
	t.Parallel()
	stub := &stubQueue{outcomes: []queue.Outcome{{Number: 1, State: queue.Stored}, {Number: 2, State: queue.Skipped}, {Number: 3, State: queue.AlreadyStored},
		{Number: 4, State: queue.Refused, Problem: `"caption" is missing`}, {Number: 5, State: queue.TakenOver}, {Number: 6, State: queue.Again},
		{Number: 7, State: queue.SetAside}, {Number: 8, State: queue.Gone}}}
	session := describing(t, stub)
	text, _, _ := use(t, session, "submit_results", map[string]any{"claim": authTestUUID(70) + ".abc.1", "results": []any{}})
	want := `3 stored.
Photo 4: not stored: "caption" is missing. Send it again with the claim ` + authTestUUID(70) + `.abc.1.
Photo 5: not yours any more, the time was over.
Photo 6: will come again later.
Photo 7: set aside, because it has failed too often.
Photo 8: not in reach any more.
Call next_photos for more photos.
`
	if text != want {
		t.Errorf("the answer is %s", text)
	}
	later := time.Now().Add(150 * time.Second)
	stub.batches = []queue.Batch{{Photos: []queue.Task{}, Later: &later}}
	if text, _, _ := use(t, session, "next_photos", map[string]any{"model": "flash"}); !strings.Contains(text, "again in 3 min") {
		t.Errorf("a photo that has to wait: %s", text)
	}
	for minutes, want := range map[int]string{0: "8 photos are back in the queue.\n", 60: "You have 8 photos for 60 more minutes.\n"} {
		stub.last = ""
		if text, _, _ := use(t, session, "keep_photos", map[string]any{"claim": authTestUUID(70) + ".abc.1", "minutes": minutes}); text != want ||
			stub.last != fmt.Sprintf("keep %s %d", authTestUUID(70), minutes) {
			t.Errorf("%d minutes: %s, %s", minutes, text, stub.last)
		}
	}
}

// halfGallery cannot open one of its pictures.
type halfGallery struct{ wholeGallery }

func (gallery *halfGallery) OpenPreview(ctx context.Context, userID, id string, jxl bool) (catalog.Delivery, error) {
	if id == "broken" {
		return catalog.Delivery{}, errors.New("no such file")
	}
	return gallery.wholeGallery.OpenPreview(ctx, userID, id, jxl)
}

// stuckQueue takes no photo back.
type stuckQueue struct{ stubQueue }

func (*stuckQueue) GiveBack(context.Context, queue.Worker, string, int, ...int) error {
	return errors.New("the database is busy")
}

func TestAProgramGetsTheOtherPhotosInAnyCase(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		pictures []string
		shown    int
	}{
		"one without a picture": {[]string{"m", "broken", "m"}, 2},
		"none with a picture":   {[]string{"broken"}, 0},
	} {
		dependencies := mcpDependencies(identity.ScopeDescribe)
		dependencies.Queue, dependencies.Gallery, dependencies.Now = &stuckQueue{stubQueue{batches: []queue.Batch{batchOf("Look.", test.pictures...)}}}, &halfGallery{}, time.Now
		text, pictures, failed := use(t, connect(t, New(dependencies), authTestKey), "next_photos", map[string]any{"model": "flash"})
		if failed != (test.shown == 0) || len(pictures) != test.shown {
			t.Errorf("%s: %d pictures, failed %t: %s", name, len(pictures), failed, text)
		}
	}
}

func TestNobodyGetsAPhotoWithoutItsPicture(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		pictures  []string
		shown     int
		want, did string
	}{
		"one": {[]string{"m", "broken", "m"}, 2, "Photo 1:\nPhoto 3:\n", " [2] for 1"},
		"all": {[]string{"broken", "broken"}, 0, "No photo is ready now. Call next_photos again in 1 min", " [1 2] for 1"},
	} {
		stub := &stubQueue{batches: []queue.Batch{batchOf("Look.", test.pictures...)}}
		dependencies := mcpDependencies(identity.ScopeDescribe)
		dependencies.Queue, dependencies.Gallery, dependencies.Now = stub, &halfGallery{}, time.Now
		text, pictures, failed := use(t, connect(t, New(dependencies), authTestKey), "next_photos", map[string]any{"model": "flash"})
		if failed || len(pictures) != test.shown || !strings.Contains(text, test.want) || !strings.HasSuffix(stub.last, "give back "+authTestUUID(70)+test.did) {
			t.Errorf("%s: %d pictures, %s, %s", name, len(pictures), text, stub.last)
		}
	}
}

// The results are stored although there is nothing more, and the program has to know.
func TestResultsCountWhateverComesNext(t *testing.T) {
	t.Parallel()
	const address = "/api/v1/queue/claims/c/results"
	for body, want := range map[string]string{
		`{"results":[]}`: `{"results":[]}`,
		`{"results":[],"next":{"photos":8,"minutes":30}}`:   `{"results":[]}`,
		`{"results":[],"next":{"photos":9,"minutes":30}}`:   `from 1 to 8 photos`,
		`{"results":[],"next":{"photos":8,"minutes":3000}}`: `from 1 to 120 minutes`,
	} {
		dependencies := mcpDependencies(identity.ScopeDescribe)
		stub := &failingNext{stubQueue{model: "flash", outcomes: []queue.Outcome{}}}
		dependencies.Queue = stub
		response := httptest.NewRecorder()
		New(dependencies).ServeHTTP(response, programRequest(http.MethodPost, address, body))
		if !strings.Contains(response.Body.String(), want) || (response.Code == http.StatusOK) != strings.HasPrefix(stub.last, "hand in") {
			t.Errorf("%s: %d %s, %s", body, response.Code, response.Body, stub.last)
		}
	}
}

type failingNext struct{ stubQueue }

func (*failingNext) Next(context.Context, queue.Worker, queue.Wanted) (queue.Batch, error) {
	return queue.Batch{}, errors.New("the database is away")
}

// queueOfTwo has an entry for the programs of the person, and others that a program for
// descriptions has nothing to do with.
type queueOfTwo struct{ stubQueue }

func (*queueOfTwo) Entries(context.Context, string) ([]queue.Entry, error) {
	order := queue.Order{Name: "Hel", Selection: json.RawMessage(`{"words":"Aunt Bea"}`), Instructions: "Bea has a red hat", Language: "en"}
	mine := queue.Entry{ID: "1", Order: order, By: queue.Person{ID: authTestUUID(2), Name: "Me"}, State: "running", Photos: 9, Done: 4, Working: []queue.Working{{Model: "flash", Program: "Kitchen", Photos: 1}}}
	theirs, provider := mine, mine
	theirs.ID, theirs.Name, theirs.By = "2", "Secret", queue.Person{ID: authTestUUID(7), Name: "Somebody"}
	provider.ID, provider.Name, provider.Writer = "3", "Far", queue.Writer{Provider: "far", Model: "flash"}
	return []queue.Entry{mine, theirs, provider}, nil
}

func TestAProgramForDescriptionsSeesOnlyItsWork(t *testing.T) {
	t.Parallel()
	for scope, want := range map[identity.Scope]string{
		identity.ScopeDescribe: `{"entries":[{"id":"1","name":"Hel","state":"running","photos":9,"done":4}]}`,
		identity.ScopeQueue:    `"id":"2","name":"Secret"`,
	} {
		dependencies := mcpDependencies(scope)
		person := programStub(identity.SystemRoleAdmin, scope)
		person.session.User.ID = authTestUUID(2)
		dependencies.Identity, dependencies.Queue = person, &queueOfTwo{}
		text, _, failed := use(t, connect(t, New(dependencies), authTestKey), "queue_status", map[string]any{})
		if failed || !strings.Contains(text, want) || (scope == identity.ScopeQueue) != strings.Contains(text, "Kitchen") || strings.Contains(text, "Aunt") {
			t.Errorf("with a key for %q: %s", scope, text)
		}
	}
}

func TestAProgramFillsAndChangesTheQueue(t *testing.T) {
	t.Parallel()
	const still = `"Name":null,"Instructions":null,`
	order := func(rest string) string {
		return `{"name":"Hel","selection":{"album":"hel"},"details":["caption","tags"],"writer":` + rest + `,"language":"en","facts":["date","place"],"size":"medium","trial":null,"live":false,"again":false}`
	}
	begin := map[string]any{"name": "Hel", "selection": map[string]any{"album": "hel"}, "language": "en"}
	with := func(more map[string]any) map[string]any {
		input := map[string]any{}
		for _, part := range []map[string]any{begin, more} {
			for name, value := range part {
				input[name] = value
			}
		}
		return input
	}
	for name, test := range map[string]struct {
		tool   string
		input  map[string]any
		did    string
		want   string
		failed bool
	}{
		"a question": {"queue_photos", begin, "forecast Hel", `260 photos would be described, 40 have these details already. To begin, say the same with "expected": 300.`, false},
		"an order":   {"queue_photos", with(map[string]any{"expected": 300}), "add " + order(`"programs"`) + " with 300 for true, entry new", `"id":"new"`, false},
		"for a provider": {"queue_photos", with(map[string]any{"expected": 300, "provider": "far", "model": "flash"}),
			"add " + order(`{"provider":"far","model":"flash"}`) + " with 300 for true, entry new", `"id":"new"`, false},
		"for one that is not there": {"queue_photos", with(map[string]any{"expected": 300, "provider": "near", "model": "flash"}), "", "no such provider", true},
		"a pause":                   {"change_queue", map[string]any{"entry": "1", "state": "paused"}, "change 1 {" + still + `"Paused":true,"GoOn":false,"Place":"","Writer":null}, entry 1`, `"id":"1"`, false},
		"after the trial, for programs": {"change_queue", map[string]any{"entry": "1", "go_on": true, "provider": "programs"},
			"change 1 {" + still + `"Paused":null,"GoOn":true,"Place":"","Writer":"programs"}, entry 1`, `"id":"1"`, false},
		"no instructions": {"change_queue", map[string]any{"entry": "1", "instructions": ""},
			`change 1 {"Name":null,"Instructions":"","Paused":null,"GoOn":false,"Place":"","Writer":null}, entry 1`, `"id":"1"`, false},
		"another chance":     {"change_queue", map[string]any{"entry": "1", "retry": true}, "retry 1, entry 1", `"id":"1"`, false},
		"the end":            {"change_queue", map[string]any{"entry": "1", "remove": true}, "remove 1, discard false", "Its results stay", false},
		"nothing":            {"change_queue", map[string]any{"entry": "1"}, "", "say what is to change", true},
		"results":            {"change_queue", map[string]any{"entry": "1", "show": "failed", "after": "x"}, "results 1 failed x", `"next":"more"`, false},
		"the proposed names": {"change_queue", map[string]any{}, "", `"proposed":[]`, false},
		"a new tag":          {"change_queue", map[string]any{"tag": "kite", "as": "new"}, "decide {Name:kite Tag: Ignore:false KnownOnly:false}", "This is done", false},
		"no tag":             {"change_queue", map[string]any{"tag": "kite", "as": "ignore"}, "decide {Name:kite Tag: Ignore:true KnownOnly:false}", "This is done", false},
		"a known tag":        {"change_queue", map[string]any{"tag": "ship", "as": "b"}, "decide {Name:ship Tag:b Ignore:false KnownOnly:false}", "This is done", false},
		"no decision":        {"change_queue", map[string]any{"tag": "ship"}, "", "a name becomes", true},
	} {
		stub := &stubQueue{}
		dependencies := mcpDependencies(identity.Scopes...)
		dependencies.Queue = stub
		text, _, failed := use(t, connect(t, New(dependencies), authTestKey), test.tool, test.input)
		if failed != test.failed || !strings.Contains(text, test.want) || stub.last != test.did {
			t.Errorf("%s: failed %t, %s, asked for %s", name, failed, text, stub.last)
		}
	}
}

// Samples and results show photos, and nobody could take back that results are gone.
func TestTheQueueGivesAwayNothingElse(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		method, address, body string
		needs                 identity.Scope
	}{
		{"GET", "/1/photos?state=done", "", identity.ScopeView},
		{"DELETE", "/1?results=discard", "", ""},
	} {
		for _, scopes := range [][]identity.Scope{{identity.ScopeQueue}, {identity.ScopeQueue, test.needs}} {
			stub := &stubQueue{}
			dependencies := mcpDependencies(scopes...)
			dependencies.Queue = stub
			response := httptest.NewRecorder()
			New(dependencies).ServeHTTP(response, programRequest(test.method, "/api/v1/queue"+test.address, test.body))
			if may := len(scopes) == 2 && test.needs != ""; may != (response.Code/100 == 2) || may != (stub.last != "") || !may && response.Code != http.StatusForbidden {
				t.Errorf("%s %s with %q: %d %s, %s", test.method, test.address, scopes, response.Code, response.Body, stub.last)
			}
		}
	}
	for _, view := range []bool{false, true} {
		scopes := []identity.Scope{identity.ScopeQueue}
		if view {
			scopes = append(scopes, identity.ScopeView)
		}
		dependencies := mcpDependencies(scopes...)
		dependencies.Queue, dependencies.Photos = &queueWithSamples{}, &listsWithSamples{}
		for _, asked := range [][3]string{{"GET", "/api/v1/queue/tags"}, {"POST", "/api/v1/queue", `{"name":"a","writer":"programs"}`}} {
			response := httptest.NewRecorder()
			New(dependencies).ServeHTTP(response, programRequest(asked[0], asked[1], asked[2]))
			if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "secret.jpg") != view {
				t.Errorf("%s %s with view %t: %d %s", asked[0], asked[1], view, response.Code, response.Body)
			}
		}
	}
}

type queueWithSamples struct{ stubQueue }

func (*queueWithSamples) Forecast(context.Context, string, queue.Order) (queue.Forecast, error) {
	return queue.Forecast{Photos: 1, Samples: []photolist.Photo{{Name: "secret.jpg"}}}, nil
}

type listsWithSamples struct{ stubPhotoLists }

func (*listsWithSamples) Proposed(context.Context, string) ([]photolist.Proposed, error) {
	return []photolist.Proposed{{Name: "kite", Photos: 1, Samples: []photolist.Photo{{Name: "secret.jpg"}}}}, nil
}

// A key for descriptions opens these addresses and no others.
func TestAKeyForDescriptionsOpensNothingElse(t *testing.T) {
	t.Parallel()
	open := []string{"/mcp", "GET /api/v1/queue", "PATCH /api/v1/queue/claims/{claimID}", "POST /api/v1/queue/claims", "POST /api/v1/queue/claims/{claimID}/results"}
	dependencies := mcpDependencies(identity.ScopeDescribe)
	dependencies.Now = time.Now
	handler := New(dependencies)
	for pattern := range rights {
		method, address := addressOf(pattern)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, programRequest(method, address, "{}"))
		if slices.Contains(open, pattern) == (response.Code == http.StatusForbidden) {
			t.Errorf("%s: status %d, %.200s", pattern, response.Code, response.Body)
		}
	}
}
