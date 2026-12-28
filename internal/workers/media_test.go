package workers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

func TestDecodeInspectionPayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeInspectionPayload(json.RawMessage(`{"revision_id":"00000000-0000-4000-8000-000000000001"}`))
	if err != nil || payload.RevisionID == "" {
		t.Fatalf("decodeInspectionPayload() = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"revision_id":"x","extra":true}`,
		`{"revision_id":"x"}{"revision_id":"y"}`,
		`[]`,
	} {
		if _, err := decodeInspectionPayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeInspectionPayload(%s) error = nil", document)
		}
	}
}

func TestMediaWorkerRejectsAnInvalidMaximum(t *testing.T) {
	t.Parallel()
	for _, maximumJobs := range []int{0, 10001} {
		if _, err := new(MediaWorker).RunOnce(context.Background(), maximumJobs); err == nil {
			t.Fatalf("maximum %d was accepted", maximumJobs)
		}
	}
}

// jobList is a queue without a database. Its jobs run until the test ends them.
type jobList struct {
	mutex   sync.Mutex
	waiting []jobs.Job
	running map[string]chan error
}

func newJobList(waiting ...jobs.Job) *jobList {
	return &jobList{waiting: waiting, running: map[string]chan error{}}
}

func (list *jobList) claim(_ context.Context, waited bool) (jobs.Job, bool, error) {
	list.mutex.Lock()
	defer list.mutex.Unlock()
	index := slices.IndexFunc(list.waiting, func(job jobs.Job) bool { return !waited || somebodyWaits(job) })
	if index < 0 {
		return jobs.Job{}, false, nil
	}
	job := list.waiting[index]
	list.waiting = slices.Delete(list.waiting, index, index+1)
	list.running[job.ID] = make(chan error)
	return job, true, nil
}

func (list *jobList) process(_ context.Context, job jobs.Job, summary *MediaSummary) error {
	list.mutex.Lock()
	end := list.running[job.ID]
	list.mutex.Unlock()
	summary.Succeeded++
	return <-end
}

// expect gives the worker time for another look and compares the jobs that run.
func (list *jobList) expect(t *testing.T, want ...string) {
	t.Helper()
	time.Sleep(time.Second)
	synctest.Wait()
	list.mutex.Lock()
	defer list.mutex.Unlock()
	if got := slices.Sorted(maps.Keys(list.running)); !slices.Equal(got, want) {
		t.Fatalf("running = %v, want %v", got, want)
	}
}

func (list *jobList) end(id string, err error) {
	list.mutex.Lock()
	end := list.running[id]
	delete(list.running, id)
	list.mutex.Unlock()
	end <- err
}

func (list *jobList) add(first ...jobs.Job) {
	list.mutex.Lock()
	defer list.mutex.Unlock()
	list.waiting = append(first, list.waiting...)
}

func inBackground(ids ...string) (list []jobs.Job) {
	for _, id := range ids {
		list = append(list, jobs.Job{ID: id, Kind: previews.JobKind, Priority: previews.PriorityRest})
	}
	return list
}

func TestMediaJobsLeaveAPlaceForWhoeverWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		list := newJobList(inBackground("a", "b", "c")...)
		var summary MediaSummary
		var err error
		go func() {
			summary, err = runMediaJobs(t.Context(), 10, func() int { return 2 }, list.claim, list.process)
		}()
		list.expect(t, "a", "b")
		// New photos come first in the queue, but nobody waits for them here.
		list.add(
			jobs.Job{ID: "new", Kind: mediaInspectionJobKind, Priority: 1000},
			jobs.Job{ID: "opened", Kind: previews.JobKind, Priority: previews.PriorityOpen},
			jobs.Job{ID: "next", Kind: previews.JobKind, Priority: previews.PriorityNext},
		)
		list.expect(t, "a", "b", "opened")
		list.end("opened", nil)
		list.expect(t, "a", "b", "next")
		list.end("a", nil)
		list.expect(t, "b", "new", "next")
		list.end("b", nil)
		list.expect(t, "c", "new", "next")
		for _, id := range []string{"c", "new", "next"} {
			list.end(id, nil)
		}
		synctest.Wait()
		if want := (MediaSummary{Claimed: 6, Succeeded: 6}); err != nil || summary != want {
			t.Fatalf("runMediaJobs() = %+v, %v, want %+v", summary, err, want)
		}
	})
}

