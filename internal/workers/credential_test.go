package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

func TestNewCredentialValidatesOptions(t *testing.T) {
	t.Parallel()

	processor := &credentialProcessorTestDouble{}
	jobRepository := &credentialJobRepositoryTestDouble{}
	valid := CredentialOptions{WorkerID: "credential-test", BatchSize: 1}
	worker, err := NewCredential(processor, jobRepository, valid)
	if err != nil {
		t.Fatal(err)
	}
	if worker.options.JobTimeout != defaultCredentialJobTimeout {
		t.Fatalf("default job timeout = %s, want %s", worker.options.JobTimeout, defaultCredentialJobTimeout)
	}

	for name, test := range map[string]struct {
		processor credentialRewrapProcessor
		jobs      credentialJobRepository
		options   CredentialOptions
	}{
		"missing_processor": {nil, jobRepository, valid},
		"missing_jobs":      {processor, nil, valid},
		"empty_worker_id":   {processor, jobRepository, CredentialOptions{BatchSize: 1}},
		"long_worker_id":    {processor, jobRepository, CredentialOptions{WorkerID: strings.Repeat("x", 201), BatchSize: 1}},
		"short_timeout":     {processor, jobRepository, CredentialOptions{WorkerID: "worker", JobTimeout: time.Millisecond, BatchSize: 1}},
		"long_timeout":      {processor, jobRepository, CredentialOptions{WorkerID: "worker", JobTimeout: 24 * time.Hour, BatchSize: 1}},
		"zero_batch_size":   {processor, jobRepository, CredentialOptions{WorkerID: "worker"}},
		"large_batch_size":  {processor, jobRepository, CredentialOptions{WorkerID: "worker", BatchSize: 501}},
	} {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewCredential(test.processor, test.jobs, test.options); err == nil {
				t.Fatal("NewCredential() error = nil")
			}
		})
	}
}

func TestCredentialWorkerRunOnceRejectsInvalidMaximum(t *testing.T) {
	t.Parallel()

	worker := credentialTestWorker(&credentialProcessorTestDouble{}, &credentialJobRepositoryTestDouble{})
	for _, maximum := range []int{0, 10_001} {
		if _, err := worker.RunOnce(context.Background(), maximum); err == nil {
			t.Errorf("RunOnce(%d) error = nil", maximum)
		}
	}
}

