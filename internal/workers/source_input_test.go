package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

func TestDecodeSourceInputPayloadIsStrictAndCanonical(t *testing.T) {
	t.Parallel()

	const revisionID = "00000000-0000-4000-8000-000000000001"
	payload, err := decodeSourceInputPayload(json.RawMessage(`{"revision_id":"` + revisionID + `"}`))
	if err != nil || payload.RevisionID != revisionID {
		t.Fatalf("decodeSourceInputPayload() = %+v, %v", payload, err)
	}
	for _, document := range []string{
		`{}`,
		`{"revision_id":"x"}`,
		`{"revision_id":"` + revisionID + `","extra":true}`,
		`{"revision_id":"` + revisionID + `"}{"revision_id":"` + revisionID + `"}`,
		`[]`,
	} {
		if _, err := decodeSourceInputPayload(json.RawMessage(document)); err == nil {
			t.Errorf("decodeSourceInputPayload(%s) error = nil", document)
		}
	}
}

func TestSourceInputWorkerOpensPinnedRevisionAndAtomicallyCompletes(t *testing.T) {
	t.Parallel()

	const (
		revisionID = "00000000-0000-4000-8000-000000000010"
		digest     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		policyID   = "00000000-0000-4000-8000-000000000011"
		policySum  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	body := &sourceWorkerTestBody{Reader: strings.NewReader("pinned bytes")}
	materializer := &sourceInputMaterializerTestDouble{
		sourceMaterializerTestDouble: &sourceMaterializerTestDouble{},
		original: gallerysource.SourceInputOriginal{
			MaterializationOriginal: gallerysource.MaterializationOriginal{
				MaterializationID: "00000000-0000-4000-8000-000000000001",
				SourceObjectID:    "00000000-0000-4000-8000-000000000002",
				AssetID:           "00000000-0000-4000-8000-000000000003",
				LibraryID:         "00000000-0000-4000-8000-000000000004",
				BackendKey:        "source.input",
				Name:              "source.jpg",
				MediaType:         "image/jpeg",
				ETag:              `"current"`,
				Bytes:             12,
				Body:              body,
			},
			RevisionID:          revisionID,
			ExpectedSHA256:      digest,
			SelectionPolicyID:   policyID,
			SelectionGeneration: 7,
			SelectionDigest:     policySum,
		},
	}
	cacher := &sourceInputCacherTestDouble{sourceCacherTestDouble: &sourceCacherTestDouble{}}
	jobRepository := &sourceInputJobRepositoryTestDouble{sourceJobRepositoryTestDouble: &sourceJobRepositoryTestDouble{}}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	job := sourceWorkerTestJob("source.input")
	job.Payload = json.RawMessage(`{"revision_id":"` + revisionID + `"}`)
	var summary SourceSummary
	if err := worker.process(context.Background(), job, &summary); err != nil {
		t.Fatalf("process(source.input) error = %v", err)
	}
	if materializer.openRevisionID != revisionID || cacher.reacquireCalls != 1 || cacher.request.RevisionID != revisionID {
		t.Fatalf("source input request = open %q, reacquire calls %d, revision %q",
			materializer.openRevisionID, cacher.reacquireCalls, cacher.request.RevisionID)
	}
	if cacher.request.SHA256 != digest || cacher.request.SelectionPolicyID != policyID ||
		cacher.request.SelectionGeneration != 7 || cacher.request.SelectionDigest != policySum {
		t.Fatalf("source input immutable/current-policy request = %+v", cacher.request)
	}
	if cacher.request.BackendKey != "source.input" || cacher.request.Bytes != 12 || cacher.request.Filename != "source.jpg" ||
		cacher.body != "pinned bytes" || !body.closed {
		t.Fatalf("source input stream/request = %+v body=%q closed=%v", cacher.request, cacher.body, body.closed)
	}
	if summary.Succeeded != 1 || summary.Retried != 0 || jobRepository.completeCalls != 0 || jobRepository.failCalls != 0 {
		t.Fatalf("source input completion summary=%+v Complete calls=%d Fail calls=%d",
			summary, jobRepository.completeCalls, jobRepository.failCalls)
	}
}

func TestSourceInputCapacityUsesNeutralDeferral(t *testing.T) {
	t.Parallel()

	const revisionID = "00000000-0000-4000-8000-000000000020"
	for _, test := range []struct {
		name         string
		kind         string
		openErr      error
		cacheErr     error
		reacquireErr error
	}{
		{name: "materialization admission", kind: "source.materialize", openErr: catalog.ErrSourceInputCapacity},
		{name: "materialization cache", kind: "source.materialize", cacheErr: catalog.ErrSourceInputCapacity},
		{name: "reacquisition admission", kind: "source.input", openErr: catalog.ErrSourceInputCapacity},
		{name: "reacquisition staging", kind: "source.input", reacquireErr: catalog.ErrSourceInputCapacity},
	} {
		t.Run(test.name, func(t *testing.T) {
			materializationBody := &sourceWorkerTestBody{Reader: strings.NewReader("pinned bytes")}
			if test.name == "materialization admission" {
				materializationBody = nil
			}
			baseMaterializer := &sourceMaterializerTestDouble{
				original: gallerysource.MaterializationOriginal{
					MaterializationID: "00000000-0000-4000-8000-000000000001",
					SourceObjectID:    "00000000-0000-4000-8000-000000000002",
					AssetID:           "00000000-0000-4000-8000-000000000003",
					LibraryID:         "00000000-0000-4000-8000-000000000004",
					BackendKey:        "source.input",
					Name:              "source.jpg",
					MediaType:         "image/jpeg",
					ETag:              `"current"`,
					Bytes:             12,
					Body:              materializationBody,
				},
				openErr: test.openErr,
			}
			inputOriginal := gallerysource.SourceInputOriginal{
				MaterializationOriginal: baseMaterializer.original,
				RevisionID:              revisionID,
				ExpectedSHA256:          strings.Repeat("a", 64),
				SelectionPolicyID:       "00000000-0000-4000-8000-000000000021",
				SelectionGeneration:     3,
				SelectionDigest:         strings.Repeat("b", 64),
			}
			if test.name == "reacquisition admission" {
				inputOriginal.Body = nil
			}
			materializer := &sourceInputMaterializerTestDouble{
				sourceMaterializerTestDouble: baseMaterializer,
				original:                     inputOriginal,
				openInputErr:                 test.openErr,
			}
			cacher := &sourceInputCacherTestDouble{
				sourceCacherTestDouble: &sourceCacherTestDouble{err: test.cacheErr},
				reacquireErr:           test.reacquireErr,
			}
			jobRepository := &sourceInputJobRepositoryTestDouble{sourceJobRepositoryTestDouble: &sourceJobRepositoryTestDouble{}}
			worker := &SourceWorker{
				jobs: jobRepository, materializer: materializer, cacher: cacher,
				options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
			}
			job := sourceWorkerTestJob(test.kind)
			if test.kind == "source.input" {
				job.Payload = json.RawMessage(`{"revision_id":"` + revisionID + `"}`)
			}
			var summary SourceSummary
			if err := worker.process(context.Background(), job, &summary); err != nil {
				t.Fatalf("process(%s) error = %v", test.kind, err)
			}
			if jobRepository.deferCalls != 1 || jobRepository.deferReason.Retryable != true ||
				jobRepository.deferReason.Code != "source.input_capacity" || jobRepository.failCalls != 0 ||
				jobRepository.deferDelay != sourceInputRetryDelay || baseMaterializer.failCalls != 0 ||
				summary.Retried != 1 || summary.InputCapacityDeferred != 1 || summary.Dead != 0 {
				t.Fatalf("neutral capacity handoff: defers=%d reason=%+v job failures=%d materializer failures=%d summary=%+v",
					jobRepository.deferCalls, jobRepository.deferReason, jobRepository.failCalls,
					baseMaterializer.failCalls, summary)
			}
			if test.name == "reacquisition admission" && cacher.reacquireCalls != 0 {
				t.Fatalf("reacquirer called after admission rejected input: %d", cacher.reacquireCalls)
			}
			if test.name == "materialization cache" && cacher.calls != 1 {
				t.Fatalf("cache calls = %d, want 1", cacher.calls)
			}
		})
	}
}

func TestWorkWaitsWhileNextcloudIsOff(t *testing.T) {
	t.Parallel()
	off := fmt.Errorf("%w: %w", gallerysource.ErrRemote, nextcloudsettings.ErrSwitchedOff)
	unpublished := fmt.Errorf("%w: %w", catalog.ErrSourceAuthorityLost, off)
	input := sourceWorkerTestJob("source.input")
	input.Payload = json.RawMessage(`{"revision_id":"00000000-0000-4000-8000-000000000020"}`)
	for _, test := range []struct {
		name                                          string
		job                                           jobs.Job
		openErr, cacheErr, reacquireErr, reconcileErr error
		mutateErr                                     error
	}{
		{name: "open a photo", job: sourceWorkerTestJob("source.materialize"), openErr: off},
		{name: "store a photo", job: sourceWorkerTestJob("source.materialize"), cacheErr: unpublished},
		{name: "open a photo again", job: input, openErr: off},
		{name: "store a photo again", job: input, reacquireErr: unpublished},
		{name: "look for new photos", job: sourceReconcileTestJob(), reconcileErr: off},
		{
			name: "trash a photo", job: sourceWorkerTestJob("source.mutation"),
			mutateErr: fmt.Errorf("%w: %w", sourcemutation.ErrRemoteTruthUncertain, nextcloudsettings.ErrSwitchedOff),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			materializer := &sourceInputMaterializerTestDouble{
				sourceMaterializerTestDouble: &sourceMaterializerTestDouble{openErr: test.openErr, reconcileErr: test.reconcileErr},
				original:                     gallerysource.SourceInputOriginal{RevisionID: "00000000-0000-4000-8000-000000000020"},
				openInputErr:                 test.openErr,
			}
			jobRepository := &sourceInputJobRepositoryTestDouble{sourceJobRepositoryTestDouble: &sourceJobRepositoryTestDouble{}}
			mutations := &sourceMutationProcessorTestDouble{processErr: test.mutateErr}
			worker := &SourceWorker{
				jobs: jobRepository, materializer: materializer, mutations: mutations,
				cacher: &sourceInputCacherTestDouble{
					sourceCacherTestDouble: &sourceCacherTestDouble{err: test.cacheErr}, reacquireErr: test.reacquireErr,
				},
				options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
			}
			var summary SourceSummary
			if err := worker.process(t.Context(), test.job, &summary); err != nil {
				t.Fatal(err)
			}
			if jobRepository.deferCalls != 1 || jobRepository.deferDelay != nextcloudRetryDelay ||
				jobRepository.failCalls != 0 || materializer.failCalls != 0 || mutations.failCalls != 0 || summary != (SourceSummary{Retried: 1}) {
				t.Fatalf("deferred %d times for %s, failed %d, %d and %d times, summary %+v", jobRepository.deferCalls,
					jobRepository.deferDelay, jobRepository.failCalls, materializer.failCalls, mutations.failCalls, summary)
			}
		})
	}
}

