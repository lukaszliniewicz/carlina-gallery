package setupapply

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestInitialLocalAIStageIsOptionalOrderedAndResumable(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		plan, err := BuildInitialPlan(InitialOptions{LocalAI: enabled, PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test-key", ActiveKeyID: "credential-test-key"})
		if err != nil {
			t.Fatal(err)
		}
		var events []string
		config := initialApplyTestConfig(&events)
		config.convergeLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
			events = append(events, "local-ai")
			return InitialApplyStageCompleted, nil
		}
		config.verifyLocalAI = func(context.Context) error { events = append(events, "verify-local-ai"); return nil }
		result, err := initialApplyWithConfig(context.Background(), plan, "/private/release", config)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"source", "preflight", "lock", "authority", "identity", "key", "postgres", "runtime", "operation", "publish", "media"}
		if enabled {
			want = append(want, "local-ai")
		}
		want = append(want, "activation", "proof", "source-close")
		if !reflect.DeepEqual(events, want) {
			t.Fatalf("stage order=%v", events)
		}
		if enabled && result.LocalAI != InitialApplyStageCompleted || !enabled && result.LocalAI != InitialApplyStageNotApplicable {
			t.Fatal("wrong optional stage outcome")
		}
		if !enabled {
			continue
		}
		events = nil
		config.convergeLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
			return InitialApplyStageNotApplicable, errors.New("private failure")
		}
		result, err = initialApplyWithConfig(context.Background(), plan, "/private/release", config)
		if !errors.Is(err, ErrUnavailable) || result.Activation != InitialApplyStageNotApplicable {
			t.Fatal("CPU failure reached activation")
		}
		events = nil
		config.selectOperation = func(context.Context, InitialPlan, initialApplySource) (string, initialApplyReleaseProgress, error) {
			return initialApplyTestOperation, initialApplyReleaseAccepted, nil
		}
		result, err = initialApplyWithConfig(context.Background(), plan, "/private/release", config)
		if err != nil || result.LocalAI != InitialApplyStageUnchanged {
			t.Fatal("accepted rerun did not verify CPU")
		}
		found := false
		for _, event := range events {
			found = found || event == "verify-local-ai"
		}
		if !found {
			t.Fatal("verification omitted")
		}
	}
}

func TestInitialLocalAIInterruptionStopsBeforeActivation(t *testing.T) {
	plan, err := BuildInitialPlan(InitialOptions{LocalAI: true, PublicOrigin: "https://gallery.example.test", ReleaseTrustKeyID: "release-test-key", ActiveKeyID: "credential-test-key"})
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	config := initialApplyTestConfig(&events)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	config.convergeLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
		cancel()
		return InitialApplyStageCompleted, nil
	}
	config.verifyLocalAI = func(context.Context) error { return nil }
	config.activate = func(context.Context, InitialPlan, string) error {
		t.Fatal("activation ran after interruption")
		return nil
	}
	result, err := initialApplyWithConfig(ctx, plan, "/private/release", config)
	if !errors.Is(err, ErrUnavailable) || result.Activation != InitialApplyStageNotApplicable {
		t.Fatal("interrupted CPU stage reached activation")
	}
}
