package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
)

// Queue is what AI models are to describe.
type Queue interface {
	Work
	Entries(ctx context.Context, userID string) ([]queue.Entry, error)
	Entry(ctx context.Context, userID, id string) (queue.Entry, error)
	Forecast(ctx context.Context, userID string, order queue.Order) (queue.Forecast, error)
	Add(ctx context.Context, actor queue.Actor, order queue.Order, expected int) (id string, err error)
	Change(ctx context.Context, actor queue.Actor, id string, change queue.Change) error
	Retry(ctx context.Context, actor queue.Actor, id string) (photos int, err error)
	Remove(ctx context.Context, actor queue.Actor, id string, discard bool) error
	Results(ctx context.Context, userID, id, state, after string) (queue.Results, error)
	Decide(ctx context.Context, actor queue.Actor, decision queue.Decision) error
	TryAgain(ctx context.Context, provider string) error
}

func registerQueueRoutes(mux *routes, dependencies Dependencies) {
	entries := dependencies.Queue
	mux.HandleFunc("GET /api/v1/queue", showQueue(dependencies, nil,
		func(request *http.Request, person describer, _ url.Values) (any, error) {
			known, err := entries.Entries(request.Context(), person.User.ID)
			if err != nil {
				return nil, err
			}
			if !isFor(person.Session, identity.ScopeQueue) {
				return map[string]any{"entries": openWork(known, person.User.ID)}, nil
			}
			writers, err := writersFor(request.Context(), dependencies, person)
			return map[string]any{"entries": known, "writers": writers}, err
		}))
	mux.HandleFunc("GET /api/v1/queue/{entryID}/photos", showQueue(dependencies, []string{"state", "after"},
		func(request *http.Request, person describer, values url.Values) (any, error) {
			if !isFor(person.Session, identity.ScopeView) {
				return nil, missingScopes{identity.ScopeView}
			}
			return entries.Results(request.Context(), person.User.ID, request.PathValue("entryID"), values.Get("state"), values.Get("after"))
		}))
	mux.HandleFunc("GET /api/v1/queue/tags", showQueue(dependencies, nil,
		func(request *http.Request, person describer, _ url.Values) (any, error) {
			proposed, err := dependencies.Photos.Proposed(request.Context(), person.User.ID)
			if !isFor(person.Session, identity.ScopeView) {
				for index := range proposed {
					proposed[index].Samples = []photolist.Photo{}
				}
			}
			return map[string]any{"tags": proposed}, err
		}))

	mux.HandleFunc("POST /api/v1/queue", changeQueue(dependencies,
		func(ctx context.Context, request *http.Request, person describer, body struct {
			queue.Order
			// Expected is the number of photos in the forecast. Without it, this only
			// asks for one.
			Expected *int `json:"expected"`
		}) (any, error) {
			if body.Expected == nil {
				forecast, err := entries.Forecast(request.Context(), person.User.ID, body.Order)
				if !isFor(person.Session, identity.ScopeView) {
					forecast.Samples = []photolist.Photo{}
				}
				return forecast, err
			}
			if err := checkWriter(ctx, dependencies, body.Writer); err != nil {
				return nil, err
			}
			id, err := entries.Add(ctx, person.actor, body.Order, *body.Expected)
			if err != nil {
				return nil, err
			}
			return entries.Entry(ctx, person.User.ID, id)
		}))
	mux.HandleFunc("PATCH /api/v1/queue/{entryID}", changeQueue(dependencies,
		func(ctx context.Context, request *http.Request, person describer, body struct {
			Name         *string         `json:"name"`
			Instructions *string         `json:"instructions"`
			State        string          `json:"state"`
			Trial        json.RawMessage `json:"trial"`
			Place        string          `json:"place"`
			Writer       *queue.Writer   `json:"writer"`
		}) (any, error) {
			change := queue.Change{Name: body.Name, Instructions: body.Instructions, Place: body.Place, Writer: body.Writer}
			switch body.State {
			case "":
			case "running", "paused":
				change.Paused = new(body.State == "paused")
			default:
				return nil, photolist.InputError(`the state can be changed to "running" or "paused"`)
			}
			if body.Trial != nil {
				if !bytes.Equal(body.Trial, []byte("null")) {
					return nil, photolist.InputError("a trial can only be ended, with null")
				}
				change.GoOn = true
			}
			if body.Writer != nil {
				if err := checkWriter(ctx, dependencies, *body.Writer); err != nil {
					return nil, err
				}
			}
			id := request.PathValue("entryID")
			if err := entries.Change(ctx, person.actor, id, change); err != nil {
				return nil, err
			}
			return entries.Entry(ctx, person.User.ID, id)
		}))
	mux.HandleFunc("DELETE /api/v1/queue/{entryID}", changeQueue(dependencies,
		func(ctx context.Context, request *http.Request, person describer, _ noBody) (any, error) {
			results := request.URL.Query().Get("results")
			if results != "keep" && results != "discard" {
				return nil, photolist.InputError(`say what becomes of the results, with "keep" or "discard"`)
			}
			if results == "discard" && person.Program != nil {
				return nil, errOnlyPeople // nobody could take it back
			}
			return nil, entries.Remove(ctx, person.actor, request.PathValue("entryID"), results == "discard")
		}))
	mux.HandleFunc("POST /api/v1/queue/{entryID}/retry", changeQueue(dependencies,
		func(ctx context.Context, request *http.Request, person describer, _ struct{}) (any, error) {
			id := request.PathValue("entryID")
			if _, err := entries.Retry(ctx, person.actor, id); err != nil {
				return nil, err
			}
			return entries.Entry(ctx, person.User.ID, id)
		}))
	mux.HandleFunc("POST /api/v1/queue/tags", changeQueue(dependencies,
		func(ctx context.Context, _ *http.Request, person describer, body struct {
			Name string          `json:"name"`
			As   json.RawMessage `json:"as"`
		}) (any, error) {
			var word string
			var known struct {
				Tag string `json:"tag"`
			}
			decision := queue.Decision{Name: body.Name, KnownOnly: !isFor(person.Session, identity.ScopeTagList)}
			switch aWord := json.Unmarshal(body.As, &word) == nil; {
			case aWord && word == "new":
			case aWord && word == "ignore":
				decision.Ignore = true
			case json.Unmarshal(body.As, &known) == nil && known.Tag != "":
				decision.Tag = known.Tag
			default:
				return nil, photolist.InputError(`a name becomes "new", "ignore", or a tag with its ID`)
			}
			return nil, entries.Decide(ctx, person.actor, decision)
		}))
}

