package setupapply

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestApplyUpdateCoordinatesOneLockAndClosedStages(t *testing.T) {
	var events []string
	config := updateTestConfig(t, &events, updateNeedsPublish)
	result, err := applyUpdateWithConfig(context.Background(), "/private/release", config)
	if err != nil {
		t.Fatal(err)
	}
	wantEvents := []string{"source", "lock", "operation", "publish", "media", "activation", "source-close"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events = %#v, want %#v", events, wantEvents)
	}
	if result != (UpdateResult{Release: UpdateStageCompleted, Media: UpdateStageUnchanged, Activation: UpdateStageCompleted}) {
		t.Fatalf("result = %#v", result)
	}
}

func TestApplyUpdateResumesActivationAndTreatsAcceptedTargetAsUnchanged(t *testing.T) {
	for _, test := range []struct {
		name       string
		progress   updateProgress
		wantResult UpdateResult
		wantEvents []string
	}{
		{
			name:       "switched or ready candidate",
			progress:   updateNeedsActivation,
			wantResult: UpdateResult{Release: UpdateStageUnchanged, Media: UpdateStageNotApplicable, Activation: UpdateStageCompleted},
			wantEvents: []string{"source", "lock", "operation", "activation", "source-close"},
		},
		{
			name:       "already accepted",
			progress:   updateAccepted,
			wantResult: UpdateResult{Release: UpdateStageUnchanged, Media: UpdateStageNotApplicable, Activation: UpdateStageNotApplicable},
			wantEvents: []string{"source", "lock", "operation", "source-close"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var events []string
			result, err := applyUpdateWithConfig(context.Background(), "/private/release", updateTestConfig(t, &events, test.progress))
			if err != nil {
				t.Fatal(err)
			}
			if result != test.wantResult || !reflect.DeepEqual(events, test.wantEvents) {
				t.Fatalf("result/events = %#v/%#v, want %#v/%#v", result, events, test.wantResult, test.wantEvents)
			}
		})
	}
}

func TestApplyUpdateRejectsInputAndPrelockFailureWithoutMutation(t *testing.T) {
	for _, test := range []struct {
		name   string
		ctx    context.Context
		source string
		fail   error
		want   error
	}{
		{name: "relative", ctx: context.Background(), source: "release", want: ErrInvalidInput},
		{name: "root", ctx: context.Background(), source: "/", want: ErrInvalidInput},
		{name: "cancelled", ctx: cancelledUpdateContext(), source: "/private/release", want: ErrUnavailable},
		{name: "source conflict", ctx: context.Background(), source: "/private/release", fail: ErrConflict, want: ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			var events []string
			config := updateTestConfig(t, &events, updateNeedsPublish)
			if test.fail != nil {
				config.prepareSource = func(context.Context, string) (updateSource, error) {
					events = append(events, "source")
					return updateSource{}, test.fail
				}
			}
			result, err := applyUpdateWithConfig(test.ctx, test.source, config)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %v, want %v", err, test.want)
			}
			if result != newUpdateResult() {
				t.Fatalf("result = %#v", result)
			}
			for _, event := range events {
				if event == "lock" || event == "publish" || event == "media" || event == "activation" {
					t.Fatalf("prelock failure mutated: %#v", events)
				}
			}
		})
	}
}

func TestApplyUpdateStopsAfterStageFailure(t *testing.T) {
	var events []string
	config := updateTestConfig(t, &events, updateNeedsPublish)
	config.convergeMedia = func(context.Context, updateSource, string) (UpdateStageStatus, error) {
		events = append(events, "media")
		return UpdateStageNotApplicable, ErrConflict
	}
	result, err := applyUpdateWithConfig(context.Background(), "/private/release", config)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("error = %v", err)
	}
	if result.Release != UpdateStageCompleted || result.Media != UpdateStageNotApplicable || result.Activation != UpdateStageNotApplicable {
		t.Fatalf("result = %#v", result)
	}
	if !reflect.DeepEqual(events, []string{"source", "lock", "operation", "publish", "media", "source-close"}) {
		t.Fatalf("events = %#v", events)
	}
}

func updateTestConfig(t *testing.T, events *[]string, progress updateProgress) updateConfig {
	t.Helper()
	appendEvent := func(value string) { *events = append(*events, value) }
	stage := func(name string, status UpdateStageStatus) func(context.Context, updateSource, string) (UpdateStageStatus, error) {
		return func(_ context.Context, _ updateSource, operationID string) (UpdateStageStatus, error) {
			if operationID != initialApplyTestOperation {
				t.Fatalf("operation ID = %q", operationID)
			}
			appendEvent(name)
			return status, nil
		}
	}
	return updateConfig{
		prepareSource: func(context.Context, string) (updateSource, error) {
			appendEvent("source")
			return updateSource{plan: initialApplyTestPlan(t), close: func() { appendEvent("source-close") }}, nil
		},
		acquireLock: func(context.Context) (initialApplyLock, error) {
			appendEvent("lock")
			return &initialApplyTestLock{}, nil
		},
		selectOperation: func(context.Context, updateSource) (string, updateProgress, error) {
			appendEvent("operation")
			return initialApplyTestOperation, progress, nil
		},
		publishRelease: stage("publish", UpdateStageCompleted),
		convergeMedia:  stage("media", UpdateStageUnchanged),
		activate:       stage("activation", UpdateStageCompleted),
	}
}

func cancelledUpdateContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