func TestMediaJobsFollowThePace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		list := newJobList(inBackground("a", "b", "c", "d", "e")...)
		var places atomic.Int64
		places.Store(1)
		go func() {
			_, _ = runMediaJobs(t.Context(), 10, func() int { return int(places.Load()) }, list.claim, list.process)
		}()
		list.expect(t, "a")
		places.Store(3)
		list.expect(t, "a", "b", "c")
		places.Store(1) // What runs already goes on.
		list.expect(t, "a", "b", "c")
		list.end("a", nil)
		list.end("b", nil)
		list.expect(t, "c")
		list.end("c", nil)
		list.expect(t, "d")
		places.Store(2)
		list.expect(t, "d", "e")
		list.end("d", nil)
		list.end("e", nil)
	})
}

func TestMediaJobsEndWithTheQueue(t *testing.T) {
	t.Parallel()
	claims := 0
	summary, err := runMediaJobs(t.Context(), 3, func() int { return 2 }, func(context.Context, bool) (jobs.Job, bool, error) {
		claims++
		return jobs.Job{}, false, nil
	}, nil)
	if err != nil || summary != (MediaSummary{}) || claims != 1 {
		t.Fatalf("runMediaJobs() = %+v, %v after %d claims", summary, err, claims)
	}
}

func TestMediaJobsStopAtTheMaximum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		list := newJobList(inBackground("a", "b", "c")...)
		var summary MediaSummary
		go func() { summary, _ = runMediaJobs(t.Context(), 2, func() int { return 3 }, list.claim, list.process) }()
		list.expect(t, "a", "b")
		list.end("a", nil)
		list.expect(t, "b")
		list.end("b", nil)
		synctest.Wait()
		if want := (MediaSummary{Claimed: 2, Succeeded: 2}); summary != want {
			t.Fatalf("runMediaJobs() = %+v, want %+v", summary, want)
		}
	})
}

// A failure to write down a result must not look like a clean stop, whatever else
// happens at the same time.
func TestMediaJobsReportAFailureWhenTheyStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		list := newJobList(inBackground("a", "b", "c")...)
		ctx, stop := context.WithCancel(t.Context())
		var summary MediaSummary
		var err error
		go func() { summary, err = runMediaJobs(ctx, 10, func() int { return 2 }, list.claim, list.process) }()
		list.expect(t, "a", "b")
		stop()
		list.expect(t, "a", "b") // Those that run may write down their results.
		list.end("a", io.ErrUnexpectedEOF)
		list.end("b", nil)
		synctest.Wait()
		if !errors.Is(err, ErrMediaJobProcessing) || !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, context.Canceled) {
			t.Errorf("runMediaJobs() error = %v, want the failure and the cancellation", err)
		}
		if want := (MediaSummary{Claimed: 2, Succeeded: 2}); summary != want {
			t.Errorf("runMediaJobs() = %+v, want %+v", summary, want)
		}
	})
}

func TestMediaJobsStopCleanly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		list := newJobList(inBackground("a", "b")...)
		ctx, stop := context.WithCancel(t.Context())
		var err error
		go func() { _, err = runMediaJobs(ctx, 10, func() int { return 1 }, list.claim, list.process) }()
		list.expect(t, "a")
		stop()
		list.end("a", nil)
		synctest.Wait()
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrMediaJobProcessing) || len(list.waiting) != 1 {
			t.Errorf("runMediaJobs() error = %v with %d jobs left, want only the cancellation and one", err, len(list.waiting))
		}
	})
}