func TestSourceWorkerStopsBatchAfterCapacityDeferralAndReclaimsOnNextCall(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{openErr: catalog.ErrSourceInputCapacity}
	cacher := &sourceInputCacherTestDouble{
		sourceCacherTestDouble: &sourceCacherTestDouble{},
		reclaimed:              3,
	}
	jobRepository := &sourceInputJobRepositoryTestDouble{
		sourceJobRepositoryTestDouble: &sourceJobRepositoryTestDouble{
			claimedJobs: []jobs.Job{
				sourceWorkerTestJob("source.materialize"),
				sourceWorkerTestJob("source.materialize"),
			},
		},
	}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}

	first, err := worker.RunOnce(context.Background(), 2)
	if err != nil {
		t.Fatalf("first RunOnce() error = %v", err)
	}
	if first.Claimed != 1 || first.Retried != 1 || first.InputCapacityDeferred != 1 ||
		jobRepository.claimIndex != 1 || cacher.reclaimCalls != 1 || first.InputsReclaimed != 3 {
		t.Fatalf("first RunOnce() = %+v claim index=%d reclaims=%d", first, jobRepository.claimIndex, cacher.reclaimCalls)
	}

	second, err := worker.RunOnce(context.Background(), 2)
	if err != nil {
		t.Fatalf("second RunOnce() error = %v", err)
	}
	if second.Claimed != 1 || second.InputCapacityDeferred != 1 ||
		jobRepository.claimIndex != 2 || cacher.reclaimCalls != 2 || second.InputsReclaimed != 3 {
		t.Fatalf("second RunOnce() = %+v claim index=%d reclaims=%d", second, jobRepository.claimIndex, cacher.reclaimCalls)
	}
}

