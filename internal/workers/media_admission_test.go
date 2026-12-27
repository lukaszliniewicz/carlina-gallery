package workers

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"golang.org/x/sync/semaphore"
)

func newMediaAdmissionTestWorker(maximumDecodeBytes int64, maximumConcurrentJobs int) *MediaWorker {
	var decodeBudget, inspectionBudget *semaphore.Weighted
	if maximumConcurrentJobs >= 2 {
		decodeBudgetBytes := maximumDecodeBytes - mediaruntime.InspectionDecodeReservationBytes
		decodeBudget = semaphore.NewWeighted(decodeBudgetBytes)
		inspectionBudget = semaphore.NewWeighted(mediaruntime.InspectionDecodeReservationBytes)
	} else {
		decodeBudget = semaphore.NewWeighted(maximumDecodeBytes)
		inspectionBudget = decodeBudget
	}
	return &MediaWorker{
		decodeBudget:     decodeBudget,
		inspectionBudget: inspectionBudget,
		options: MediaOptions{
			MaximumConcurrentJobs: maximumConcurrentJobs,
			MaximumDecodeBytes:    maximumDecodeBytes,
		},
	}
}

func releaseOnCleanup(t *testing.T, release func()) func() {
	t.Helper()
	var once sync.Once
	releaseOnce := func() { once.Do(release) }
	t.Cleanup(releaseOnce)
	return releaseOnce
}

func assertAdmissionBudgetAvailable(t *testing.T, budget *semaphore.Weighted, bytes int64) {
	t.Helper()
	if !budget.TryAcquire(bytes) {
		t.Fatalf("decode budget could not reacquire its full %d-byte capacity", bytes)
	}
	budget.Release(bytes)
}

type inspectionAdmissionWaitContext struct {
	context.Context
	waitEntered chan struct{}
	once        sync.Once
}

func (ctx *inspectionAdmissionWaitContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waitEntered) })
	return ctx.Context.Done()
}

func TestDecodeAdmissionPreservesInspectionHeadroom(t *testing.T) {
	worker := &MediaWorker{
		decodeBudget:     semaphore.NewWeighted(2560 << 20),
		inspectionBudget: semaphore.NewWeighted(mediaruntime.InspectionDecodeReservationBytes),
		options: MediaOptions{
			MaximumConcurrentJobs: 2,
			MaximumDecodeBytes:    4 << 30,
		},
	}
	backgroundRelease, err := worker.reserveDerivativeDecodeBytes(context.Background(), 2560<<20)
	if err != nil {
		t.Fatalf("reserve maximum background decode = %v", err)
	}
	defer backgroundRelease()

	inspectionContext, cancelInspection := context.WithTimeout(context.Background(), time.Second)
	defer cancelInspection()
	inspectionRelease, err := worker.reserveInspectionDecode(inspectionContext)
	if err != nil {
		t.Fatalf("reserve inspection beside maximum background decode = %v", err)
	}
	inspectionRelease()

	if _, err := worker.reserveDerivativeDecodeBytes(context.Background(), (2560<<20)+1); err == nil {
		t.Fatal("background decode consumed reserved inspection headroom")
	}
}

