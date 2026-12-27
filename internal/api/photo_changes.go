package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// PhotoChanges is everything that changes photos.
type PhotoChanges interface {
	Apply(ctx context.Context, actor photochanges.Actor, which photolist.Which, change photochanges.Change, report func(photochanges.Progress)) (photochanges.Result, error)
}

const (
	// 10,000 photos with their positions in an album have about 900 KB.
	maximumChangeBody = 2 << 20
	// A change of a whole library takes minutes.
	maximumChangeTime = 20 * time.Minute

	progressType = "application/x-ndjson"
	// How often a line about the progress is written, at most and at least. Proxies
	// close a connection that is silent for a minute.
	progressPause   = 500 * time.Millisecond
	progressSilence = 15 * time.Second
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
		report, finish := func(photochanges.Progress) {}, func() bool { return false }
		if strings.Contains(request.Header.Get("Accept"), progressType) {
			report, finish = writeProgress(writer)
			defer finish()
		}
		// Half of a change is worse than one that nobody waits for any more.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
		defer cancel()
		actor := photochanges.Actor{UserID: session.User.ID, SessionID: session.ID, CSRFHash: session.CSRFHash, RequestID: requestID(request)}
		result, err := dependencies.PhotoChanges.Apply(ctx, actor, body.Which, change, report)
		// After the first line, this only adds the last one. The status stays.
		if finish() && err != nil {
			dependencies.Logger.Error("a change of photos failed after a while", "request_id", requestID(request), "error", err)
		}
		writeAboutPhotos(writer, request, dependencies, result, err)
	}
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
			if progress == nil || (progress == written || !progress.Changed) && time.Since(last) < progressSilence {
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
