package setupapply

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const initialApplyTestOperation = "11111111-1111-4111-8111-111111111111"

type initialApplyTestPreflight func(context.Context, InitialPlan) error

func (preflight initialApplyTestPreflight) PreflightInitialHost(ctx context.Context, plan InitialPlan) error {
	return preflight(ctx, plan)
}

type initialApplyTestLock struct{ closes int }

func (lock *initialApplyTestLock) Close() error {
	lock.closes++
	return nil
}

func TestInitialApplyCoordinatesOneLockInExactOrder(t *testing.T) {
	var events []string
	locks := 0
	config := initialApplyTestConfig(&events)
	config.acquireLock = func(context.Context) (initialApplyLock, error) {
		locks++
		events = append(events, "lock")
		return &initialApplyTestLock{}, nil
	}
	result, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config)
	if err != nil {
		t.Fatal(err)
	}
	if locks != 1 {
		t.Fatalf("lock acquisitions = %d, want 1", locks)
	}
	wantEvents := []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "publish", "media", "activation", "proof", "source-close"}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("stage order = %#v, want %#v", events, wantEvents)
	}
	if result != (InitialApplyResult{LocalAI: InitialApplyStageNotApplicable, Authority: InitialApplyStageCompleted, Identity: InitialApplyStageCompleted, KeyMaterial: InitialApplyStageCompleted,
		PostgreSQL: InitialApplyStageCompleted, Runtime: InitialApplyStageCompleted, Release: InitialApplyStageCompleted,
		Media: InitialApplyStageCompleted, Activation: InitialApplyStageCompleted, Bootstrap: InitialApplyStageCompleted}) {
		t.Fatalf("result = %#v", result)
	}
}

func TestInitialApplyPreflightAndSourceFailuresDoNotAcquireLockOrMutate(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*initialApplyConfig)
	}{
		{name: "source", mutate: func(config *initialApplyConfig) {
			config.prepareSource = func(context.Context, InitialPlan, string) (initialApplySource, error) {
				return initialApplySource{}, ErrConflict
			}
		}},
		{name: "host preflight", mutate: func(config *initialApplyConfig) {
			config.preflight = initialApplyTestPreflight(func(context.Context, InitialPlan) error { return ErrConflict })
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var events []string
			locks, mutations := 0, 0
			config := initialApplyTestConfig(&events)
			config.acquireLock = func(context.Context) (initialApplyLock, error) {
				locks++
				return &initialApplyTestLock{}, nil
			}
			config.persistAuthority = func(context.Context, InitialPlan, initialApplySource) error { mutations++; return nil }
			test.mutate(&config)
			result, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config)
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("error = %v, want ErrConflict", err)
			}
			assertClosedInitialApplyResult(t, result)
			if locks != 0 || mutations != 0 {
				t.Fatalf("locks/mutations = %d/%d, want 0/0", locks, mutations)
			}
		})
	}
}

func TestInitialApplyRejectsRelativeSourceBeforePreflight(t *testing.T) {
	var events []string
	config := initialApplyTestConfig(&events)
	result, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "relative-release", config)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("relative source error = %v, want ErrInvalidInput", err)
	}
	assertClosedInitialApplyResult(t, result)
	if len(events) != 0 {
		t.Fatalf("relative source ran preflight or mutation: %#v", events)
	}
}

func TestInitialApplyStopsAtCancelledStageAndRemainsResumable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var events []string
	config := initialApplyTestConfig(&events)
	config.convergeIdentity = func(context.Context, InitialPlan) error {
		events = append(events, "identity-cancel")
		cancel()
		return nil
	}
	result, err := initialApplyWithConfig(ctx, initialApplyTestPlan(t), "/private/release", config)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("cancelled coordinator error = %v", err)
	}
	if result.Authority != InitialApplyStageCompleted || result.Identity != InitialApplyStageCompleted || result.KeyMaterial != InitialApplyStageNotApplicable {
		t.Fatalf("cancelled result = %#v", result)
	}
	assertClosedInitialApplyResult(t, result)
	if strings.Contains(strings.Join(events, ","), "key") || strings.Contains(strings.Join(events, ","), "publish") {
		t.Fatalf("cancelled coordinator continued: %#v", events)
	}
}

