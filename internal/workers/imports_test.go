package workers

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// lookedAt is a queue without jobs that counts how often somebody looks.
type lookedAt struct {
	importQueue
	importer
	inputStore
	looks, cleared atomic.Int32
	search         time.Duration // how long it takes to look for more photos
	leftovers      error         // why the copies of before could not go
}

func (queue *lookedAt) ClaimChoice(context.Context, string, jobs.Choice, string) (jobs.Job, bool, error) {
	queue.looks.Add(1)
	return jobs.Job{}, false, nil
}

func (queue *lookedAt) TopUpImports(context.Context) (bool, error) {
	time.Sleep(queue.search)
	return false, nil
}

func (queue *lookedAt) Reclaim(context.Context) (int, error) {
	queue.cleared.Add(1)
	return 0, nil
}

func (queue *lookedAt) RemoveLeftovers(context.Context) error { return queue.leftovers }

func TestALongSearchForPhotosDoesNotDelayTheClearing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		queue := &lookedAt{search: 10 * time.Second}
		worker, err := NewImports(queue, queue, queue, SourceOptions{WorkerID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := worker.Run(ctx, 5*time.Second, nil, false, io.Discard); err != nil {
			t.Fatal(err)
		}
		if cleared := queue.cleared.Load(); cleared < 9 {
			t.Errorf("cleared %d times in a minute, want once every five seconds after the search", cleared)
		}
	})
}

func TestAnUrgentJobEndsThePauseOfTheImports(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		queue := &lookedAt{}
		worker, err := NewImports(queue, queue, queue, SourceOptions{WorkerID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		urgent, done, started := make(chan struct{}, 1), make(chan error), time.Now()
		go func() { done <- worker.Run(ctx, time.Hour, urgent, false, io.Discard) }()
		synctest.Wait()
		urgent <- struct{}{}
		synctest.Wait()
		if queue.looks.Load() != 2 || time.Since(started) != 0 {
			t.Errorf("%d looks after %s, want a second one at once", queue.looks.Load(), time.Since(started))
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if queue.looks.Load() != 3 {
			t.Errorf("%d looks, want one more after the pause", queue.looks.Load())
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

func TestTheLogNamesNoFolderWhenLeftoversStay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		queue := &lookedAt{leftovers: fmt.Errorf("remove source input: %w", &fs.PathError{Op: "unlinkat", Path: "/home/somebody/photos", Err: syscall.EACCES})}
		worker, err := NewImports(queue, queue, queue, SourceOptions{WorkerID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var log strings.Builder
		if err := worker.Run(ctx, time.Second, nil, false, &log); err != nil {
			t.Fatal(err)
		}
		if text := log.String(); !strings.Contains(text, "permission denied") || strings.Contains(text, "somebody") {
			t.Errorf("log = %q", text)
		}
	})
}
