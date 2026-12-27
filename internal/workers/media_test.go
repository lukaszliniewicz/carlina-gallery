package workers

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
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

func TestMediaWorkerReapsBackgroundPregenerationWithBoundedLimit(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		maximumJobs int
		wantLimit   int
	}{
		{name: "below cap", maximumJobs: 7, wantLimit: 7},
		{name: "above cap", maximumJobs: 1200, wantLimit: 1000},
	} {
		t.Run(test.name, func(t *testing.T) {
			processor := &stubDerivativePreparationProcessor{backgroundReapErr: errors.New("stop after recovery call")}
			worker := &MediaWorker{derivativePreparation: processor}
			_, err := worker.RunOnce(context.Background(), test.maximumJobs)
			if err == nil || err.Error() != "reap expired background pregeneration: stop after recovery call" {
				t.Fatalf("RunOnce() error = %v", err)
			}
			if len(processor.reapCalls) != 2 || processor.reapCalls[0] != test.wantLimit || processor.reapCalls[1] != test.wantLimit {
				t.Fatalf("reaper limits = %v, want [%d %d]", processor.reapCalls, test.wantLimit, test.wantLimit)
			}
		})
	}
}

func TestMediaWorkerRejectsInvalidMaximumBeforeRecovery(t *testing.T) {
	t.Parallel()
	for _, maximumJobs := range []int{0, 10001} {
		processor := &stubDerivativePreparationProcessor{}
		worker := &MediaWorker{derivativePreparation: processor}
		if _, err := worker.RunOnce(context.Background(), maximumJobs); err == nil || len(processor.reapCalls) != 0 {
			t.Fatalf("invalid maximum %d: error=%v recovery calls=%v", maximumJobs, err, processor.reapCalls)
		}
	}
}

type stubDerivativePreparationProcessor struct {
	reapCalls         []int
	backgroundReapErr error
}

func (*stubDerivativePreparationProcessor) ProcessDerivativePreparation(context.Context, jobs.Job) (jobs.State, error) {
	return "", nil
}

func (*stubDerivativePreparationProcessor) FailDerivativePreparation(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error) {
	return jobs.Job{}, nil
}

func (*stubDerivativePreparationProcessor) ProcessDerivativePreparationExecutionProjection(context.Context, jobs.Job) (jobs.State, error) {
	return "", nil
}

func (*stubDerivativePreparationProcessor) FailDerivativePreparationExecutionProjection(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error) {
	return jobs.Job{}, nil
}

func (processor *stubDerivativePreparationProcessor) ReapExpiredDerivativePreparationExecutionProjections(_ context.Context, limit int) (int, error) {
	processor.reapCalls = append(processor.reapCalls, limit)
	return 0, nil
}

func (processor *stubDerivativePreparationProcessor) ReapExpiredBackgroundPregeneration(_ context.Context, limit int) (int, error) {
	processor.reapCalls = append(processor.reapCalls, limit)
	return 0, processor.backgroundReapErr
}

func (*stubDerivativePreparationProcessor) ProcessBackgroundPregeneration(context.Context, jobs.Job) (jobs.State, error) {
	return "", nil
}

func TestDecodeDerivativePayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeDerivativePayload(json.RawMessage(`{"derivative_id":"00000000-0000-4000-8000-000000000001"}`))
	if err != nil || payload.DerivativeID == "" {
		t.Fatalf("decodeDerivativePayload() = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"derivative_id":"x","extra":true}`,
		`{"derivative_id":"x"}{"derivative_id":"y"}`,
		`[]`,
	} {
		if _, err := decodeDerivativePayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeDerivativePayload(%s) error = nil", document)
		}
	}
}

func TestDecodeDerivativeOperationPayloadIsStrict(t *testing.T) {
	t.Parallel()

	payload, err := decodeDerivativeOperationPayload(json.RawMessage(`{"operation_id":"00000000-0000-4000-8000-000000000001"}`))
	if err != nil || payload.OperationID == "" {
		t.Fatalf("decodeDerivativeOperationPayload() = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"operation_id":"x","extra":true}`,
		`{"operation_id":"x"}{"operation_id":"y"}`,
		`[]`,
	} {
		if _, err := decodeDerivativeOperationPayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeDerivativeOperationPayload(%s) error = nil", document)
		}
	}
}

