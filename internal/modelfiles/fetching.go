package modelfiles

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

const (
	// retryFirst is the pause after a download without a connection. It doubles up to
	// retryLast, which is also how often Run looks whether the files still exist.
	retryFirst = 3 * time.Minute
	retryLast  = time.Hour
)

// Fetching gets the files of a model in the background. It needs nobody who is signed in,
// and goes on after a restart.
type Fetching struct {
	files *Files
	again chan struct{} // somebody wants them now
	mutex sync.Mutex
	stop  context.CancelFunc
	// problem is why the last attempt has failed.
	problem Problem
}

func NewFetching(files *Files) *Fetching {
	return &Fetching{files: files, again: make(chan struct{}, 1)}
}

func (fetching *Fetching) set(problem Problem, stop context.CancelFunc) {
	fetching.mutex.Lock()
	defer fetching.mutex.Unlock()
	fetching.problem, fetching.stop = problem, stop
}

// Problem says why the files do not come. Without a connection, there will be another
// attempt. The other problems wait for Again.
func (fetching *Fetching) Problem() Problem {
	fetching.mutex.Lock()
	defer fetching.mutex.Unlock()
	return fetching.problem
}

// Again has Run look at once.
func (fetching *Fetching) Again() {
	fetching.mutex.Lock()
	fetching.problem = ""
	fetching.mutex.Unlock()
	select {
	case fetching.again <- struct{}{}:
	default:
	}
}

// Stop ends a download. Whoever calls it has saved before that nobody wants the files.
func (fetching *Fetching) Stop() {
	fetching.mutex.Lock()
	defer fetching.mutex.Unlock()
	if fetching.stop != nil {
		fetching.stop()
	}
}

// Fetch gets the files if somebody wants them and they are not there. It says whether they
// are there now. A download that was stopped is no error.
func (fetching *Fetching) Fetch(ctx context.Context, wanted func(context.Context) (bool, error)) (ready bool, err error) {
	fetchContext, stop := context.WithCancel(ctx)
	defer stop()
	// From here on, Stop works. If it came before, nobody wants the files any more.
	fetching.set("", stop)
	if want, err := wanted(ctx); err != nil || !want {
		return false, err
	}
	// This is where the files are read after a restart, while others already use them.
	if fetching.files.Read() == nil {
		return true, nil
	}
	err = fetching.files.Fetch(fetchContext)
	if fetchContext.Err() != nil {
		return false, nil
	}
	var problem Problem
	errors.As(err, &problem)
	fetching.set(problem, nil)
	return err == nil, err
}

// Run takes the step, which calls Fetch, now and then and after every Again, until the
// context ends.
func (fetching *Fetching) Run(ctx context.Context, logger *slog.Logger, step func(context.Context) error) {
	pause := retryFirst
	for ctx.Err() == nil {
		err := step(ctx)
		wait := time.After(retryLast)
		if err == nil {
			pause = retryFirst
		} else if ctx.Err() == nil {
			logger.Warn("the files of a model could not be fetched", "error", observability.Cause(err))
			switch fetching.Problem() {
			case NoConnection, "":
				wait, pause = time.After(pause), min(2*pause, retryLast)
			default:
				wait = nil // The same would happen again.
			}
		}
		select {
		case <-ctx.Done():
		case <-wait:
		case <-fetching.again:
			pause = retryFirst
		}
	}
}
