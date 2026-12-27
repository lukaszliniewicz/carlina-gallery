//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasetrust"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
)

type fakeMediaStackRunner struct {
	observations []mediaStackObservation
	builds       []mediaStackBuildObservation
	verifyErr    error
	runErr       error
	verifyCalls  int
	runCalls     int
	verifyFn     func(context.Context, mediaStackRunRequest)
	runFn        func(context.Context, mediaStackRunRequest)
}

func (f *fakeMediaStackRunner) run(ctx context.Context, request mediaStackRunRequest) (mediaStackBuildObservation, error) {
	f.runCalls++
	if f.runFn != nil {
		f.runFn(ctx, request)
	}
	if f.runErr != nil {
		return 0, f.runErr
	}
	if len(f.builds) == 0 {
		return 0, errors.New("missing build observation")
	}
	result := f.builds[0]
	f.builds = f.builds[1:]
	return result, nil
}

func (f *fakeMediaStackRunner) verify(ctx context.Context, request mediaStackRunRequest) (mediaStackObservation, error) {
	f.verifyCalls++
	if f.verifyFn != nil {
		f.verifyFn(ctx, request)
	}
	if f.verifyErr != nil {
		return 0, f.verifyErr
	}
	if len(f.observations) == 0 {
		return 0, errors.New("missing verify observation")
	}
	result := f.observations[0]
	f.observations = f.observations[1:]
	return result, nil
}

func newMediaStackFixture(t *testing.T, observations []mediaStackObservation, builds []mediaStackBuildObservation) (InitialPlan, mediaStackConfig, *fakeMediaStackRunner, setup.ReleaseManifest) {
	t.Helper()
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	publishFixtureRelease(t, plan, publisher, bundle, testReleaseOperationID)
	runner := &fakeMediaStackRunner{observations: observations, builds: builds}
	config := mediaStackConfig{
		requireRoot: true,
		isRoot:      func() bool { return true },
		publisher:   publisher,
		runner:      runner,
		qualify:     func(context.Context, InitialPlan) error { return nil },
		timeout:     time.Second,
	}
	return plan, config, runner, manifest
}

func TestConvergePreparedMediaStackExactRootIsUnchanged(t *testing.T) {
	plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
	qualified := 0
	config.qualify = func(context.Context, InitialPlan) error { qualified++; return nil }

	result, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if err != nil {
		t.Fatalf("convergeReleaseMediaStack() error = %v", err)
	}
	if result != (MediaStackResult{Status: StatusUnchanged}) {
		t.Fatalf("result = %#v, want unchanged", result)
	}
	if runner.verifyCalls != 1 || runner.runCalls != 0 || qualified != 1 {
		t.Fatalf("verify/run/qualify calls = %d/%d/%d, want 1/0/1", runner.verifyCalls, runner.runCalls, qualified)
	}
}

func TestConvergePreparedMediaStackBuildsAbsentRootWithFixedContract(t *testing.T) {
	plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackExact}, []mediaStackBuildObservation{mediaStackBuildCreated})
	lockHeld := false
	originalAcquire := config.publisher.acquireLock
	config.publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
		lock, err := originalAcquire(ctx)
		if err == nil {
			lockHeld = true
		}
		return lock, err
	}
	runner.runFn = func(ctx context.Context, request mediaStackRunRequest) {
		if !lockHeld {
			t.Fatal("runner invoked before setup lock")
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("runner context has no bounded deadline")
		}
		wantEnvironment := mediaStackEnvironment(plan.Authority.Installation.MediaStackRoot)
		wantBuilder := filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision, "scripts", "build-media-stack.sh")
		if request.Root != plan.Authority.Installation.MediaStackRoot || request.BuilderPath != wantBuilder || request.Jobs != mediaStackBuildJobs || request.WorkingDirectory != "/" || request.OutputLimit != mediaStackOutputLimit || !reflect.DeepEqual(request.Environment, wantEnvironment) {
			t.Fatalf("request = %#v, want fixed builder/root/jobs/environment/cwd/output bound", request)
		}
		if len(request.descriptors) != 5 {
			t.Fatalf("retained descriptors = %d, want 5", len(request.descriptors))
		}
		for _, descriptor := range request.descriptors {
			if descriptor == nil {
				t.Fatal("nil retained release descriptor")
			}
			if _, err := descriptor.Stat(); err != nil {
				t.Fatalf("retained descriptor not open: %v", err)
			}
		}
	}

	result, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if err != nil {
		t.Fatalf("convergeReleaseMediaStack() error = %v", err)
	}
	if result != (MediaStackResult{Status: StatusCreated}) {
		t.Fatalf("result = %#v, want created", result)
	}
	if runner.verifyCalls != 2 || runner.runCalls != 1 {
		t.Fatalf("verify/run calls = %d/%d, want 2/1", runner.verifyCalls, runner.runCalls)
	}
}