func TestSourceWorkerStillDrainsSuccessfulFullBatch(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{original: gallerysource.MaterializationOriginal{
		MaterializationID: "00000000-0000-4000-8000-000000000001",
		SourceObjectID:    "00000000-0000-4000-8000-000000000002",
		AssetID:           "00000000-0000-4000-8000-000000000003",
		LibraryID:         "00000000-0000-4000-8000-000000000004",
		BackendKey:        "source.input",
		Body:              &sourceWorkerTestBody{Reader: strings.NewReader("source bytes")},
	}}
	cacher := &sourceCacherTestDouble{}
	jobRepository := &sourceJobRepositoryTestDouble{claimedJobs: []jobs.Job{
		sourceWorkerTestJob("source.materialize"),
		sourceWorkerTestJob("source.materialize"),
	}}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}

	summary, err := worker.RunOnce(context.Background(), 2)
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if summary.Claimed != 2 || summary.Succeeded != 2 || summary.InputCapacityDeferred != 0 ||
		jobRepository.claimIndex != 2 || cacher.calls != 2 {
		t.Fatalf("successful full batch summary=%+v claim index=%d cache calls=%d",
			summary, jobRepository.claimIndex, cacher.calls)
	}
}

func TestSourceCapacityAggregateExcludesFailedAndCancelledDeferrals(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		deferErr   error
		wantRetry  int
		wantCancel int
		wantError  bool
	}{
		{name: "cancelled", deferErr: jobs.ErrCancellationRequested, wantCancel: 1},
		{name: "failed", deferErr: errors.New("deferral failed"), wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			materializer := &sourceMaterializerTestDouble{openErr: catalog.ErrSourceInputCapacity}
			jobRepository := &sourceInputJobRepositoryTestDouble{
				sourceJobRepositoryTestDouble: &sourceJobRepositoryTestDouble{},
				deferErr:                      test.deferErr,
			}
			worker := &SourceWorker{
				jobs: jobRepository, materializer: materializer, cacher: &sourceCacherTestDouble{},
				options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
			}
			var summary SourceSummary
			err := worker.process(context.Background(), sourceWorkerTestJob("source.materialize"), &summary)
			if (err != nil) != test.wantError || summary.InputCapacityDeferred != 0 ||
				summary.Retried != test.wantRetry || summary.Cancelled != test.wantCancel {
				t.Fatalf("capacity transition error=%v summary=%+v", err, summary)
			}
		})
	}
}

