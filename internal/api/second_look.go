package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/secondlook"
)

// SecondLook lets a model look again at the best results of a search by meaning.
type SecondLook interface {
	Models(ctx context.Context, userID string) ([]secondlook.Model, error)
	Look(ctx context.Context, actor search.Actor, request secondlook.Request, listener secondlook.Listener) (secondlook.Ended, error)
}

const (
	// lookSilence is how long nothing comes while a model is loaded. Some proxies give up
	// after a minute without a word.
	lookSilence = 10 * time.Second
	// lookWriteTime is how long a browser may take for one line.
	lookWriteTime = 30 * time.Second
)

func registerSecondLookRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/photos/looks", showList(dependencies, nil, func(request *http.Request, userID string, _ url.Values) (any, error) {
		models, err := dependencies.SecondLook.Models(request.Context(), userID)
		return map[string]any{"models": models}, err
	}))
	mux.HandleFunc("POST /api/v1/photos/looks", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var input struct {
			Selection json.RawMessage `json:"selection"`
			Model     string          `json:"model"`
			Photos    int             `json:"photos"`
		}
		if !decodeIdentityJSONWithLimit(writer, request, &input, maximumChangeBody) {
			return
		}
		selection, err := photolist.ParseSelection(string(input.Selection))
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		lines := newLines(writer)
		defer lines.stop()
		ended, err := dependencies.SecondLook.Look(request.Context(),
			search.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request)},
			secondlook.Request{Selection: selection, Model: input.Model, Photos: input.Photos},
			secondlook.Listener{
				Began:  func(began secondlook.Began) { lines.begin(began) },
				Answer: func(answer secondlook.Answer) { lines.write(answer) },
			})
		if err != nil {
			lines.stop()
			writeListError(writer, request, dependencies, err)
			return
		}
		lines.write(ended)
	})
}

// lines is an answer that comes line by line, each of them JSON. When nothing happens for
// a while, it says {}.
type lines struct {
	writer  http.ResponseWriter
	mutex   sync.Mutex
	latest  time.Time
	stopped chan struct{}
	once    sync.Once
}

func newLines(writer http.ResponseWriter) *lines {
	return &lines{writer: writer, stopped: make(chan struct{})}
}

func (lines *lines) begin(first any) {
	// The time for reading the question would otherwise end the whole answer.
	_ = http.NewResponseController(lines.writer).SetReadDeadline(time.Time{})
	lines.writer.Header().Set("Content-Type", progressType)
	lines.writer.Header().Set("X-Accel-Buffering", "no") // nginx would collect the lines
	lines.write(first)
	go func() {
		ticker := time.NewTicker(lookSilence / 2)
		defer ticker.Stop()
		for {
			select {
			case <-lines.stopped:
				return
			case <-ticker.C:
				lines.fill()
			}
		}
	}()
}

func (lines *lines) fill() {
	lines.mutex.Lock()
	silent := time.Since(lines.latest) >= lookSilence/2
	lines.mutex.Unlock()
	if silent {
		lines.write(struct{}{})
	}
}

func (lines *lines) write(line any) {
	lines.mutex.Lock()
	defer lines.mutex.Unlock()
	select {
	case <-lines.stopped:
		return
	default:
	}
	controller := http.NewResponseController(lines.writer)
	_ = controller.SetWriteDeadline(time.Now().Add(lookWriteTime))
	// If the browser has left, the context of the request ends, and with it the look.
	_ = json.NewEncoder(lines.writer).Encode(line)
	_ = controller.Flush()
	lines.latest = time.Now()
}

// stop makes sure that nothing is written when the request is over.
func (lines *lines) stop() {
	lines.once.Do(func() {
		lines.mutex.Lock()
		defer lines.mutex.Unlock()
		close(lines.stopped)
	})
}