// openEntry is what a program sees of an entry that it only works for.
type openEntry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	State       string `json:"state"`
	Photos      int    `json:"photos"`
	Done        int    `json:"done"`
	Skipped     int    `json:"skipped"`
	Failed      int    `json:"failed"`
	Trial       *int   `json:"trial,omitempty"`
	MinutesLeft *int   `json:"minutes_left,omitempty"`
}

// openWork are the entries that the programs of a person can work for.
func openWork(entries []queue.Entry, userID string) []openEntry {
	open := []openEntry{}
	for _, entry := range entries {
		if entry.By.ID == userID && entry.Writer == (queue.Writer{}) {
			open = append(open, openEntry{entry.ID, entry.Name, entry.State, entry.Photos, entry.Done, entry.Skipped, entry.Failed, entry.Trial, entry.MinutesLeft})
		}
	}
	return open
}

// describer is somebody who may have photos described.
type describer struct {
	identity.Session
	actor queue.Actor
	// libraries are those whose photos they may change.
	libraries []string
}

// describerOf refuses people who may only look at photos. Administrators see the
// queue in any case, because they answer for the computer and the bills.
func describerOf(request *http.Request, dependencies Dependencies, session identity.Session) (describer, error) {
	person := describer{Session: session, actor: queue.Actor{
		UserID: session.User.ID, SessionID: session.ID, CSRFHash: session.CSRFHash, RequestID: requestID(request),
	}}
	memberships, err := dependencies.Identity.ListMemberships(request.Context(), session.User.ID)
	if err != nil {
		return describer{}, err
	}
	for _, membership := range memberships {
		if membership.Role != identity.MembershipRoleViewer {
			person.libraries = append(person.libraries, membership.LibraryID)
		}
	}
	if len(person.libraries) == 0 && session.User.SystemRole != identity.SystemRoleAdmin {
		return describer{}, errOnlyLooks
	}
	return person, nil
}

func showQueue(dependencies Dependencies, known []string, read func(request *http.Request, person describer, values url.Values) (any, error)) http.HandlerFunc {
	return show(dependencies, known, func(request *http.Request, session identity.Session, values url.Values) (any, error) {
		person, err := describerOf(request, dependencies, session)
		if err != nil {
			return nil, err
		}
		return read(request, person, values)
	})
}

// changeQueue answers with what a change returns, or with nothing. The context goes
// on if nobody waits any more, because half of a change is worse.
func changeQueue[Body any](dependencies Dependencies, change func(ctx context.Context, request *http.Request, person describer, body Body) (any, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body Body
		if _, without := any(body).(noBody); !without && !decodeIdentityJSONWithLimit(writer, request, &body, maximumChangeBody) {
			return
		}
		person, err := describerOf(request, dependencies, session)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		// Test recorders have no deadline to set.
		_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(maximumChangeTime + time.Minute))
		ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
		defer cancel()
		result, err := change(ctx, request, person, body)
		if err == nil && result == nil {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		writeAboutPhotos(writer, request, dependencies, result, err)
	}
}

// queueWriter is a provider that can describe photos.
type queueWriter struct {
	Provider string   `json:"provider"`
	Name     string   `json:"name"`
	Models   []string `json:"models"`
	// Allowed says for each library whether the provider may have photos of it, all of
	// them or some.
	Allowed map[string]bool `json:"allowed"`
}

func writersFor(ctx context.Context, dependencies Dependencies, person describer) ([]queueWriter, error) {
	describers, err := dependencies.AISettings.Describers(ctx)
	if err != nil {
		return nil, err
	}
	allowed, err := dependencies.Consents.MayDescribe(ctx, keysOf(describers), person.libraries)
	if err != nil {
		return nil, err
	}
	writers := make([]queueWriter, len(describers))
	for index, provider := range describers {
		writers[index] = queueWriter{provider.Key, provider.DisplayName, provider.Models, map[string]bool{}}
		for _, library := range person.libraries {
			writers[index].Allowed[library] = slices.Contains(allowed[provider.Key], library)
		}
	}
	return writers, nil
}

// checkWriter refuses a provider that is not there, which would never begin.
func checkWriter(ctx context.Context, dependencies Dependencies, chosen queue.Writer) error {
	if chosen == (queue.Writer{}) {
		return nil
	}
	describers, err := dependencies.AISettings.Describers(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(describers, func(provider providers.VisionProvider) bool {
		return provider.Key == chosen.Provider && slices.Contains(provider.Models, chosen.Model)
	}) {
		return photolist.InputError("the gallery has no such provider with this model")
	}
	return nil
}