func TestSourceWorkerKeepsProcessingWhenInputReclamationHasPartialFailure(t *testing.T) {
	t.Parallel()

	materializer := &sourceMaterializerTestDouble{}
	cacher := &sourceInputCacherTestDouble{
		sourceCacherTestDouble: &sourceCacherTestDouble{},
		reclaimed:              2,
		reclaimErr:             errors.New("temporary cleanup failure"),
	}
	jobRepository := &sourceJobRepositoryTestDouble{
		claimedJobs: []jobs.Job{sourceWorkerTestJob("unsupported.after.reclaim")},
	}
	worker := &SourceWorker{
		jobs: jobRepository, materializer: materializer, cacher: cacher,
		options: SourceOptions{WorkerID: "source-test", JobTimeout: time.Second},
	}
	summary, err := worker.RunOnce(context.Background(), 1)
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if cacher.reclaimCalls != 1 || summary.InputsReclaimed != 2 || summary.InputCleanupFailed != 1 ||
		summary.Claimed != 1 || summary.Dead != 1 || jobRepository.failCalls != 1 {
		t.Fatalf("RunOnce() after reclamation error = %+v reclaim calls=%d job failures=%d",
			summary, cacher.reclaimCalls, jobRepository.failCalls)
	}
}

type sourceInputMaterializerTestDouble struct {
	*sourceMaterializerTestDouble
	original       gallerysource.SourceInputOriginal
	openRevisionID string
	openInputErr   error
}

func (double *sourceInputMaterializerTestDouble) OpenSourceInput(_ context.Context, _ jobs.Lease,
	revisionID string,
) (gallerysource.SourceInputOriginal, error) {
	double.openRevisionID = revisionID
	return double.original, double.openInputErr
}

type sourceInputCacherTestDouble struct {
	*sourceCacherTestDouble
	request        catalog.SourceInputRequest
	body           string
	reacquireErr   error
	reacquireCalls int
	reclaimCalls   int
	reclaimed      int
	reclaimErr     error
}

func (double *sourceInputCacherTestDouble) Reacquire(_ context.Context, _ jobs.Lease,
	request catalog.SourceInputRequest, body io.ReadCloser,
) error {
	double.reacquireCalls++
	double.request = request
	if body != nil {
		content, _ := io.ReadAll(body)
		double.body = string(content)
		_ = body.Close()
	}
	return double.reacquireErr
}

func (double *sourceInputCacherTestDouble) Reclaim(context.Context) (int, error) {
	double.reclaimCalls++
	return double.reclaimed, double.reclaimErr
}

type sourceInputJobRepositoryTestDouble struct {
	*sourceJobRepositoryTestDouble
	deferCalls    int
	deferReason   jobs.Failure
	deferDelay    time.Duration
	deferErr      error
	completeCalls int
}

func (double *sourceInputJobRepositoryTestDouble) Complete(ctx context.Context, lease jobs.Lease,
	completion jobs.Completion,
) (jobs.Job, error) {
	double.completeCalls++
	return double.sourceJobRepositoryTestDouble.Complete(ctx, lease, completion)
}

func (double *sourceInputJobRepositoryTestDouble) DeferFor(_ context.Context, lease jobs.Lease,
	reason jobs.Failure, delay time.Duration,
) (jobs.Job, error) {
	double.deferCalls++
	double.deferReason = reason
	double.deferDelay = delay
	return jobs.Job{ID: lease.JobID, State: jobs.StateQueued}, double.deferErr
}

var _ sourceMaterializer = (*sourceInputMaterializerTestDouble)(nil)
var _ sourceCacher = (*sourceInputCacherTestDouble)(nil)
var _ sourceJobRepository = (*sourceInputJobRepositoryTestDouble)(nil)
