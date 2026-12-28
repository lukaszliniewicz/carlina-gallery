package workers

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

func newMemoryTestWorker(shared, waited int64) *MediaWorker {
	return &MediaWorker{
		sharedMemory: semaphore.NewWeighted(shared), waitedMemory: semaphore.NewWeighted(waited),
		options: MediaOptions{Memory: importsettings.Memory{Shared: shared, Waited: waited}},
	}
}

var (
	newPhoto    = jobs.Job{Kind: mediaInspectionJobKind, Priority: 1000}
	openedPhoto = jobs.Job{Kind: previews.JobKind, Priority: previews.PriorityOpen}
)

func (worker *MediaWorker) mustReserve(t *testing.T, job jobs.Job, bytes int64) (release func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	release, err := worker.reserveMemory(ctx, job, bytes)
	if err != nil {
		t.Fatalf("%d bytes for %s: %v", bytes, job.Kind, err)
	}
	return release
}

func (worker *MediaWorker) mustWait(t *testing.T, job jobs.Job, bytes int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := worker.reserveMemory(ctx, job, bytes); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%d bytes for %s did not have to wait: %v", bytes, job.Kind, err)
	}
}

func TestPhotosShareTheMemoryByTheirSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := newMemoryTestWorker(100, 30)
		first, second := worker.mustReserve(t, newPhoto, 60), worker.mustReserve(t, newPhoto, 40)
		worker.mustWait(t, newPhoto, 1)
		second()
		worker.mustReserve(t, newPhoto, 30)()
		worker.mustWait(t, newPhoto, 41)
		first()
		worker.mustReserve(t, newPhoto, 100)()
	})
}

func TestAPhotoThatNeedsTooMuchIsReadAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, bytes := range map[string]int64{"more than there is": 101, "nobody knows how much": 0} {
			worker := newMemoryTestWorker(100, 30)
			small := worker.mustReserve(t, newPhoto, 1)
			worker.mustWait(t, newPhoto, bytes)
			small()
			large := worker.mustReserve(t, newPhoto, bytes)
			worker.mustWait(t, newPhoto, 1)
			large()
			t.Log(name)
		}
	})
}

func TestWhatSomebodyWaitsForHasMemoryOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		worker := newMemoryTestWorker(100, 30)
		// As long as there is enough, its own part stays free for the next one.
		first := worker.mustReserve(t, openedPhoto, 30)
		others := worker.mustReserve(t, newPhoto, 70)
		second := worker.mustReserve(t, openedPhoto, 30)
		worker.mustWait(t, openedPhoto, 1)
		first()
		second()
		// It also passes a large photo that waits until all others are done.
		go func() {
			if release, err := worker.reserveMemory(t.Context(), newPhoto, 100); err == nil {
				release()
			}
		}()
		synctest.Wait()
		worker.mustReserve(t, openedPhoto, 30)()
		others()
	})
}

func TestActiveRuntimeSourceLimitsRejectOldOversizedInspectionFacts(t *testing.T) {
	worker := &MediaWorker{options: MediaOptions{MaximumSourcePixels: 90, MaximumSourceDimension: 10}}
	for _, test := range []struct {
		width, height int
		want          bool
	}{
		{9, 10, true},
		{10, 10, false},
		{11, 9, false},
		{10, 11, false},
		{10, 10 + 1, false},
		{10, 0, false},
	} {
		if got := worker.sourceWithinActiveRuntimeLimits(test.width, test.height); got != test.want {
			t.Errorf("sourceWithinActiveRuntimeLimits(%d, %d) = %t, want %t", test.width, test.height, got, test.want)
		}
	}
	failure := activeRuntimeSourceLimitFailure()
	if failure.Code != "media.runtime_source_limits" || failure.Retryable || failure.Message != "media source exceeds active runtime limits" {
		t.Fatalf("active runtime source failure = %+v", failure)
	}
}
