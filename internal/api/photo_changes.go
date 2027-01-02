package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// PhotoChanges is everything that changes photos.
type PhotoChanges interface {
	Apply(ctx context.Context, actor photochanges.Actor, which photolist.Which, change photochanges.Change, report func(photochanges.Progress)) (photochanges.Result, error)
	TakeBack(ctx context.Context, actor photochanges.Actor, change changelog.Entry, report func(photochanges.Progress)) (photochanges.Result, error)
}

const (
	// 10,000 photos with their positions in an album have about 900 KB.
	maximumChangeBody = 2 << 20
	// A change of a whole library takes minutes.
	maximumChangeTime = 20 * time.Minute

	progressType = "application/x-ndjson"
	// progressPause is between two lines about the progress.
	progressPause = 500 * time.Millisecond
	// longestSilence is for every answer that takes a while. Proxies close a connection that
	// is silent for a minute. Firefox does so after 5 seconds if the network of its computer
	// has just changed, and a container that starts there is enough for that.
	longestSilence = 4 * time.Second
)

// askAboutPhotos is for questions whose photos do not fit into an address.
func askAboutPhotos(dependencies Dependencies, answer func(request *http.Request, session identity.Session, which photolist.Which) (any, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		var which photolist.Which
		session, ok := readAboutPhotos(writer, request, dependencies, &which)
		if !ok {
			return
		}
		result, err := answer(request, session, which)
		writeAboutPhotos(writer, request, dependencies, result, err)
	}
}

func changePhotos(dependencies Dependencies) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			photolist.Which
			Change json.RawMessage `json:"change"`
		}
		session, ok := readAboutPhotos(writer, request, dependencies, &body)
		if !ok {
			return
		}
		change, err := photochanges.Parse(body.Change)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		if session.Program != nil && !programMayChange(writer, request, session, body.Which, change) {
			return
		}
		doInFull(writer, request, dependencies, session, func(ctx context.Context, actor photochanges.Actor, report func(photochanges.Progress)) (photochanges.Result, error) {
			return dependencies.PhotoChanges.Apply(ctx, actor, body.Which, change, report)
		})
	}
}

// doInFull answers with the result of a change that goes on if nobody waits for it any
// more, because half of it would be worse. Whoever wants to hears how far it is.
func doInFull(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, session identity.Session,
	change func(context.Context, photochanges.Actor, func(photochanges.Progress)) (photochanges.Result, error),
) {
	report, finish := func(photochanges.Progress) {}, func() bool { return false }
	if strings.Contains(request.Header.Get("Accept"), progressType) {
		report, finish = writeProgress(writer)
		defer finish()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
	defer cancel()
	actor := photochanges.Actor{UserID: session.User.ID, SessionID: session.ID, CSRFHash: session.CSRFHash, RequestID: requestID(request)}
	result, err := change(ctx, actor, report)
	// After the first line, this only adds the last one. The status stays.
	if finish() && err != nil {
		dependencies.Logger.Error("a change of photos failed after a while", "request_id", requestID(request), "error", err)
	}
	writeAboutPhotos(writer, request, dependencies, result, err)
}

// programMayChange looks at the kind of change. One without a scope is for people. A
// program also never changes more photos than somebody can take back, and only makes new
// tags if its key is for the list of tags.
func programMayChange(writer http.ResponseWriter, request *http.Request, session identity.Session, which photolist.Which, change photochanges.Change) bool {
	scope, open := changeScopes[change.Name()]
	if !open {
		writeError(writer, request, http.StatusForbidden, "not_for_programs", arranging)
		return false
	}
	if !requireScope(writer, request, session, scope) {
		return false
	}
	if which.Expected != nil && *which.Expected > photochanges.MaximumUndo {
		writeError(writer, request, http.StatusBadRequest, "too_many_photos",
			fmt.Sprintf("a program changes at most %d photos at a time, so that it can be taken back. Divide the selection, for example by year, and change one part after the other", photochanges.MaximumUndo))
		return false
	}
	if !isFor(session, identity.ScopeTagList) {
		change.KnownTagsOnly()
	}
	return true
}

// writeProgress writes a line now and then, from the first change on. Until then
// the answer can still be an error with its own status, unless that takes too
// long. finish ends the lines and says whether there was one.
func writeProgress(writer http.ResponseWriter) (report func(photochanges.Progress), finish func() bool) {
	var latest atomic.Pointer[photochanges.Progress]
	stop, stopped := make(chan struct{}), make(chan struct{})
	started := false
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(progressPause)
		defer ticker.Stop()
		var written *photochanges.Progress
		last := time.Now()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
			progress := latest.Load()
			if progress == nil || (progress == written || !progress.Changed) && time.Since(last) < longestSilence/2 {
				continue
			}
			if !started {
				writer.Header().Set("Content-Type", progressType)
				writer.Header().Set("X-Accel-Buffering", "no") // nginx would collect the lines
				started = true
			}
			// Whether the browser is still there makes no difference to the change.
			_ = json.NewEncoder(writer).Encode(progress)
			_ = http.NewResponseController(writer).Flush()
			written, last = progress, time.Now()
		}
	}()
	return func(progress photochanges.Progress) { latest.Store(&progress) }, sync.OnceValue(func() bool {
		close(stop)
		<-stopped
		return started
	})
}

// keepInTouch is for work that takes a while and cannot say how far it is. What is written
// after finish is the last line then. Whoever does not ask for lines gets only the answer.
func keepInTouch(writer http.ResponseWriter, request *http.Request) (finish func() bool) {
	if !strings.Contains(request.Header.Get("Accept"), progressType) {
		return func() bool { return false }
	}
	report, finish := writeProgress(writer)
	report(photochanges.Progress{})
	return finish
}

// readAboutPhotos checks who asks, and reads what about.
func readAboutPhotos(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, body any) (identity.Session, bool) {
	noStore(writer)
	session, ok := requireSession(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) ||
		!decodeIdentityJSONWithLimit(writer, request, body, maximumChangeBody) {
		return identity.Session{}, false
	}
	// Test recorders have no deadline to set.
	_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(maximumChangeTime + time.Minute))
	return session, true
}

func writeAboutPhotos(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, result any, err error) {
	if number, other := errors.AsType[photolist.OtherNumber](err); other {
		writeJSON(writer, http.StatusConflict, map[string]any{"photos": int(number), "error": map[string]any{
			"code": "other_number", "message": number.Error(), "request_id": requestID(request),
		}})
		return
	}
	if err != nil {
		writeListError(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, result)
}
