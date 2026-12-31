package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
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

// oddPhoto is a source with two photos. The gallery itself has trouble with the
// first one.
type oddPhoto struct {
	importer
	inputStore
	waiting []jobs.Job
	answers bool // whether the source answers
	waits   []time.Duration
	fetched []string
}

func (queue *oddPhoto) ClaimChoice(_ context.Context, _ string, choice jobs.Choice, _ string) (jobs.Job, bool, error) {
	if len(queue.waiting) == 0 || slices.Contains(choice.NotSources, "folder") {
		return jobs.Job{}, false, nil
	}
	job := queue.waiting[0]
	queue.waiting = queue.waiting[1:]
	return job, true, nil
}

func (queue *oddPhoto) DeferFor(_ context.Context, _ jobs.Lease, _ jobs.Failure, delay time.Duration) (jobs.Job, error) {
	queue.waits = append(queue.waits, delay)
	return jobs.Job{State: jobs.StateQueued}, nil
}

func (queue *oddPhoto) TopUpImports(context.Context) (bool, error) { return false, nil }
func (queue *oddPhoto) Reclaim(context.Context) (int, error)       { return 0, nil }
func (queue *oddPhoto) RemoveLeftovers(context.Context) error      { return nil }
func (queue *oddPhoto) SourceAnswers(context.Context, string) bool { return queue.answers }

func (queue *oddPhoto) OpenMaterialization(_ context.Context, _ jobs.Lease, id string) (gallerysource.MaterializationOriginal, error) {
	return gallerysource.MaterializationOriginal{MaterializationID: id}, nil
}

func (queue *oddPhoto) Cache(_ context.Context, _ jobs.Lease, request catalog.SourceCacheRequest, _ io.ReadCloser) (catalog.SourceCacheResult, error) {
	queue.fetched = append(queue.fetched, request.MaterializationID)
	if request.MaterializationID == "odd" {
		return catalog.SourceCacheResult{}, &fs.PathError{Op: "read", Path: "/home/somebody/photos", Err: syscall.EINVAL}
	}
	return catalog.SourceCacheResult{}, nil
}

func TestTroubleWithOnePhotoHoldsUpNoOther(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		answers bool
		before  string // why the photo has waited last
		fetched int
		wait    time.Duration
	}{
		{true, "", 2, outagePause},
		{true, importTrouble, 2, 5 * outagePause}, // It does not take the place of others for ever.
		{false, "", 1, outagePause},
	} {
		job := func(id string, attempts int32) jobs.Job {
			return jobs.Job{Kind: gallerysource.ImportJobKind, AttemptCount: attempts, LastErrorCode: test.before,
				Payload: json.RawMessage(`{"source_id":"folder","materialization_id":"` + id + `"}`)}
		}
		synctest.Test(t, func(t *testing.T) {
			queue := &oddPhoto{answers: test.answers, waiting: []jobs.Job{job("odd", 5)}}
			worker, err := NewImports(queue, queue, queue, SourceOptions{WorkerID: "test"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), outagePause/2)
			defer cancel()
			var log strings.Builder
			urgent, done := make(chan struct{}), make(chan error)
			go func() { done <- worker.Run(ctx, time.Second, urgent, false, &log) }()
			synctest.Wait()
			queue.waiting = append(queue.waiting, job("good", 1))
			urgent <- struct{}{}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if len(queue.fetched) != test.fetched {
				t.Errorf("the source answers: %t, and %v were fetched", test.answers, queue.fetched)
			}
			if want := []time.Duration{test.wait}; !slices.Equal(queue.waits, want) {
				t.Errorf("after %q, the photo waits %v, want %v", test.before, queue.waits, want)
			}
			if text := log.String(); test.answers && (!strings.Contains(text, "invalid argument") || strings.Contains(text, "somebody")) {
				t.Errorf("log = %q", text)
			}
		})
	}
}