func TestConvergeMediaStackSelectsOnlyExactPreparedOrCurrentState(t *testing.T) {
	t.Run("prepared operation", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
		_, err := convergeReleaseMediaStack(context.Background(), plan, "22222222-2222-4222-8222-222222222222", mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
			t.Fatalf("wrong prepared operation = %v, calls=%d/%d", err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("prepared phase", func(t *testing.T) {
		plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Candidate: &setup.CandidateRelease{
			Revision: manifest.Revision, ManifestSHA256: mustPublishDigest(t, manifest), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID, Phase: setup.CandidatePhaseSwitched,
		}})
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
			t.Fatalf("wrong prepared phase = %v, calls=%d/%d", err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("ordinary prepared rejects restore purpose", func(t *testing.T) {
		plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Candidate: &setup.CandidateRelease{
			Revision: manifest.Revision, ManifestSHA256: mustPublishDigest(t, manifest), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID,
			Phase: setup.CandidatePhasePrepared, Purpose: setup.CandidatePurposeRestore,
		}})
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
			t.Fatalf("ordinary prepared restore-purpose error=%v calls=%d/%d", err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("restore target selects only restore purpose", func(t *testing.T) {
		plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetRestoreCandidate, config)
		if !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
			t.Fatalf("restore target ordinary-purpose error=%v calls=%d/%d", err, runner.verifyCalls, runner.runCalls)
		}
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Candidate: &setup.CandidateRelease{
			Revision: manifest.Revision, ManifestSHA256: mustPublishDigest(t, manifest), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID,
			Phase: setup.CandidatePhaseSwitched, Purpose: setup.CandidatePurposeRestore,
		}})
		result, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetRestoreCandidate, config)
		if err != nil || result.Status != StatusUnchanged || runner.verifyCalls != 1 || runner.runCalls != 0 {
			t.Fatalf("restore target result=%#v error=%v calls=%d/%d", result, err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("current repair", func(t *testing.T) {
		plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: &setup.ReleaseRecord{
			Revision: manifest.Revision, ManifestSHA256: mustPublishDigest(t, manifest), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
			AcceptedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID,
		}})
		result, err := convergeReleaseMediaStack(context.Background(), plan, "", mediaStackTargetCurrent, config)
		if err != nil || result.Status != StatusUnchanged || runner.verifyCalls != 1 {
			t.Fatalf("current repair result/error/calls = %#v/%v/%d", result, err, runner.verifyCalls)
		}
	})
	t.Run("current with candidate is ambiguous", func(t *testing.T) {
		plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
		writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2,
			Current:   &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: mustPublishDigest(t, manifest), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax, AcceptedAt: time.Date(2026, 8, 12, 11, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID},
			Candidate: &setup.CandidateRelease{Revision: strings.Repeat("b", 40), ManifestSHA256: strings.Repeat("c", 64), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax, PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: "22222222-2222-4222-8222-222222222222", Phase: setup.CandidatePhasePrepared},
		})
		_, err := convergeReleaseMediaStack(context.Background(), plan, "", mediaStackTargetCurrent, config)
		if !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 {
			t.Fatalf("ambiguous current = %v, verify calls=%d", err, runner.verifyCalls)
		}
	})
}