func TestDecodeDerivativeBackfillPayloadIsStrict(t *testing.T) {
	t.Parallel()

	document := json.RawMessage(`{
		"library_id":"00000000-0000-4000-8000-000000000001",
		"policy_id":"00000000-0000-4000-8000-000000000002",
		"after_revision_id":""
	}`)
	payload, err := decodeDerivativeBackfillPayload(document)
	if err != nil || payload.LibraryID == "" || payload.PolicyID == "" {
		t.Fatalf("decodeDerivativeBackfillPayload() = %+v, %v", payload, err)
	}
	for _, invalid := range []string{
		`{}`,
		`{"library_id":"x","policy_id":"","after_revision_id":""}`,
		`{"library_id":"x","policy_id":"y","extra":true}`,
		`{"library_id":"x","policy_id":"y"}{}`,
		`[]`,
	} {
		if _, err := decodeDerivativeBackfillPayload(json.RawMessage(invalid)); err == nil {
			t.Errorf("decodeDerivativeBackfillPayload(%s) error = nil", invalid)
		}
	}
}

func TestRunMediaJobsReservesInspectionLaneAheadOfQueuedBackgroundWork(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var mutex sync.Mutex
	background := []jobs.Job{
		{ID: "background-a", Kind: "media.derivative_operation"},
		{ID: "background-b", Kind: "media.derivative_operation"},
	}
	inspectionAvailable := false
	inspectionPolled := make(chan struct{}, 1)
	claim := func(_ context.Context, inspectionOnly bool) (jobs.Job, bool, error) {
		mutex.Lock()
		defer mutex.Unlock()
		if inspectionOnly {
			select {
			case inspectionPolled <- struct{}{}:
			default:
			}
			if !inspectionAvailable {
				return jobs.Job{}, false, nil
			}
			inspectionAvailable = false
			return jobs.Job{ID: "inspection", Kind: mediaInspectionJobKind}, true, nil
		}
		if len(background) == 0 {
			return jobs.Job{}, false, nil
		}
		job := background[0]
		background = background[1:]
		return job, true, nil
	}

	backgroundAStarted := make(chan struct{}, 1)
	inspectionStarted := make(chan struct{}, 1)
	backgroundBStarted := make(chan struct{}, 1)
	releaseBackgroundA := make(chan struct{})
	process := func(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
		switch job.ID {
		case "background-a":
			backgroundAStarted <- struct{}{}
			select {
			case <-releaseBackgroundA:
			case <-ctx.Done():
				return ctx.Err()
			}
		case "inspection":
			inspectionStarted <- struct{}{}
		case "background-b":
			backgroundBStarted <- struct{}{}
		default:
			return errors.New("unexpected media test job")
		}
		summary.Succeeded++
		return nil
	}

	type runResult struct {
		summary MediaSummary
		err     error
	}
	completed := make(chan runResult, 1)
	go func() {
		summary, err := runMediaJobs(testContext, 3, 2, claim, process)
		completed <- runResult{summary: summary, err: err}
	}()

	waitForMediaSignal(t, testContext, backgroundAStarted, "background A start")
	waitForMediaSignal(t, testContext, inspectionPolled, "inspection lane poll")
	mutex.Lock()
	inspectionAvailable = true
	mutex.Unlock()
	waitForMediaSignal(t, testContext, inspectionStarted, "inspection start")
	select {
	case <-backgroundBStarted:
		t.Fatal("background B started before the reserved inspection")
	default:
	}
	close(releaseBackgroundA)
	result := waitForMediaResult(t, testContext, completed)
	if result.err != nil || result.summary.Claimed != 3 || result.summary.Succeeded != 3 {
		t.Fatalf("runMediaJobs() = %+v, %v", result.summary, result.err)
	}
}