func TestCredentialWorkerHasNoJobs(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{}
	worker := credentialTestWorker(&credentialProcessorTestDouble{}, repository)
	summary, err := worker.RunOnce(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if summary != (CredentialSummary{}) || repository.claimCalls != 1 {
		t.Fatalf("summary = %+v, claim calls = %d", summary, repository.claimCalls)
	}
}

func TestCredentialWorkerCompletesMultiBatchRewrap(t *testing.T) {
	t.Parallel()

	job := credentialTestJob(credentialRewrapKind)
	processor := &credentialProcessorTestDouble{results: []credentialkeys.RewrapBatchResult{
		{Processed: 2, Remaining: 1},
		{Processed: 1, Remaining: 0},
		{Completed: true},
	}}
	repository := &credentialJobRepositoryTestDouble{claimedJobs: []jobs.Job{job}}
	worker := credentialTestWorker(processor, repository)
	summary, err := worker.RunOnce(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	want := CredentialSummary{Claimed: 1, Succeeded: 1, Batches: 3, Envelopes: 3}
	if summary != want {
		t.Fatalf("summary = %+v, want %+v", summary, want)
	}
	if processor.calls != 3 || len(processor.claimedJobs) != 3 ||
		processor.claimedJobs[0].ID != job.ID || processor.claimedJobs[1].LeaseToken != job.LeaseToken ||
		processor.claimedJobs[2].ID != job.ID || len(processor.batchSizes) != 3 ||
		processor.batchSizes[0] != 2 || processor.batchSizes[1] != 2 || processor.batchSizes[2] != 2 {
		t.Fatalf("processor calls = %d, jobs = %+v", processor.calls, processor.claimedJobs)
	}
	if repository.failCalls != 0 || repository.acknowledgements != 0 {
		t.Fatalf("failure calls = %d, acknowledgements = %d", repository.failCalls, repository.acknowledgements)
	}
}

func TestCredentialWorkerFailsUnsupportedJob(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{
		claimedJobs: []jobs.Job{credentialTestJob("credential.unknown")}, failState: jobs.StateDead,
	}
	worker := credentialTestWorker(&credentialProcessorTestDouble{}, repository)
	summary, err := worker.RunOnce(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Claimed != 1 || summary.Dead != 1 || len(repository.failures) != 1 ||
		repository.failures[0] != (jobs.Failure{Code: "credential.unsupported_job", Message: "unsupported credential job kind", Retryable: false}) {
		t.Fatalf("summary = %+v, failures = %+v", summary, repository.failures)
	}
}

func TestCredentialWorkerClassifiesRewrapFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want jobs.Failure
	}{
		{"invalid_job", credentialkeys.ErrRewrapJobInvalid, jobs.Failure{Code: "credential.invalid_job", Message: "credential rewrap job is invalid"}},
		{"invalid_envelope", credentialkeys.ErrRewrapEnvelopeInvalid, jobs.Failure{Code: "credential.envelope_invalid", Message: "credential rewrap envelope is invalid"}},
		{"tampered_authority", credentialkeys.ErrAttestationInvalid, jobs.Failure{Code: "credential.authority_invalid", Message: "credential rewrap authority data is invalid"}},
		{"generation_changed", credentialkeys.ErrGenerationConflict, jobs.Failure{Code: "credential.generation_changed", Message: "credential rewrap was superseded by a generation change"}},
		{"configuration_changed", credentialkeys.ErrConfigurationMismatch, jobs.Failure{Code: "credential.configuration_changed", Message: "credential rewrap was superseded by a configuration change"}},
		{"source_key_unavailable", credentialkeys.ErrSourceKeyUnavailable, jobs.Failure{Code: "credential.source_key_unavailable", Message: "credential rewrap source key is unavailable", Retryable: true}},
		{"referenced_key_unavailable", credentialkeys.ErrReferencedKeyUnavailable, jobs.Failure{Code: "credential.referenced_key_unavailable", Message: "credential rewrap key material is unavailable", Retryable: true}},
		{"service_unavailable", credentialkeys.ErrUnavailable, jobs.Failure{Code: "credential.unavailable", Message: "credential rewrap service is unavailable", Retryable: true}},
		{"cas_conflict", credentialkeys.ErrRewrapConflict, jobs.Failure{Code: "credential.rewrap_conflict", Message: "credential rewrap conflicted with concurrent work", Retryable: true}},
		{"unknown", errors.New("key-id=unredacted"), jobs.Failure{Code: "credential.rewrap_failed", Message: "credential rewrap could not be completed", Retryable: true}},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repository := &credentialJobRepositoryTestDouble{failState: jobs.StateQueued}
			worker := credentialTestWorker(&credentialProcessorTestDouble{err: test.err}, repository)
			summary := CredentialSummary{Claimed: 1}
			if err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary); err != nil {
				t.Fatal(err)
			}
			if len(repository.failures) != 1 || repository.failures[0] != test.want || summary.Retried != 1 {
				t.Fatalf("failure = %+v, summary = %+v, want %+v", repository.failures, summary, test.want)
			}
		})
	}
}

func TestCredentialWorkerRecordsFailureStates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		state jobs.State
		check func(*testing.T, CredentialSummary)
	}{
		{"queued", jobs.StateQueued, func(t *testing.T, summary CredentialSummary) {
			if summary.Retried != 1 {
				t.Fatalf("summary = %+v", summary)
			}
		}},
		{"dead", jobs.StateDead, func(t *testing.T, summary CredentialSummary) {
			if summary.Dead != 1 {
				t.Fatalf("summary = %+v", summary)
			}
		}},
		{"cancelled", jobs.StateCancelled, func(t *testing.T, summary CredentialSummary) {
			if summary.Cancelled != 1 {
				t.Fatalf("summary = %+v", summary)
			}
		}},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repository := &credentialJobRepositoryTestDouble{failState: test.state}
			worker := credentialTestWorker(&credentialProcessorTestDouble{err: credentialkeys.ErrUnavailable}, repository)
			summary := CredentialSummary{Claimed: 1}
			if err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary); err != nil {
				t.Fatal(err)
			}
			test.check(t, summary)
		})
	}
}