func TestConvergeMediaStackRejectsReleaseBindingAndTreeFailures(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, InitialPlan, setup.ReleaseManifest)
	}{
		{name: "wrong digest", mutate: func(t *testing.T, plan InitialPlan, manifest setup.ReleaseManifest) {
			writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Candidate: &setup.CandidateRelease{Revision: manifest.Revision, ManifestSHA256: strings.Repeat("0", 64), SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax, PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID, Phase: setup.CandidatePhasePrepared}})
		}},
		{name: "wrong schema", mutate: func(t *testing.T, plan InitialPlan, manifest setup.ReleaseManifest) {
			writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Candidate: &setup.CandidateRelease{Revision: manifest.Revision, ManifestSHA256: mustPublishDigest(t, manifest), SchemaMin: manifest.SchemaMin + 1, SchemaMax: manifest.SchemaMax + 1, PreparedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID, Phase: setup.CandidatePhasePrepared}})
		}},
		{name: "tree", mutate: func(t *testing.T, plan InitialPlan, manifest setup.ReleaseManifest) {
			if err := os.WriteFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision, "unexpected"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "signature", mutate: func(t *testing.T, plan InitialPlan, manifest setup.ReleaseManifest) {
			if err := os.WriteFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision, setup.ReleaseManifestSignatureFilename), make([]byte, ed25519.SignatureSize), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
			test.mutate(t, plan, manifest)
			_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
			if !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
				t.Fatalf("failure = %v, verify/run=%d/%d", err, runner.verifyCalls, runner.runCalls)
			}
		})
	}
}

func TestConvergeMediaStackRejectsDescriptorPathRace(t *testing.T) {
	plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
	called := false
	config.beforeBuilderHash = func() {
		if called {
			return
		}
		called = true
		path := filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision, "scripts", "build-media-stack.sh")
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/bash\nexit 99\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if !called || !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
		t.Fatalf("path race called/error/verify/run = %v/%v/%d/%d", called, err, runner.verifyCalls, runner.runCalls)
	}
}

func TestConvergeMediaStackRejectsDescriptorHashRace(t *testing.T) {
	plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
	called := false
	config.beforeBuilderHash = func() {
		if called {
			return
		}
		called = true
		path := filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision, "scripts", "build-media-stack.sh")
		if err := os.WriteFile(path, []byte("#!/bin/bash\nexit 99\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if !called || !errors.Is(err, ErrConflict) || runner.verifyCalls != 0 || runner.runCalls != 0 {
		t.Fatalf("hash race called/error/verify/run = %v/%v/%d/%d", called, err, runner.verifyCalls, runner.runCalls)
	}
}

func TestConvergeMediaStackKeepsCheckedInputPinsAcrossPostValidationPathSubstitution(t *testing.T) {
	plan, config, runner, manifest := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackExact}, []mediaStackBuildObservation{mediaStackBuildCreated})
	builderPath := filepath.Join(plan.Authority.Installation.ReleaseRoot, manifest.Revision, "scripts", "build-media-stack.sh")
	original, err := os.ReadFile(builderPath)
	if err != nil {
		t.Fatal(err)
	}
	substituted := false
	runner.verifyFn = func(_ context.Context, request mediaStackRunRequest) {
		if substituted {
			return
		}
		substituted = true
		if request.BuilderPath != builderPath {
			t.Fatalf("builder path = %q, want canonical verified path %q", request.BuilderPath, builderPath)
		}
		if err := os.Rename(builderPath, builderPath+".validated"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(builderPath, []byte("#!/bin/bash\nexit 99\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runner.runFn = func(_ context.Context, request mediaStackRunRequest) {
		if !substituted || request.BuilderPath != builderPath {
			t.Fatalf("run request did not retain canonical builder path after substitution: %#v", request)
		}
		got := make([]byte, len(original))
		if count, err := request.descriptors[0].ReadAt(got, 0); err != nil || count != len(got) || !bytes.Equal(got, original) {
			t.Fatalf("retained builder descriptor = %q/%d/%v, want checked source bytes", got, count, err)
		}
	}

	result, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if err != nil || result.Status != StatusCreated || runner.verifyCalls != 2 || runner.runCalls != 1 {
		t.Fatalf("result/error/verify/run = %#v/%v/%d/%d, want created/nil/2/1", result, err, runner.verifyCalls, runner.runCalls)
	}
}

func TestConvergeMediaStackConflictsAndFailuresAreClosed(t *testing.T) {
	t.Run("initial verifier failure", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, nil, nil)
		runner.verifyErr = errors.New("private verifier failure")
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrUnavailable) || runner.runCalls != 0 {
			t.Fatalf("error/run = %v/%d", err, runner.runCalls)
		}
	})
	t.Run("initial conflict", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackConflict}, nil)
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrConflict) || runner.runCalls != 0 {
			t.Fatalf("error/run = %v/%d", err, runner.runCalls)
		}
	})
	t.Run("unchanged builder race rechecks exact root", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackExact}, []mediaStackBuildObservation{mediaStackBuildUnchanged})
		result, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if err != nil || result.Status != StatusUnchanged || runner.runCalls != 1 {
			t.Fatalf("result/error/run = %#v/%v/%d", result, err, runner.runCalls)
		}
	})
	t.Run("concurrent exact winner rechecks and is unchanged", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackExact}, []mediaStackBuildObservation{mediaStackBuildConflict})
		qualified := 0
		config.qualify = func(context.Context, InitialPlan) error { qualified++; return nil }
		result, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if err != nil || result.Status != StatusUnchanged || runner.verifyCalls != 2 || runner.runCalls != 1 || qualified != 1 {
			t.Fatalf("result/error/verify/run/qualify = %#v/%v/%d/%d/%d, want unchanged/nil/2/1/1", result, err, runner.verifyCalls, runner.runCalls, qualified)
		}
	})
	t.Run("concurrent bad winner rechecks and conflicts", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackConflict}, []mediaStackBuildObservation{mediaStackBuildConflict})
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrConflict) || runner.verifyCalls != 2 || runner.runCalls != 1 {
			t.Fatalf("error/verify/run = %v/%d/%d, want conflict/2/1", err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("concurrent winner verifier failure is unavailable", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent}, []mediaStackBuildObservation{mediaStackBuildConflict})
		runner.verifyFn = func(_ context.Context, _ mediaStackRunRequest) {
			if runner.verifyCalls == 2 {
				runner.verifyErr = errors.New("private post-conflict verifier failure")
			}
		}
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrUnavailable) || runner.verifyCalls != 2 || runner.runCalls != 1 {
			t.Fatalf("error/verify/run = %v/%d/%d, want unavailable/2/1", err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("post run conflict", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackConflict}, []mediaStackBuildObservation{mediaStackBuildCreated})
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrConflict) || runner.runCalls != 1 {
			t.Fatalf("error/run = %v/%d", err, runner.runCalls)
		}
	})
	t.Run("post run media qualification", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent, mediaStackExact}, []mediaStackBuildObservation{mediaStackBuildCreated})
		config.qualify = func(context.Context, InitialPlan) error { return errors.New("private probe failure") }
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrUnavailable) || runner.runCalls != 1 {
			t.Fatalf("error/run = %v/%d", err, runner.runCalls)
		}
	})
	t.Run("builder failure", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent}, nil)
		runner.runErr = errors.New("private builder failure")
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrUnavailable) || runner.verifyCalls != 1 || runner.runCalls != 1 {
			t.Fatalf("error/verify/run = %v/%d/%d", err, runner.verifyCalls, runner.runCalls)
		}
	})
	t.Run("builder timeout", func(t *testing.T) {
		plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackAbsent}, nil)
		config.timeout = 100 * time.Millisecond
		runner.runFn = func(ctx context.Context, _ mediaStackRunRequest) { <-ctx.Done() }
		_, err := convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
		if !errors.Is(err, ErrUnavailable) || runner.runCalls != 1 {
			t.Fatalf("error/run = %v/%d", err, runner.runCalls)
		}
	})
}