func TestRunMediaJobsDoesNotReservePhantomInspectionClaim(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var mutex sync.Mutex
	background := []jobs.Job{
		{ID: "background-a", Kind: "media.derivative_operation"},
		{ID: "background-b", Kind: "media.derivative_operation"},
	}
	inspectionPolled := make(chan struct{}, 1)
	claim := func(_ context.Context, inspectionOnly bool) (jobs.Job, bool, error) {
		mutex.Lock()
		defer mutex.Unlock()
		if inspectionOnly {
			select {
			case inspectionPolled <- struct{}{}:
			default:
			}
			return jobs.Job{}, false, nil
		}
		if len(background) == 0 {
			return jobs.Job{}, false, nil
		}
		job := background[0]
		background = background[1:]
		return job, true, nil
	}

	backgroundAStarted := make(chan struct{}, 1)
	backgroundBStarted := make(chan struct{}, 1)
	releaseBackgroundA := make(chan struct{})
	releaseBackgroundB := make(chan struct{})
	process := func(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
		switch job.ID {
		case "background-a":
			backgroundAStarted <- struct{}{}
			select {
			case <-releaseBackgroundA:
			case <-ctx.Done():
				return ctx.Err()
			}
		case "background-b":
			backgroundBStarted <- struct{}{}
			select {
			case <-releaseBackgroundB:
			case <-ctx.Done():
				return ctx.Err()
			}
		default:
			return errors.New("unexpected media test job")
		}
		summary.Succeeded++
		return nil
	}

	type runResult struct {
		summary MediaSummary
		err     error
	}
	completed := make(chan runResult, 1)
	go func() {
		summary, err := runMediaJobs(testContext, 2, 2, claim, process)
		completed <- runResult{summary: summary, err: err}
	}()
	waitForMediaSignal(t, testContext, backgroundAStarted, "first background start")
	waitForMediaSignal(t, testContext, inspectionPolled, "first inspection lane poll")
	close(releaseBackgroundA)
	waitForMediaSignal(t, testContext, backgroundBStarted, "second background start without an idle poll interval")
	close(releaseBackgroundB)
	result := waitForMediaResult(t, testContext, completed)
	if result.err != nil || result.summary.Claimed != 2 || result.summary.Succeeded != 2 {
		t.Fatalf("runMediaJobs() = %+v, %v", result.summary, result.err)
	}
}

func TestRunMediaJobsReturnsWhenQueueIsEmpty(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	calls := 0
	summary, err := runMediaJobs(testContext, 3, 2,
		func(context.Context, bool) (jobs.Job, bool, error) {
			calls++
			return jobs.Job{}, false, nil
		},
		func(context.Context, jobs.Job, *MediaSummary) error {
			t.Fatal("process must not be called for an empty queue")
			return nil
		},
	)
	if err != nil || summary.Claimed != 0 || calls != 1 {
		t.Fatalf("runMediaJobs(empty) = %+v, %v after %d claims", summary, err, calls)
	}
}

func TestRunMediaJobsKeepsMaxJobBehaviorAtConcurrencyOne(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	queued := []jobs.Job{
		{ID: "first", Kind: "media.derivative_operation"},
		{ID: "second", Kind: "media.derivative_operation"},
	}
	inspectionClaims := 0
	claim := func(_ context.Context, inspectionOnly bool) (jobs.Job, bool, error) {
		if inspectionOnly {
			inspectionClaims++
			return jobs.Job{}, false, nil
		}
		if len(queued) == 0 {
			return jobs.Job{}, false, nil
		}
		job := queued[0]
		queued = queued[1:]
		return job, true, nil
	}
	summary, err := runMediaJobs(testContext, 2, 1, claim,
		func(_ context.Context, _ jobs.Job, local *MediaSummary) error {
			local.Succeeded++
			return nil
		},
	)
	if err != nil || summary.Claimed != 2 || summary.Succeeded != 2 || inspectionClaims != 0 {
		t.Fatalf("runMediaJobs(concurrency one) = %+v, %v; inspection claims=%d", summary, err, inspectionClaims)
	}
}