func TestCredentialWorkerAcknowledgesCancellation(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{ackState: jobs.StateCancelled}
	worker := credentialTestWorker(&credentialProcessorTestDouble{err: jobs.ErrCancellationRequested}, repository)
	summary := CredentialSummary{Claimed: 1}
	if err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Cancelled != 1 || repository.acknowledgements != 1 || repository.failCalls != 0 {
		t.Fatalf("summary = %+v, acknowledgements = %d, failures = %d", summary, repository.acknowledgements, repository.failCalls)
	}
	if len(repository.acknowledgementContexts) != 1 || repository.acknowledgementContexts[0] != nil ||
		!repository.acknowledgementDeadlines[0] {
		t.Fatalf("cancellation acknowledgement did not use a live bounded cleanup context")
	}
}

func TestCredentialWorkerAcknowledgesCancellationReturnedByFailureTransition(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{failErr: jobs.ErrCancellationRequested, ackState: jobs.StateCancelled}
	worker := credentialTestWorker(&credentialProcessorTestDouble{err: credentialkeys.ErrRewrapJobInvalid}, repository)
	summary := CredentialSummary{Claimed: 1}
	if err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Cancelled != 1 || repository.failCalls != 1 || repository.acknowledgements != 1 {
		t.Fatalf("summary = %+v, failures = %d, acknowledgements = %d", summary, repository.failCalls, repository.acknowledgements)
	}
	if len(repository.acknowledgementContexts) != 1 || repository.acknowledgementContexts[0] != nil ||
		!repository.acknowledgementDeadlines[0] {
		t.Fatalf("failure cancellation acknowledgement did not use a live bounded cleanup context")
	}
}

func TestCredentialWorkerRecordsInterruption(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		options CredentialOptions
		context func() (context.Context, context.CancelFunc)
	}{
		{
			name:    "job_timeout",
			options: CredentialOptions{WorkerID: "credential-test", JobTimeout: time.Second, BatchSize: 1},
			context: func() (context.Context, context.CancelFunc) { return context.Background(), func() {} },
		},
		{
			name:    "parent_cancellation",
			options: CredentialOptions{WorkerID: "credential-test", JobTimeout: time.Second, BatchSize: 1},
			context: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			repository := &credentialJobRepositoryTestDouble{failState: jobs.StateQueued}
			processor := &credentialProcessorTestDouble{call: func(ctx context.Context, _ jobs.Job, _ int) (credentialkeys.RewrapBatchResult, error) {
				<-ctx.Done()
				return credentialkeys.RewrapBatchResult{}, ctx.Err()
			}}
			worker, err := NewCredential(processor, repository, test.options)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := test.context()
			defer cancel()
			summary := CredentialSummary{Claimed: 1}
			if err := worker.process(ctx, credentialTestJob(credentialRewrapKind), &summary); err != nil {
				t.Fatal(err)
			}
			if summary.Retried != 1 || len(repository.failures) != 1 || repository.failures[0].Code != "credential.worker_stopped" ||
				!repository.failures[0].Retryable {
				t.Fatalf("summary = %+v, failures = %+v", summary, repository.failures)
			}
			if len(repository.failureContexts) != 1 || repository.failureContexts[0] != nil ||
				!repository.failureDeadlines[0] {
				t.Fatalf("interruption failure did not use a live bounded cleanup context")
			}
		})
	}
}

