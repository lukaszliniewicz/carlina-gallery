package main

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

type sourceWorkerBatchRunnerFunc func(context.Context, int) (workers.SourceSummary, error)

func (runner sourceWorkerBatchRunnerFunc) RunOnce(ctx context.Context, maximumJobs int) (workers.SourceSummary, error) {
	return runner(ctx, maximumJobs)
}

type sourceWorkerPollObservedContext struct {
	context.Context
	waitEntered chan struct{}
	once        sync.Once
}

func (ctx *sourceWorkerPollObservedContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waitEntered) })
	return ctx.Context.Done()
}

func TestRunSourceWorkerBatchesContinuesSuccessfulFullBatchImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := &sourceWorkerPollObservedContext{Context: ctx, waitEntered: make(chan struct{})}
	calls := 0
	runner := sourceWorkerBatchRunnerFunc(func(_ context.Context, maximumJobs int) (workers.SourceSummary, error) {
		calls++
		if maximumJobs != 2 {
			t.Fatalf("RunOnce maximumJobs = %d, want 2", maximumJobs)
		}
		if calls == 1 {
			return workers.SourceSummary{Claimed: 2, Succeeded: 2}, nil
		}
		cancel()
		return workers.SourceSummary{}, context.Canceled
	})
	var stdout bytes.Buffer
	err := runSourceWorkerBatches(observed, runner, 2, true, time.Hour, false, &stdout)
	if err != nil {
		t.Fatalf("runSourceWorkerBatches() error = %v", err)
	}
	if calls != 2 {
		t.Fatalf("RunOnce calls=%d, want 2", calls)
	}
	select {
	case <-observed.waitEntered:
		t.Fatal("successful full batch entered the poll before continuing")
	default:
	}
}