func TestRunMediaJobsCancelsInspectionPolling(t *testing.T) {
	testContext, cancel := context.WithCancel(context.Background())
	defer cancel()

	inspectionPolled := make(chan struct{}, 1)
	claimedBackground := false
	claim := func(_ context.Context, inspectionOnly bool) (jobs.Job, bool, error) {
		if inspectionOnly {
			select {
			case inspectionPolled <- struct{}{}:
			default:
			}
			return jobs.Job{}, false, nil
		}
		if claimedBackground {
			return jobs.Job{}, false, nil
		}
		claimedBackground = true
		return jobs.Job{ID: "background", Kind: "media.derivative_operation"}, true, nil
	}
	started := make(chan struct{}, 1)
	process := func(ctx context.Context, job jobs.Job, summary *MediaSummary) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}

	completed := make(chan error, 1)
	go func() {
		_, err := runMediaJobs(testContext, 2, 2, claim, process)
		completed <- err
	}()
	waitForMediaSignal(t, testContext, started, "background start")
	waitForMediaSignal(t, testContext, inspectionPolled, "inspection lane poll")
	cancel()
	if err := waitForMediaError(t, completed); !errors.Is(err, context.Canceled) {
		t.Fatalf("runMediaJobs(cancelled) error = %v, want context cancellation", err)
	}
}

func TestRunMediaJobsPreservesProcessingFailureAfterClaimCancellation(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	queued := []jobs.Job{
		{ID: "first", Kind: "media.derivative_operation"},
		{ID: "second", Kind: "media.derivative_operation"},
	}
	claimCalls := 0
	claimCancellationObserved := make(chan struct{}, 1)
	claim := func(_ context.Context, inspectionOnly bool) (jobs.Job, bool, error) {
		claimCalls++
		if inspectionOnly {
			claimCancellationObserved <- struct{}{}
			return jobs.Job{}, false, context.Canceled
		}
		if len(queued) == 0 {
			return jobs.Job{}, false, nil
		}
		job := queued[0]
		queued = queued[1:]
		return job, true, nil
	}

	cleanupFailure := errors.New("synthetic lease cleanup failure")
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	process := func(_ context.Context, job jobs.Job, summary *MediaSummary) error {
		started <- struct{}{}
		<-release
		if job.ID == "first" {
			summary.Retried++
			return cleanupFailure
		}
		summary.Succeeded++
		return nil
	}

	type runResult struct {
		summary MediaSummary
		err     error
	}
	completed := make(chan runResult, 1)
	go func() {
		summary, err := runMediaJobs(testContext, 5, 3, claim, process)
		completed <- runResult{summary: summary, err: err}
	}()

	waitForMediaSignal(t, testContext, started, "first media job start")
	waitForMediaSignal(t, testContext, started, "second media job start")
	waitForMediaSignal(t, testContext, claimCancellationObserved, "inspection claim cancellation")
	close(release)
	result := waitForMediaResult(t, testContext, completed)
	if !errors.Is(result.err, cleanupFailure) {
		t.Fatalf("runMediaJobs() error = %v, want synthetic cleanup failure to survive claim cancellation", result.err)
	}
	if !errors.Is(result.err, ErrMediaJobProcessing) || !errors.Is(result.err, context.Canceled) {
		t.Fatalf("runMediaJobs() error = %v, want processing sentinel and claim cancellation causes", result.err)
	}
	if result.summary.Claimed != 2 || result.summary.Succeeded != 1 || result.summary.Retried != 1 {
		t.Fatalf("runMediaJobs() summary = %+v, want two drained jobs with merged outcomes", result.summary)
	}
	if claimCalls != 3 {
		t.Fatalf("claim calls = %d, want two job claims and one stopping inspection claim", claimCalls)
	}
}

