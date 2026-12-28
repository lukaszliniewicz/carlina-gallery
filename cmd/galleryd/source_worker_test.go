package main

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	gallerysource "github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

type sourceWorkerBatchRunnerFunc func(context.Context, int) (workers.SourceSummary, error)

func (runner sourceWorkerBatchRunnerFunc) RunOnce(ctx context.Context, maximumJobs int) (workers.SourceSummary, error) {
	return runner(ctx, maximumJobs)
}

type defaultImportLimits struct{}

func (defaultImportLimits) Limits(context.Context) (importsettings.Limits, error) {
	return importsettings.Default(), nil
}

type sourceWorkerTestScheduler struct{ calls int }

func (scheduler *sourceWorkerTestScheduler) ScheduleReconciliations(
	context.Context, time.Duration, int,
) (gallerysource.ReconcileScheduleResult, error) {
	scheduler.calls++
	return gallerysource.ReconcileScheduleResult{}, nil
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
	scheduler := &sourceWorkerTestScheduler{}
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
	err := runSourceWorkerBatches(observed, runner, scheduler, 2, true,
		time.Hour, time.Hour, defaultImportLimits{}, 10, false, &stdout)
	if err != nil {
		t.Fatalf("runSourceWorkerBatches() error = %v", err)
	}
	if calls != 2 || scheduler.calls != 1 {
		t.Fatalf("RunOnce calls=%d scheduler calls=%d, want 2 and 1", calls, scheduler.calls)
	}
	select {
	case <-observed.waitEntered:
		t.Fatal("successful full batch entered the poll before continuing")
	default:
	}
}

type changedImportLimits struct{ minutes int }

func (limits *changedImportLimits) Limits(context.Context) (importsettings.Limits, error) {
	limits.minutes++
	return importsettings.Limits{RescanMinutes: limits.minutes}, nil
}

type intervalScheduler struct {
	intervals []time.Duration
	stop      context.CancelFunc
}

func (scheduler *intervalScheduler) ScheduleReconciliations(_ context.Context, interval time.Duration, _ int,
) (gallerysource.ReconcileScheduleResult, error) {
	scheduler.intervals = append(scheduler.intervals, interval)
	if len(scheduler.intervals) == 2 {
		scheduler.stop()
	}
	return gallerysource.ReconcileScheduleResult{}, nil
}

func TestRunSourceWorkerBatchesReadsTheIntervalAtEveryTick(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	scheduler := &intervalScheduler{stop: cancel}
	runner := sourceWorkerBatchRunnerFunc(func(context.Context, int) (workers.SourceSummary, error) {
		return workers.SourceSummary{}, nil
	})
	if err := runSourceWorkerBatches(ctx, runner, scheduler, 1, true,
		time.Millisecond, time.Millisecond, &changedImportLimits{}, 10, false, io.Discard); err != nil {
		t.Fatalf("runSourceWorkerBatches() error = %v", err)
	}
	if !slices.Equal(scheduler.intervals, []time.Duration{time.Minute, 2 * time.Minute}) {
		t.Fatalf("scheduled with %v, want the interval of each tick", scheduler.intervals)
	}
}
