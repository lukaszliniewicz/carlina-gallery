package api

import (
	"strconv"
	"sync"
	"time"
)

const semanticSearchWindow = time.Minute

type semanticSearchWindowState struct {
	started time.Time
	count   int32
}

type semanticSearchGate struct {
	mutex       sync.Mutex
	now         func() time.Time
	perMinute   int32
	concurrency chan struct{}
	windows     map[string]semanticSearchWindowState
	operations  uint64
}

func newSemanticSearchGate(perMinute, concurrency int32, now func() time.Time) *semanticSearchGate {
	if perMinute < 1 {
		perMinute = 20
	}
	if concurrency < 1 {
		concurrency = 2
	}
	if now == nil {
		now = time.Now
	}
	return &semanticSearchGate{
		now: now, perMinute: perMinute, concurrency: make(chan struct{}, concurrency),
		windows: make(map[string]semanticSearchWindowState),
	}
}

// acquire enforces both a global concurrency ceiling and a per-user fixed
// window. Its return value deliberately contains no query text or provider
// metadata so callers cannot accidentally turn cost controls into a privacy
// leak.
func (gate *semanticSearchGate) acquire(userID string) (func(), string, bool) {
	select {
	case gate.concurrency <- struct{}{}:
	default:
		return func() {}, "1", false
	}
	release := func() { <-gate.concurrency }
	now := gate.now().UTC()
	gate.mutex.Lock()
	defer gate.mutex.Unlock()
	window := gate.windows[userID]
	if window.started.IsZero() || now.Sub(window.started) >= semanticSearchWindow || now.Before(window.started) {
		window = semanticSearchWindowState{started: now}
	}
	if window.count >= gate.perMinute {
		retry := semanticSearchWindow - now.Sub(window.started)
		seconds := int64((retry + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		release()
		return func() {}, strconv.FormatInt(seconds, 10), false
	}
	window.count++
	gate.windows[userID] = window
	gate.operations++
	if gate.operations%256 == 0 && len(gate.windows) > 1024 {
		for id, candidate := range gate.windows {
			if now.Sub(candidate.started) >= 2*semanticSearchWindow || now.Before(candidate.started) {
				delete(gate.windows, id)
			}
		}
	}
	return release, "", true
}