func TestInitialApplyReusesRecordedOperationAndSkipsAcceptedReleaseStages(t *testing.T) {
	var events []string
	recorded := ""
	var seenOperations []string
	config := initialApplyTestConfig(&events)
	config.selectOperation = func(_ context.Context, _ InitialPlan, _ initialApplySource) (string, initialApplyReleaseProgress, error) {
		events = append(events, "operation")
		if recorded == "" {
			recorded = initialApplyTestOperation
		}
		return recorded, initialApplyReleaseNeedsPublish, nil
	}
	config.publishRelease = func(_ context.Context, _ InitialPlan, operationID string, _ initialApplySource) error {
		seenOperations = append(seenOperations, operationID)
		events = append(events, "publish")
		return nil
	}
	for run := 0; run < 2; run++ {
		if _, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config); err != nil {
			t.Fatalf("resumed run %d: %v", run, err)
		}
	}
	if !reflect.DeepEqual(seenOperations, []string{initialApplyTestOperation, initialApplyTestOperation}) {
		t.Fatalf("operation reuse = %#v", seenOperations)
	}

	events = nil
	config.selectOperation = func(context.Context, InitialPlan, initialApplySource) (string, initialApplyReleaseProgress, error) {
		events = append(events, "operation")
		return recorded, initialApplyReleaseAccepted, nil
	}
	config.provisionProof = func(context.Context, InitialPlan, string) (BootstrapProofResult, error) {
		events = append(events, "proof")
		return BootstrapProofResult{Status: BootstrapProofStatusUnchanged}, nil
	}
	result, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config)
	if err != nil {
		t.Fatal(err)
	}
	if result.Release != InitialApplyStageUnchanged || result.Media != InitialApplyStageNotApplicable || result.Activation != InitialApplyStageNotApplicable || result.Bootstrap != InitialApplyStageUnchanged {
		t.Fatalf("accepted rerun result = %#v", result)
	}
	if strings.Contains(strings.Join(events, ","), "publish") || strings.Contains(strings.Join(events, ","), "media") || strings.Contains(strings.Join(events, ","), "activation") {
		t.Fatalf("accepted rerun replayed release stages: %#v", events)
	}

	events = nil
	config.selectOperation = func(context.Context, InitialPlan, initialApplySource) (string, initialApplyReleaseProgress, error) {
		events = append(events, "operation")
		return recorded, initialApplyReleaseNeedsActivation, nil
	}
	result, err = initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config)
	if err != nil {
		t.Fatal(err)
	}
	if result.Release != InitialApplyStageUnchanged || result.Media != InitialApplyStageNotApplicable || result.Activation != InitialApplyStageCompleted {
		t.Fatalf("activation rerun result = %#v", result)
	}
	if strings.Contains(strings.Join(events, ","), "publish") || strings.Contains(strings.Join(events, ","), "media") || !strings.Contains(strings.Join(events, ","), "activation") {
		t.Fatalf("activation rerun stages = %#v", events)
	}
}

func TestInitialApplyRejectsMismatchedSourceAndKeepsBootstrapPendingClosed(t *testing.T) {
	var events []string
	config := initialApplyTestConfig(&events)
	config.selectOperation = func(context.Context, InitialPlan, initialApplySource) (string, initialApplyReleaseProgress, error) {
		return "", 0, ErrConflict
	}
	if _, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched source error = %v", err)
	}

	events = nil
	config = initialApplyTestConfig(&events)
	config.provisionProof = func(context.Context, InitialPlan, string) (BootstrapProofResult, error) {
		return BootstrapProofResult{Status: BootstrapProofStatusPendingRecovery}, ErrBootstrapPending
	}
	result, err := initialApplyWithConfig(context.Background(), initialApplyTestPlan(t), "/private/release", config)
	if !errors.Is(err, ErrBootstrapPending) || result.Bootstrap != InitialApplyStagePendingRecovery {
		t.Fatalf("pending proof result/error = %#v/%v", result, err)
	}
	if got := result; strings.Contains(strings.ToLower(strings.Join([]string{string(got.Bootstrap), string(got.Release)}, ",")), "private") {
		t.Fatalf("result leaked source data: %#v", got)
	}
}

func assertClosedInitialApplyResult(t *testing.T, result InitialApplyResult) {
	t.Helper()
	for _, status := range []InitialApplyStageStatus{
		result.Authority, result.Identity, result.KeyMaterial, result.PostgreSQL,
		result.Runtime, result.Release, result.Media, result.LocalAI, result.Activation, result.Bootstrap,
	} {
		switch status {
		case InitialApplyStageNotApplicable, InitialApplyStageCompleted, InitialApplyStageUnchanged, InitialApplyStagePendingRecovery:
		default:
			t.Fatalf("result has non-closed status %q: %#v", status, result)
		}
	}
}

func initialApplyTestConfig(events *[]string) initialApplyConfig {
	appendEvent := func(name string) { *events = append(*events, name) }
	stage := func(name string) func(context.Context, InitialPlan) error {
		return func(context.Context, InitialPlan) error { appendEvent(name); return nil }
	}
	return initialApplyConfig{
		preflight: initialApplyTestPreflight(func(context.Context, InitialPlan) error { appendEvent("preflight"); return nil }),
		prepareSource: func(context.Context, InitialPlan, string) (initialApplySource, error) {
			appendEvent("source")
			return initialApplySource{close: func() { appendEvent("source-close") }}, nil
		},
		acquireLock: func(context.Context) (initialApplyLock, error) {
			appendEvent("lock")
			return &initialApplyTestLock{}, nil
		},
		selectOperation: func(context.Context, InitialPlan, initialApplySource) (string, initialApplyReleaseProgress, error) {
			appendEvent("operation")
			return initialApplyTestOperation, initialApplyReleaseNeedsPublish, nil
		},
		persistAuthority: func(context.Context, InitialPlan, initialApplySource) error { appendEvent("authority"); return nil },
		convergeIdentity: stage("identity"),
		convergeKey:      stage("key"),
		convergePostgres: stage("postgres"),
		convergeRuntime:  stage("runtime"),
		publishRelease: func(context.Context, InitialPlan, string, initialApplySource) error {
			appendEvent("publish")
			return nil
		},
		convergeMedia: func(context.Context, InitialPlan, string) error { appendEvent("media"); return nil },
		activate:      func(context.Context, InitialPlan, string) error { appendEvent("activation"); return nil },
		provisionProof: func(context.Context, InitialPlan, string) (BootstrapProofResult, error) {
			appendEvent("proof")
			return BootstrapProofResult{Status: BootstrapProofStatusCreated}, nil
		},
	}
}

func initialApplyTestPlan(t *testing.T) InitialPlan {
	t.Helper()
	plan, err := BuildInitialPlan(InitialOptions{
		PublicOrigin:      "https://gallery.example.test",
		ReleaseTrustKeyID: "release-test-key",
		ActiveKeyID:       "credential-test-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}