func TestConvergeMediaStackCancellationAndRootGateStopBeforeLock(t *testing.T) {
	plan, config, runner, _ := newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
	lockCalls := 0
	config.publisher.acquireLock = func(context.Context) (*os.File, error) { lockCalls++; return nil, errors.New("must not lock") }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := convergeReleaseMediaStack(ctx, plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if !errors.Is(err, ErrUnavailable) || lockCalls != 0 || runner.verifyCalls != 0 {
		t.Fatalf("cancel error/lock/verify = %v/%d/%d", err, lockCalls, runner.verifyCalls)
	}

	plan, config, runner, _ = newMediaStackFixture(t, []mediaStackObservation{mediaStackExact}, nil)
	config.isRoot = func() bool { return false }
	_, err = convergeReleaseMediaStack(context.Background(), plan, testReleaseOperationID, mediaStackTargetPrepared, config)
	if !errors.Is(err, ErrUnavailable) || runner.verifyCalls != 0 {
		t.Fatalf("root error/verify = %v/%d", err, runner.verifyCalls)
	}
}

func TestProductionMediaStackRunnerUsesFixedBashChildContract(t *testing.T) {
	directory := t.TempDir()
	builder := filepath.Join(directory, "builder.sh")
	contents := "#!/bin/bash\n" +
		"[[ -n \"${BASH_VERSION:-}\" ]] || exit 90\n" +
		"printf '%s\\n' \"$PWD\" \"$LC_ALL\" \"$LANG\" \"$PATH\" \"$CARLINA_MEDIA_STACK_EXEC_ROOT\" \"$CARLINA_MEDIA_STACK_JOBS\" \"$#\" \"${1:-}\" > \"$(dirname -- \"$0\")/observation\"\n" +
		"if [[ \"${1:-}\" == \"--verify\" ]]; then exit 11; fi\n" +
		"exit 10\n"
	if err := os.WriteFile(builder, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
	descriptors := make([]*os.File, 0, 5)
	for range 5 {
		file, err := os.Open(builder)
		if err != nil {
			t.Fatal(err)
		}
		descriptors = append(descriptors, file)
	}
	defer func() {
		for _, file := range descriptors {
			_ = file.Close()
		}
	}()
	request := mediaStackRunRequest{
		Root:             initialMediaStackRoot,
		BuilderPath:      builder,
		Jobs:             mediaStackBuildJobs,
		Environment:      mediaStackEnvironment(initialMediaStackRoot),
		WorkingDirectory: "/",
		OutputLimit:      mediaStackOutputLimit,
		descriptors:      descriptors,
	}
	runner := productionMediaStackRunner{}
	status, err := runner.run(context.Background(), request)
	if err != nil || status != mediaStackBuildUnchanged {
		t.Fatalf("run status/error = %v/%v, want unchanged/nil", status, err)
	}
	fields, err := os.ReadFile(filepath.Join(directory, "observation"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/", "C", "C", "/usr/sbin:/usr/bin:/sbin:/bin", initialMediaStackRoot, "2", "0", ""}
	if got := strings.Split(string(fields), "\n"); !reflect.DeepEqual(got, append(want, "")) {
		t.Fatalf("child observations = %#v, want %#v", got, append(want, ""))
	}
	observation, err := runner.verify(context.Background(), request)
	if err != nil || observation != mediaStackAbsent {
		t.Fatalf("verify observation/error = %v/%v, want absent/nil", observation, err)
	}
	fields, err = os.ReadFile(filepath.Join(directory, "observation"))
	if err != nil {
		t.Fatal(err)
	}
	want[6], want[7] = "1", "--verify"
	if got := strings.Split(string(fields), "\n"); !reflect.DeepEqual(got, append(want, "")) {
		t.Fatalf("verify child observations = %#v, want %#v", got, append(want, ""))
	}
	if err := os.WriteFile(builder, []byte("#!/bin/bash\nexit 13\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	status, err = runner.run(context.Background(), request)
	if err != nil || status != mediaStackBuildConflict {
		t.Fatalf("conflict run status/error = %v/%v, want build conflict/nil", status, err)
	}
	if err := os.WriteFile(builder, []byte("#!/bin/bash\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.run(context.Background(), request); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failed build error = %v, want unavailable", err)
	}
}

func TestRunMediaStackProcessRejectsUnexpectedArguments(t *testing.T) {
	request := mediaStackRunRequest{
		Root:             initialMediaStackRoot,
		BuilderPath:      "/bin/true",
		Jobs:             mediaStackBuildJobs,
		Environment:      mediaStackEnvironment(initialMediaStackRoot),
		WorkingDirectory: "/",
		OutputLimit:      mediaStackOutputLimit,
		descriptors:      []*os.File{os.Stdin, os.Stdout, os.Stderr, os.Stdin},
	}
	if _, err := runMediaStackProcess(context.Background(), request, "--verify", "unexpected"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unexpected process args error = %v, want unavailable", err)
	}
}

func TestRunMediaStackProcessCancellationTerminatesProcessGroup(t *testing.T) {
	directory := t.TempDir()
	builder := filepath.Join(directory, "builder.sh")
	writeMediaStackProcessBuilder(t, builder, "#!/bin/bash\n"+
		"set -eu\n"+
		"sleep 300 &\n"+
		"child=$!\n"+
		"printf '%s\\n' \"${child}\" > \"$(dirname -- \"$0\")/child.pid\"\n"+
		"wait \"${child}\"\n")
	request := newMediaStackProcessRequest(t, builder)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runMediaStackProcess(ctx, request)
		done <- err
	}()
	childPID := waitForMediaStackChildPID(t, filepath.Join(directory, "child.pid"))
	childMayRemain := true
	defer func() {
		if childMayRemain {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("cancelled media process error = %v, want unavailable", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled media process was not reaped")
	}
	waitForMediaStackChildExit(t, childPID)
	childMayRemain = false
}

func TestRunMediaStackProcessOutputLimitTerminatesProcessGroup(t *testing.T) {
	directory := t.TempDir()
	builder := filepath.Join(directory, "builder.sh")
	writeMediaStackProcessBuilder(t, builder, "#!/bin/bash\n"+
		"set -eu\n"+
		"sleep 300 &\n"+
		"child=$!\n"+
		"printf '%s\\n' \"${child}\" > \"$(dirname -- \"$0\")/child.pid\"\n"+
		"for _ in $(seq 1 4096); do printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n'; done\n"+
		"wait \"${child}\"\n")
	request := newMediaStackProcessRequest(t, builder)
	_, err := runMediaStackProcess(context.Background(), request)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("output-limited media process error = %v, want unavailable", err)
	}
	childPID := waitForMediaStackChildPID(t, filepath.Join(directory, "child.pid"))
	childMayRemain := true
	defer func() {
		if childMayRemain {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	}()
	waitForMediaStackChildExit(t, childPID)
	childMayRemain = false
}

func TestMediaStackProcessDoneTerminatesExitedLeaderGroupAfterAbort(t *testing.T) {
	for _, test := range []struct {
		name     string
		context  func() context.Context
		exceeded bool
	}{
		{
			name: "cancelled",
			context: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
		},
		{name: "output limit", context: context.Background, exceeded: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, childPID := startExitedMediaStackProcessGroup(t)
			childMayRemain := true
			defer func() {
				if childMayRemain {
					_ = syscall.Kill(childPID, syscall.SIGKILL)
				}
			}()
			output := &mediaStackBoundedOutput{limit: mediaStackOutputLimit, exceeded: test.exceeded}
			if _, err := mediaStackProcessDone(test.context(), output, command, nil); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("completed aborted media process error = %v, want unavailable", err)
			}
			waitForMediaStackChildExit(t, childPID)
			childMayRemain = false
		})
	}
}

func startExitedMediaStackProcessGroup(t *testing.T) (*exec.Cmd, int) {
	t.Helper()
	directory := t.TempDir()
	pidPath := filepath.Join(directory, "child.pid")
	command := exec.Command("/bin/bash", "-c", "sleep 300 >/dev/null 2>&1 & printf '%s\\n' \"$!\" > \"$1\"", "--", pidPath)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	return command, waitForMediaStackChildPID(t, pidPath)
}

func writeMediaStackProcessBuilder(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}

func newMediaStackProcessRequest(t *testing.T, builder string) mediaStackRunRequest {
	t.Helper()
	descriptors := make([]*os.File, 0, 5)
	for range 5 {
		file, err := os.Open(builder)
		if err != nil {
			t.Fatal(err)
		}
		descriptors = append(descriptors, file)
	}
	t.Cleanup(func() {
		for _, file := range descriptors {
			_ = file.Close()
		}
	})
	return mediaStackRunRequest{
		Root:             initialMediaStackRoot,
		BuilderPath:      builder,
		Jobs:             mediaStackBuildJobs,
		Environment:      mediaStackEnvironment(initialMediaStackRoot),
		WorkingDirectory: "/",
		OutputLimit:      mediaStackOutputLimit,
		descriptors:      descriptors,
	}
}

func waitForMediaStackChildPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		contents, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(contents)))
			if parseErr != nil || pid <= 0 {
				t.Fatalf("media child PID = %q (%v), want positive PID", contents, parseErr)
			}
			return pid
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("media process did not record a child PID")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForMediaStackChildExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatalf("probe media child PID %d: %v", pid, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("media child PID %d survived group termination", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProductionMediaStackUsesFixedOfficialTrustWithoutBuild(t *testing.T) {
	official := releasetrust.OfficialPublicKeys()
	config := productionMediaStackConfig()
	if config.timeout != mediaStackBuildTimeout || config.publisher.anchor != "/" || config.publisher.installation != installationAuthorityPath ||
		!reflect.DeepEqual(config.publisher.trustKeys, official) {
		t.Fatalf("production config does not retain the fixed official-trust boundary")
	}
	if len(config.publisher.trustKeys) != 1 || len(config.publisher.trustKeys["release-dev-2026-08-28"]) == 0 {
		t.Fatalf("production config omitted the fixed development trust key")
	}
}
