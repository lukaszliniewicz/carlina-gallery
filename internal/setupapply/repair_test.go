package setupapply

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type repairTestLock struct{ closed *int }

func (lock repairTestLock) Close() error { *lock.closed++; return nil }

func TestRepairInstalledWithConfigSkipsMutationWhenHealthy(t *testing.T) {
	calls := []string{}
	closed := 0
	config := repairConfig{
		acquireLock: func(context.Context) (initialApplyLock, error) {
			calls = append(calls, "lock")
			return repairTestLock{closed: &closed}, nil
		},
		prepare: func(context.Context) (repairSource, error) {
			calls = append(calls, "prepare")
			return repairSource{runtimeExact: true, linkExact: true, lifecycleHealthy: true}, nil
		},
		readiness: func(context.Context, repairSource) error { calls = append(calls, "ready"); return nil },
		repairRuntime: func(context.Context, repairSource) (RepairStageStatus, error) {
			t.Fatal("runtime mutated")
			return "", nil
		},
		quiesce: func(context.Context, repairSource) error { t.Fatal("lifecycle mutated"); return nil },
		repairLink: func(context.Context, repairSource) (RepairStageStatus, error) {
			t.Fatal("link mutated")
			return "", nil
		},
		start: func(context.Context, repairSource) error { t.Fatal("lifecycle started"); return nil },
	}
	result, err := repairInstalledWithConfig(context.Background(), config)
	if err != nil || result != (RepairResult{Runtime: RepairStageUnchanged, Link: RepairStageUnchanged,
		Lifecycle: RepairStageUnchanged, Readiness: RepairStageCompleted}) {
		t.Fatalf("repair result/error = %#v/%v", result, err)
	}
	if got := strings.Join(calls, ","); got != "lock,prepare,ready" || closed != 1 {
		t.Fatalf("calls/closed = %q/%d", got, closed)
	}
}

func TestRepairInstalledWithConfigRepairsInFixedOrder(t *testing.T) {
	calls := []string{}
	closed := 0
	config := repairConfig{
		acquireLock: func(context.Context) (initialApplyLock, error) {
			calls = append(calls, "lock")
			return repairTestLock{closed: &closed}, nil
		},
		prepare: func(context.Context) (repairSource, error) {
			calls = append(calls, "prepare")
			return repairSource{}, nil
		},
		readiness: func(context.Context, repairSource) error { calls = append(calls, "ready"); return nil },
		repairRuntime: func(context.Context, repairSource) (RepairStageStatus, error) {
			calls = append(calls, "runtime")
			return RepairStageCompleted, nil
		},
		quiesce: func(context.Context, repairSource) error { calls = append(calls, "quiesce"); return nil },
		repairLink: func(context.Context, repairSource) (RepairStageStatus, error) {
			calls = append(calls, "link")
			return RepairStageCompleted, nil
		},
		start: func(context.Context, repairSource) error { calls = append(calls, "start"); return nil },
	}
	result, err := repairInstalledWithConfig(context.Background(), config)
	if err != nil || result != (RepairResult{Runtime: RepairStageCompleted, Link: RepairStageCompleted,
		Lifecycle: RepairStageCompleted, Readiness: RepairStageCompleted}) {
		t.Fatalf("repair result/error = %#v/%v", result, err)
	}
	if got := strings.Join(calls, ","); got != "lock,prepare,runtime,quiesce,link,start,ready" || closed != 1 {
		t.Fatalf("calls/closed = %q/%d", got, closed)
	}
}

func TestRepairInstalledWithConfigDoesNotRestartOnHealthyContractConflict(t *testing.T) {
	closed := 0
	mutations := 0
	config := repairConfig{
		acquireLock: func(context.Context) (initialApplyLock, error) { return repairTestLock{closed: &closed}, nil },
		prepare: func(context.Context) (repairSource, error) {
			return repairSource{runtimeExact: true, linkExact: true, lifecycleHealthy: true}, nil
		},
		readiness: func(context.Context, repairSource) error { return ErrConflict },
		repairRuntime: func(context.Context, repairSource) (RepairStageStatus, error) {
			mutations++
			return RepairStageCompleted, nil
		},
		quiesce: func(context.Context, repairSource) error { mutations++; return nil },
		repairLink: func(context.Context, repairSource) (RepairStageStatus, error) {
			mutations++
			return RepairStageCompleted, nil
		},
		start: func(context.Context, repairSource) error { mutations++; return nil },
	}
	result, err := repairInstalledWithConfig(context.Background(), config)
	if !errors.Is(err, ErrConflict) || result != (RepairResult{Runtime: RepairStageNotApplicable, Link: RepairStageNotApplicable,
		Lifecycle: RepairStageNotApplicable, Readiness: RepairStageNotApplicable}) || mutations != 0 || closed != 1 {
		t.Fatalf("contract conflict = %#v/%v mutations=%d closed=%d", result, err, mutations, closed)
	}
}

func TestRepairInstalledWithConfigStopsOnFailureAndClosesLock(t *testing.T) {
	closed := 0
	started := 0
	config := repairConfig{
		acquireLock:   func(context.Context) (initialApplyLock, error) { return repairTestLock{closed: &closed}, nil },
		prepare:       func(context.Context) (repairSource, error) { return repairSource{}, nil },
		readiness:     func(context.Context, repairSource) error { return nil },
		repairRuntime: func(context.Context, repairSource) (RepairStageStatus, error) { return RepairStageCompleted, nil },
		quiesce:       func(context.Context, repairSource) error { return nil },
		repairLink: func(context.Context, repairSource) (RepairStageStatus, error) {
			return RepairStageNotApplicable, errors.New("private link failure")
		},
		start: func(context.Context, repairSource) error { started++; return nil },
	}
	result, err := repairInstalledWithConfig(context.Background(), config)
	if !errors.Is(err, ErrUnavailable) || result.Runtime != RepairStageCompleted || result.Link != RepairStageNotApplicable || started != 0 || closed != 1 {
		t.Fatalf("repair failure = %#v/%v started=%d closed=%d", result, err, started, closed)
	}
}