func TestCredentialWorkerStopsNonProgressingOrInconsistentRewrap(t *testing.T) {
	t.Parallel()

	results := []credentialkeys.RewrapBatchResult{
		{Processed: 0, Remaining: 1},
		{Processed: 1, Remaining: -1},
		{Processed: 1, Remaining: 1, Completed: true},
	}
	for _, result := range results {
		result := result
		t.Run(fmt.Sprintf("processed_%d_remaining_%d_completed_%t", result.Processed, result.Remaining, result.Completed), func(t *testing.T) {
			t.Parallel()
			repository := &credentialJobRepositoryTestDouble{failState: jobs.StateQueued}
			worker := credentialTestWorker(&credentialProcessorTestDouble{results: []credentialkeys.RewrapBatchResult{result}}, repository)
			summary := CredentialSummary{Claimed: 1}
			if err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary); err != nil {
				t.Fatal(err)
			}
			if summary.Retried != 1 || summary.Batches != 0 || summary.Envelopes != 0 || len(repository.failures) != 1 ||
				repository.failures[0].Code != "credential.rewrap_nonprogress" || !repository.failures[0].Retryable {
				t.Fatalf("summary = %+v, failures = %+v", summary, repository.failures)
			}
		})
	}
}

func TestCredentialWorkerStopsWhenRemainingDoesNotDecrease(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{failState: jobs.StateQueued}
	worker := credentialTestWorker(&credentialProcessorTestDouble{results: []credentialkeys.RewrapBatchResult{
		{Processed: 1, Remaining: 2},
		{Processed: 1, Remaining: 2},
	}}, repository)
	summary := CredentialSummary{Claimed: 1}
	if err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Retried != 1 || summary.Batches != 1 || summary.Envelopes != 1 || len(repository.failures) != 1 ||
		repository.failures[0].Code != "credential.rewrap_nonprogress" {
		t.Fatalf("summary = %+v, failures = %+v", summary, repository.failures)
	}
}

func TestCredentialWorkerDoesNotTransitionAfterLeaseLoss(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{}
	worker := credentialTestWorker(&credentialProcessorTestDouble{err: jobs.ErrLeaseLost}, repository)
	summary := CredentialSummary{Claimed: 1}
	err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary)
	if !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("process() error = %v, want ErrLeaseLost", err)
	}
	if repository.failCalls != 0 || repository.acknowledgements != 0 {
		t.Fatalf("failure calls = %d, acknowledgements = %d", repository.failCalls, repository.acknowledgements)
	}
}

func TestCredentialWorkerDoesNotAcknowledgeAfterFailureTransitionLosesLease(t *testing.T) {
	t.Parallel()

	repository := &credentialJobRepositoryTestDouble{failErr: jobs.ErrLeaseLost}
	worker := credentialTestWorker(&credentialProcessorTestDouble{err: credentialkeys.ErrUnavailable}, repository)
	summary := CredentialSummary{Claimed: 1}
	err := worker.process(context.Background(), credentialTestJob(credentialRewrapKind), &summary)
	if !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("process() error = %v, want ErrLeaseLost", err)
	}
	if repository.failCalls != 1 || repository.acknowledgements != 0 {
		t.Fatalf("failure calls = %d, acknowledgements = %d", repository.failCalls, repository.acknowledgements)
	}
}

func TestCredentialWorkerRedactsFailuresAndSummary(t *testing.T) {
	t.Parallel()

	const secret = "provider-row-key-id-should-not-escape"
	repository := &credentialJobRepositoryTestDouble{failState: jobs.StateQueued}
	worker := credentialTestWorker(&credentialProcessorTestDouble{err: fmt.Errorf("unexpected %s", secret)}, repository)
	summary := CredentialSummary{Claimed: 1}
	job := credentialTestJob(credentialRewrapKind)
	job.ID = secret
	job.Payload = json.RawMessage(`{"key_id":"provider-row-key-id-should-not-escape"}`)
	if err := worker.process(context.Background(), job, &summary); err != nil {
		t.Fatal(err)
	}
	encodedSummary, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	encodedFailures, err := json.Marshal(repository.failures)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedSummary), secret) || strings.Contains(string(encodedFailures), secret) {
		t.Fatalf("redacted output exposed secret: summary=%s failures=%s", encodedSummary, encodedFailures)
	}
}