func TestDecodeAdmissionDoesNotQueueInspectionBehindBlockedBackground(t *testing.T) {
	worker := &MediaWorker{
		decodeBudget:     semaphore.NewWeighted(2560 << 20),
		inspectionBudget: semaphore.NewWeighted(mediaruntime.InspectionDecodeReservationBytes),
		options: MediaOptions{
			MaximumConcurrentJobs: 3,
			MaximumDecodeBytes:    4 << 30,
		},
	}
	firstRelease, err := worker.reserveDerivativeDecodeBytes(context.Background(), 2560<<20)
	if err != nil {
		t.Fatalf("reserve first background decode = %v", err)
	}
	defer firstRelease()

	blockedContext, cancelBlocked := context.WithCancel(context.Background())
	blockedResult := make(chan error, 1)
	blockedAttempted := make(chan struct{})
	go func() {
		close(blockedAttempted)
		release, err := worker.reserveDerivativeDecodeBytes(blockedContext, 2560<<20)
		if err == nil {
			release()
		}
		blockedResult <- err
	}()
	<-blockedAttempted
	select {
	case err := <-blockedResult:
		t.Fatalf("second background reservation did not block: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	inspectionContext, cancelInspection := context.WithTimeout(context.Background(), time.Second)
	defer cancelInspection()
	inspectionRelease, err := worker.reserveInspectionDecode(inspectionContext)
	if err != nil {
		cancelBlocked()
		t.Fatalf("reserve inspection while another background waits = %v", err)
	}
	inspectionRelease()
	cancelBlocked()
	if err := <-blockedResult; err == nil {
		t.Fatal("second background unexpectedly acquired the full derivative partition")
	}
}

func TestInspectionDecodeAdmissionBorrowsOneReservationAndCapsAtFourGiB(t *testing.T) {
	worker := newMediaAdmissionTestWorker(4<<30, 4)
	inspectionBytes := mediaruntime.InspectionDecodeReservationBytes
	decodeBytes := worker.options.MaximumDecodeBytes - inspectionBytes

	dedicatedRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("reserve dedicated inspection lane = %v", err)
	}
	dedicatedRelease = releaseOnCleanup(t, dedicatedRelease)

	borrowedRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("borrow free general decode capacity = %v", err)
	}
	borrowedRelease = releaseOnCleanup(t, borrowedRelease)

	blockedContext, cancelBlocked := context.WithTimeout(context.Background(), time.Second)
	defer cancelBlocked()
	if release, err := worker.reserveInspectionDecode(blockedContext); !errors.Is(err, context.DeadlineExceeded) {
		if release != nil {
			release()
		}
		t.Fatalf("third inspection reservation = (%v, %v), want deadline while both lanes are occupied", release != nil, err)
	}

	borrowedRelease()
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, inspectionBytes)
	nextBorrowedRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("reacquire released general inspection reservation = %v", err)
	}
	nextBorrowedRelease = releaseOnCleanup(t, nextBorrowedRelease)
	nextBorrowedRelease()
	dedicatedRelease()
	assertAdmissionBudgetAvailable(t, worker.inspectionBudget, inspectionBytes)
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, decodeBytes)
}

func TestInspectionDecodeAdmissionFiveGiBCapsAtThreeReservations(t *testing.T) {
	worker := newMediaAdmissionTestWorker(5<<30, 4)
	inspectionBytes := mediaruntime.InspectionDecodeReservationBytes
	decodeBytes := worker.options.MaximumDecodeBytes - inspectionBytes
	releases := make([]func(), 0, 3)
	for i := 0; i < 3; i++ {
		release, err := worker.reserveInspectionDecode(context.Background())
		if err != nil {
			t.Fatalf("inspection reservation %d = %v", i+1, err)
		}
		releases = append(releases, releaseOnCleanup(t, release))
	}

	blockedContext, cancelBlocked := context.WithTimeout(context.Background(), time.Second)
	defer cancelBlocked()
	if release, err := worker.reserveInspectionDecode(blockedContext); !errors.Is(err, context.DeadlineExceeded) {
		if release != nil {
			release()
		}
		t.Fatalf("fourth inspection reservation = (%v, %v), want deadline at the aggregate budget", release != nil, err)
	}
	for _, release := range releases {
		release()
	}
	assertAdmissionBudgetAvailable(t, worker.inspectionBudget, inspectionBytes)
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, decodeBytes)
}

func TestInspectionDecodeAdmissionSmallGeneralPartitionWaitsCancellably(t *testing.T) {
	worker := newMediaAdmissionTestWorker((5<<30)/2, 2)
	inspectionBytes := mediaruntime.InspectionDecodeReservationBytes
	decodeBytes := worker.options.MaximumDecodeBytes - inspectionBytes
	dedicatedRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("reserve dedicated inspection lane = %v", err)
	}
	dedicatedRelease = releaseOnCleanup(t, dedicatedRelease)

	blockedContext, cancelBlocked := context.WithTimeout(context.Background(), time.Second)
	defer cancelBlocked()
	if release, err := worker.reserveInspectionDecode(blockedContext); !errors.Is(err, context.DeadlineExceeded) {
		if release != nil {
			release()
		}
		t.Fatalf("inspection with a 1 GiB general partition = (%v, %v), want cancellable wait", release != nil, err)
	}
	dedicatedRelease()
	reacquiredRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("reacquire dedicated inspection lane after cancellation = %v", err)
	}
	reacquiredRelease = releaseOnCleanup(t, reacquiredRelease)
	reacquiredRelease()
	assertAdmissionBudgetAvailable(t, worker.inspectionBudget, inspectionBytes)
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, decodeBytes)
}