func TestRunMediaJobsCleanCancellationAfterSuccessfulDrain(t *testing.T) {
	testContext, stopTest := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopTest()
	runContext, cancel := context.WithCancel(testContext)
	defer cancel()

	claimCalls := 0
	claim := func(context.Context, bool) (jobs.Job, bool, error) {
		claimCalls++
		return jobs.Job{ID: "active", Kind: "media.derivative_operation"}, true, nil
	}
	started := make(chan struct{}, 1)
	process := func(ctx context.Context, _ jobs.Job, summary *MediaSummary) error {
		started <- struct{}{}
		<-ctx.Done()
		summary.Succeeded++
		return nil
	}
	type runResult struct {
		summary MediaSummary
		err     error
	}
	completed := make(chan runResult, 1)
	go func() {
		summary, err := runMediaJobs(runContext, 3, 1, claim, process)
		completed <- runResult{summary: summary, err: err}
	}()

	waitForMediaSignal(t, testContext, started, "active media job start")
	cancel()
	result := waitForMediaResult(t, testContext, completed)
	if !errors.Is(result.err, context.Canceled) || errors.Is(result.err, ErrMediaJobProcessing) {
		t.Fatalf("runMediaJobs() error = %v, want ordinary cancellation without processing failure", result.err)
	}
	if result.summary.Claimed != 1 || result.summary.Succeeded != 1 || claimCalls != 1 {
		t.Fatalf("runMediaJobs() summary = %+v after %d claims, want one successful drain and no further claims", result.summary, claimCalls)
	}
}

func TestRunMediaJobsAccountsConcurrentResults(t *testing.T) {
	testContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var mutex sync.Mutex
	queued := make([]jobs.Job, 0, 12)
	for index := 0; index < 12; index++ {
		queued = append(queued, jobs.Job{ID: string(rune('a' + index)), Kind: "media.derivative_operation"})
	}
	claim := func(_ context.Context, inspectionOnly bool) (jobs.Job, bool, error) {
		if inspectionOnly {
			return jobs.Job{}, false, nil
		}
		mutex.Lock()
		defer mutex.Unlock()
		if len(queued) == 0 {
			return jobs.Job{}, false, nil
		}
		job := queued[0]
		queued = queued[1:]
		return job, true, nil
	}
	started := make(chan struct{}, 12)
	release := make(chan struct{})
	process := func(_ context.Context, _ jobs.Job, summary *MediaSummary) error {
		started <- struct{}{}
		<-release
		summary.Succeeded++
		return nil
	}
	type runResult struct {
		summary MediaSummary
		err     error
	}
	completed := make(chan runResult, 1)
	go func() {
		summary, err := runMediaJobs(testContext, 12, 3, claim, process)
		completed <- runResult{summary: summary, err: err}
	}()
	waitForMediaSignal(t, testContext, started, "first background start")
	waitForMediaSignal(t, testContext, started, "second background start")
	close(release)
	result := waitForMediaResult(t, testContext, completed)
	if result.err != nil || result.summary.Claimed != 12 || result.summary.Succeeded != 12 {
		t.Fatalf("runMediaJobs(concurrent) = %+v, %v", result.summary, result.err)
	}
	mutex.Lock()
	remaining := len(queued)
	mutex.Unlock()
	if remaining != 0 {
		t.Fatalf("remaining queued background jobs = %d, want no phantom reserved claim", remaining)
	}
}

func waitForMediaSignal(t *testing.T, context context.Context, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-context.Done():
		t.Fatalf("timed out waiting for %s: %v", description, context.Err())
	}
}

func waitForMediaResult[T any](t *testing.T, context context.Context, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-context.Done():
		var zero T
		t.Fatalf("timed out waiting for media worker result: %v", context.Err())
		return zero
	}
}

func waitForMediaError(t *testing.T, result <-chan error) error {
	t.Helper()
	return <-result
}

func (*stubDerivativePreparationProcessor) ProcessDerivativePreparationRefinement(context.Context, jobs.Job) (jobs.State, error) {
	return jobs.StateSucceeded, nil
}
func (*stubDerivativePreparationProcessor) FailDerivativePreparationRefinement(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error) {
	return jobs.Job{State: jobs.StateDead}, nil
}

func TestMediaWorkerRoutesFinitePreparationAndClosedSummary(t *testing.T) {
	t.Parallel()
	worker := &MediaWorker{derivativePreparation: &stubDerivativePreparationProcessor{}}
	var summary MediaSummary
	if err := worker.processDerivativePreparationRefinement(context.Background(), jobs.Job{Kind: catalog.DerivativePreparationRefinementJobKind}, &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Succeeded != 1 || summary.Retried != 0 || summary.Dead != 0 || summary.Cancelled != 0 {
		t.Fatalf("summary=%+v", summary)
	}
}