func credentialTestWorker(processor credentialRewrapProcessor, repository credentialJobRepository) *CredentialWorker {
	worker, err := NewCredential(processor, repository, CredentialOptions{
		WorkerID: "credential-test", JobTimeout: time.Second, BatchSize: 2,
	})
	if err != nil {
		panic(err)
	}
	return worker
}

func credentialTestJob(kind string) jobs.Job {
	return jobs.Job{
		ID: "00000000-0000-4000-8000-000000000001", Queue: credentialQueue, Kind: kind,
		Payload: json.RawMessage(`{"source_key_id":"not-for-worker"}`), State: jobs.StateRunning,
		LeaseOwner: "credential-test", LeaseToken: "00000000-0000-4000-8000-000000000002",
	}
}

type credentialProcessorTestDouble struct {
	results     []credentialkeys.RewrapBatchResult
	err         error
	call        func(context.Context, jobs.Job, int) (credentialkeys.RewrapBatchResult, error)
	calls       int
	claimedJobs []jobs.Job
	batchSizes  []int
}

func (double *credentialProcessorTestDouble) ProcessRewrap(ctx context.Context, job jobs.Job,
	batchSize int,
) (credentialkeys.RewrapBatchResult, error) {
	double.calls++
	double.claimedJobs = append(double.claimedJobs, job)
	double.batchSizes = append(double.batchSizes, batchSize)
	if double.call != nil {
		return double.call(ctx, job, batchSize)
	}
	if double.err != nil {
		return credentialkeys.RewrapBatchResult{}, double.err
	}
	if len(double.results) == 0 {
		return credentialkeys.RewrapBatchResult{}, errors.New("unexpected credential rewrap call")
	}
	result := double.results[0]
	double.results = double.results[1:]
	return result, nil
}

type credentialJobRepositoryTestDouble struct {
	claimedJobs              []jobs.Job
	claimErr                 error
	failState                jobs.State
	failErr                  error
	ackState                 jobs.State
	ackErr                   error
	claimCalls               int
	failCalls                int
	acknowledgements         int
	failures                 []jobs.Failure
	failureContexts          []error
	failureDeadlines         []bool
	acknowledgementContexts  []error
	acknowledgementDeadlines []bool
}

func (double *credentialJobRepositoryTestDouble) Claim(_ context.Context, queue, workerID string) (jobs.Job, bool, error) {
	double.claimCalls++
	if queue != credentialQueue || workerID != "credential-test" {
		return jobs.Job{}, false, errors.New("unexpected credential claim")
	}
	if double.claimErr != nil {
		return jobs.Job{}, false, double.claimErr
	}
	if len(double.claimedJobs) == 0 {
		return jobs.Job{}, false, nil
	}
	job := double.claimedJobs[0]
	double.claimedJobs = double.claimedJobs[1:]
	return job, true, nil
}

func (double *credentialJobRepositoryTestDouble) Fail(ctx context.Context, _ jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	double.failCalls++
	double.failures = append(double.failures, failure)
	double.failureContexts = append(double.failureContexts, ctx.Err())
	_, hasDeadline := ctx.Deadline()
	double.failureDeadlines = append(double.failureDeadlines, hasDeadline)
	if double.failErr != nil {
		return jobs.Job{}, double.failErr
	}
	state := double.failState
	if state == "" {
		state = jobs.StateQueued
	}
	return jobs.Job{State: state}, nil
}

func (double *credentialJobRepositoryTestDouble) AcknowledgeCancellation(ctx context.Context, _ jobs.Lease) (jobs.Job, error) {
	double.acknowledgements++
	double.acknowledgementContexts = append(double.acknowledgementContexts, ctx.Err())
	_, hasDeadline := ctx.Deadline()
	double.acknowledgementDeadlines = append(double.acknowledgementDeadlines, hasDeadline)
	if double.ackErr != nil {
		return jobs.Job{}, double.ackErr
	}
	state := double.ackState
	if state == "" {
		state = jobs.StateCancelled
	}
	return jobs.Job{State: state}, nil
}