func TestInspectionDecodeAdmissionWakesOnDedicatedReleaseWithGeneralHeld(t *testing.T) {
	worker := newMediaAdmissionTestWorker(4<<30, 3)
	decodeBytes := worker.options.MaximumDecodeBytes - mediaruntime.InspectionDecodeReservationBytes
	if err := worker.decodeBudget.Acquire(context.Background(), decodeBytes); err != nil {
		t.Fatalf("occupy general decode partition = %v", err)
	}
	generalRelease := func() { worker.decodeBudget.Release(decodeBytes) }
	generalRelease = releaseOnCleanup(t, generalRelease)

	dedicatedRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("reserve dedicated inspection lane = %v", err)
	}
	dedicatedRelease = releaseOnCleanup(t, dedicatedRelease)

	baseContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx := &inspectionAdmissionWaitContext{Context: baseContext, waitEntered: make(chan struct{})}
	type result struct {
		release func()
		err     error
	}
	resultCh := make(chan result, 1)
	go func() {
		release, err := worker.reserveInspectionDecode(ctx)
		resultCh <- result{release: release, err: err}
	}()
	select {
	case <-ctx.waitEntered:
	case got := <-resultCh:
		if got.release != nil {
			got.release()
		}
		t.Fatalf("inspection did not enter admission wait with both partitions occupied: %v", got.err)
	case <-baseContext.Done():
		t.Fatalf("inspection never reached its cancellable admission wait: %v", baseContext.Err())
	}
	dedicatedRelease()

	select {
	case got := <-resultCh:
		if got.err != nil {
			t.Fatalf("waiting inspection did not reacquire the dedicated lane: %v", got.err)
		}
		got.release = releaseOnCleanup(t, got.release)
		got.release()
	case <-baseContext.Done():
		t.Fatalf("inspection did not wake from the dedicated lane while general capacity remained occupied: %v", ctx.Err())
	}
	if worker.decodeBudget.TryAcquire(1) {
		worker.decodeBudget.Release(1)
		t.Fatal("waiting inspection consumed general capacity while the general partition was occupied")
	}
	generalRelease()
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, decodeBytes)
	assertAdmissionBudgetAvailable(t, worker.inspectionBudget, mediaruntime.InspectionDecodeReservationBytes)
}

func TestInspectionDecodeAdmissionCancelledContextTakesNoCapacity(t *testing.T) {
	worker := newMediaAdmissionTestWorker(4<<30, 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if release, err := worker.reserveInspectionDecode(ctx); !errors.Is(err, context.Canceled) {
		if release != nil {
			release()
		}
		t.Fatalf("cancelled inspection reservation = (%v, %v), want context cancellation", release != nil, err)
	}
	assertAdmissionBudgetAvailable(t, worker.inspectionBudget, mediaruntime.InspectionDecodeReservationBytes)
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, worker.options.MaximumDecodeBytes-mediaruntime.InspectionDecodeReservationBytes)
}

func TestInspectionDecodeAdmissionSerializesConcurrencyOne(t *testing.T) {
	worker := newMediaAdmissionTestWorker(4<<30, 1)
	backgroundRelease, err := worker.reserveDerivativeDecodeBytes(context.Background(), 1<<30)
	if err != nil {
		t.Fatalf("reserve background decode on the shared concurrency-one budget = %v", err)
	}
	backgroundRelease = releaseOnCleanup(t, backgroundRelease)

	blockedContext, cancelBlocked := context.WithTimeout(context.Background(), time.Second)
	defer cancelBlocked()
	if release, err := worker.reserveInspectionDecode(blockedContext); !errors.Is(err, context.DeadlineExceeded) {
		if release != nil {
			release()
		}
		t.Fatalf("concurrency-one inspection = (%v, %v), want serialization behind the full shared budget", release != nil, err)
	}
	backgroundRelease()
	inspectionRelease, err := worker.reserveInspectionDecode(context.Background())
	if err != nil {
		t.Fatalf("inspection after shared budget release = %v", err)
	}
	inspectionRelease = releaseOnCleanup(t, inspectionRelease)
	inspectionRelease()
	assertAdmissionBudgetAvailable(t, worker.decodeBudget, worker.options.MaximumDecodeBytes)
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
