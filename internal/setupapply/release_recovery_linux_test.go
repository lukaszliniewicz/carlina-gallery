//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type recoveryLifecycleFake struct {
	events *[]string
	fail   map[string]error
}

func (fake recoveryLifecycleFake) StopInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("stop")
}

func (fake recoveryLifecycleFake) DaemonReloadInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("reload")
}

func (fake recoveryLifecycleFake) EnableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("enable")
}

func (fake recoveryLifecycleFake) StartInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("start")
}

func (fake recoveryLifecycleFake) call(stage string) (InitialBaselineServiceLifecycleResult, error) {
	*fake.events = append(*fake.events, stage)
	if err := fake.fail[stage]; err != nil {
		return InitialBaselineServiceLifecycleResult{}, err
	}
	return InitialBaselineServiceLifecycleResult{Status: InitialBaselineServiceLifecycleStatusCompleted}, nil
}

type runtimeRecoveryFixture struct {
	plan      InitialPlan
	config    releaseRecoveryConfig
	current   *setup.ReleaseRecord
	candidate *setup.CandidateRelease
	events    *[]string
	locks     *int
}

func newRuntimeRecoveryFixture(t *testing.T, phase setup.CandidatePhase) runtimeRecoveryFixture {
	t.Helper()
	plan, transition, current, candidate := newTransitionUpdateFixture(t)
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: current, Candidate: candidateToPhase(t, candidate, phase)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	events := make([]string, 0, 8)
	locks := 0
	publisher := transition.publisher
	acquire := publisher.acquireLock
	publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
		locks++
		return acquire(ctx)
	}
	transition.publisher = publisher
	config := releaseRecoveryConfig{
		transition: transition,
		lifecycle:  recoveryLifecycleFake{events: &events, fail: make(map[string]error)},
		probe: releaseDatabaseProbeFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			return ReleaseDatabaseResult{SchemaVersion: current.SchemaMax}, nil
		}),
		qualify: func(context.Context, InitialPlan) error {
			events = append(events, "media")
			return nil
		},
		readiness: func(_ context.Context, _ InitialPlan, revision string) (CandidateReadinessResult, error) {
			events = append(events, "ready")
			if revision != current.Revision {
				t.Fatalf("recovery readiness revision = %q, want current %q", revision, current.Revision)
			}
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		},
	}
	return runtimeRecoveryFixture{plan: plan, config: config, current: current, candidate: candidateToPhase(t, candidate, phase), events: &events, locks: &locks}
}

func TestRecoverSwitchedReleaseRuntimeRestoresBaselineBeforeClearingCandidate(t *testing.T) {
	fixture := newRuntimeRecoveryFixture(t, setup.CandidatePhaseSwitched)
	result, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("runtime recovery = %#v, %v", result, err)
	}
	if *fixture.locks != 1 {
		t.Fatalf("setup locks = %d, want one", *fixture.locks)
	}
	wantEvents := []string{"stop", "reload", "enable", "start", "media", "ready"}
	if !reflect.DeepEqual(*fixture.events, wantEvents) {
		t.Fatalf("recovery events = %#v, want %#v", *fixture.events, wantEvents)
	}
	assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.current.Revision))
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == fixture.current.Revision
	})
}

func TestRecoverSwitchedReleaseRuntimeRepairsStoppedSwitchedActivation(t *testing.T) {
	fixture := newRuntimeRecoveryFixture(t, setup.CandidatePhaseSwitched)
	manifest, err := readActivationManifest(fixture.plan, fixture.candidate.Revision)
	if err != nil {
		t.Fatal(err)
	}
	activation := newActivationFixture(t, fixture.plan, fixture.config.transition.publisher, manifest, fixture.candidate.OperationID)
	calls := 0
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.candidate.OperationID, activationInitializer(t, activation, &calls, errors.New("candidate database failure")), activation.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("activation failure = %v", err)
	}
	if calls != 1 {
		t.Fatalf("candidate database calls = %d", calls)
	}
	assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.candidate.Revision))

	result, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config)
	if err != nil || result.State != ReleaseTransitionStatusUpdated {
		t.Fatalf("recovery after stopped candidate = %#v, %v", result, err)
	}
	if !reflect.DeepEqual(*fixture.events, []string{"stop", "reload", "enable", "start", "media", "ready"}) {
		t.Fatalf("recovery events = %#v", *fixture.events)
	}
}

func TestRecoverSwitchedReleaseRuntimeReadyCandidateStopsAndRestoresBaseline(t *testing.T) {
	fixture := newRuntimeRecoveryFixture(t, setup.CandidatePhaseReady)
	if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*fixture.events, []string{"stop", "reload", "enable", "start", "media", "ready"}) {
		t.Fatalf("ready recovery events = %#v", *fixture.events)
	}
}

func TestRecoverForwardCandidateNeverRestoresPredecessor(t *testing.T) {
	plan, transition, current, candidate := newTransitionUpdateFixtureWithSchemas(t, 45, 45, 45, 57)
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3, Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseForward)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	manifest, err := readActivationManifest(plan, candidate.Revision)
	if err != nil {
		t.Fatal(err)
	}
	activation := newActivationFixture(t, plan, transition.publisher, manifest, candidate.OperationID)
	initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		return ReleaseDatabaseResult{SchemaVersion: 57}, nil
	})
	config := releaseRecoveryConfig{transition: transition, lifecycle: activation.config.lifecycle, qualify: activation.config.qualify, readiness: activation.config.readiness, initializer: initializer, activation: &activation.config}
	result, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), plan, config)
	if err != nil || result.State != ReleaseTransitionStatusUpdated {
		t.Fatalf("forward recovery = %#v, %v", result, err)
	}
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, candidate.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == candidate.Revision && state.Previous != nil && state.Previous.Revision == current.Revision
	})
}

func TestRecoverSwitchedCandidateCrossedLedgerPersistsForwardAndResumesCandidate(t *testing.T) {
	plan, transition, current, candidate := newTransitionUpdateFixtureWithSchemas(t, 45, 45, 45, 57)
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3, Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseSwitched)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	manifest, err := readActivationManifest(plan, candidate.Revision)
	if err != nil {
		t.Fatal(err)
	}
	activation := newActivationFixture(t, plan, transition.publisher, manifest, candidate.OperationID)
	probeCalls := 0
	config := releaseRecoveryConfig{
		transition: transition, lifecycle: activation.config.lifecycle, qualify: activation.config.qualify, readiness: activation.config.readiness,
		probe: releaseDatabaseProbeFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			probeCalls++
			return ReleaseDatabaseResult{SchemaVersion: 46}, nil
		}),
		initializer: releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			return ReleaseDatabaseResult{SchemaVersion: 57}, nil
		}),
		activation: &activation.config,
	}
	result, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), plan, config)
	if err != nil || result.State != ReleaseTransitionStatusUpdated || probeCalls != 1 {
		t.Fatalf("crossed-ledger recovery = %#v, %v, probes=%d", result, err, probeCalls)
	}
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, candidate.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == candidate.Revision && state.Previous != nil && state.Previous.Revision == current.Revision
	})
}

func TestRecoverReadyCandidateWithCrossedLedgerResumesCandidate(t *testing.T) {
	plan, transition, current, candidate := newTransitionUpdateFixtureWithSchemas(t, 45, 45, 45, 57)
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 4, Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseReady)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	manifest, err := readActivationManifest(plan, candidate.Revision)
	if err != nil {
		t.Fatal(err)
	}
	activation := newActivationFixture(t, plan, transition.publisher, manifest, candidate.OperationID)
	config := releaseRecoveryConfig{
		transition: transition, lifecycle: activation.config.lifecycle, qualify: activation.config.qualify, readiness: activation.config.readiness,
		probe: releaseDatabaseProbeFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			return ReleaseDatabaseResult{SchemaVersion: 57}, nil
		}),
		initializer: releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			t.Fatal("ready candidate must not rerun database initialization")
			return ReleaseDatabaseResult{}, nil
		}),
		activation: &activation.config,
	}
	result, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), plan, config)
	if err != nil || result.State != ReleaseTransitionStatusUpdated {
		t.Fatalf("ready crossed-ledger recovery = %#v, %v", result, err)
	}
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, candidate.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == candidate.Revision && state.Previous != nil && state.Previous.Revision == current.Revision
	})
}

func TestOrdinaryRecoveryRejectsHistoricalRestoreCandidateBeforeServiceAction(t *testing.T) {
	fixture := newRuntimeRecoveryFixture(t, setup.CandidatePhaseSwitched)
	state := readTransitionFixtureState(t, fixture.plan)
	state.Candidate.Purpose = setup.CandidatePurposeRestore
	writeTransitionFixtureState(t, fixture.plan, state)

	if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("runtime recovery error = %v, want ErrConflict", err)
	}
	if len(*fixture.events) != 0 {
		t.Fatalf("ordinary recovery ran lifecycle actions: %#v", *fixture.events)
	}
	if _, err := recoverSwitchedReleaseWithConfig(context.Background(), fixture.plan, fixture.config.transition); !errors.Is(err, ErrConflict) {
		t.Fatalf("link-only recovery error = %v, want ErrConflict", err)
	}
}

func TestRecoverSwitchedReleaseRuntimeFailuresRetainCandidateAndResume(t *testing.T) {
	for _, test := range []struct {
		name                 string
		adjust               func(*runtimeRecoveryFixture) func()
		wantCandidateLink    bool
		activationMustReject bool
	}{
		{name: "stop", adjust: func(fixture *runtimeRecoveryFixture) func() {
			fixture.config.lifecycle = recoveryLifecycleFake{events: fixture.events, fail: map[string]error{"stop": errors.New("private stop")}}
			return func() {}
		}, wantCandidateLink: true},
		{name: "link", adjust: func(fixture *runtimeRecoveryFixture) func() {
			original := fixture.config.transition.publisher.renameReplace
			fixture.config.transition.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
				if newName == filepath.Base(fixture.plan.Authority.Installation.CurrentReleaseLink) {
					return unix.EIO
				}
				return original(oldDirectory, oldName, newDirectory, newName)
			}
			return func() { fixture.config.transition.publisher.renameReplace = original }
		}, wantCandidateLink: true},
		{name: "reload", adjust: func(fixture *runtimeRecoveryFixture) func() {
			fixture.config.lifecycle = recoveryLifecycleFake{events: fixture.events, fail: map[string]error{"reload": errors.New("private reload")}}
			return func() {}
		}, activationMustReject: true},
		{name: "enable", adjust: func(fixture *runtimeRecoveryFixture) func() {
			fixture.config.lifecycle = recoveryLifecycleFake{events: fixture.events, fail: map[string]error{"enable": errors.New("private enable")}}
			return func() {}
		}, activationMustReject: true},
		{name: "start", adjust: func(fixture *runtimeRecoveryFixture) func() {
			fixture.config.lifecycle = recoveryLifecycleFake{events: fixture.events, fail: map[string]error{"start": errors.New("private start")}}
			return func() {}
		}, activationMustReject: true},
		{name: "media", adjust: func(fixture *runtimeRecoveryFixture) func() {
			fixture.config.qualify = func(context.Context, InitialPlan) error {
				*fixture.events = append(*fixture.events, "media")
				return errors.New("private media")
			}
			return func() {}
		}, activationMustReject: true},
		{name: "readiness", adjust: func(fixture *runtimeRecoveryFixture) func() {
			fixture.config.readiness = func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
				*fixture.events = append(*fixture.events, "ready")
				return CandidateReadinessResult{}, errors.New("private readiness")
			}
			return func() {}
		}, activationMustReject: true},
		{name: "state", adjust: func(fixture *runtimeRecoveryFixture) func() {
			original := fixture.config.transition.publisher.renameReplace
			fixture.config.transition.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
				if newName == filepath.Base(fixture.plan.Authority.Installation.ReleaseStateFile) {
					return unix.EIO
				}
				return original(oldDirectory, oldName, newDirectory, newName)
			}
			return func() { fixture.config.transition.publisher.renameReplace = original }
		}, activationMustReject: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRuntimeRecoveryFixture(t, setup.CandidatePhaseSwitched)
			restore := test.adjust(&fixture)
			if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); err == nil {
				t.Fatal("recovery unexpectedly succeeded")
			}
			assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
				return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched && state.Current != nil
			})
			if test.wantCandidateLink {
				assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.candidate.Revision))
			} else {
				assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.current.Revision))
			}
			if test.activationMustReject {
				manifest, err := readActivationManifest(fixture.plan, fixture.candidate.Revision)
				if err != nil {
					t.Fatal(err)
				}
				activation := newActivationFixture(t, fixture.plan, fixture.config.transition.publisher, manifest, fixture.candidate.OperationID)
				calls := 0
				if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.candidate.OperationID, activationInitializer(t, activation, &calls, nil), activation.config); !errors.Is(err, ErrConflict) || calls != 0 {
					t.Fatalf("activation against restored link = %v calls=%d", err, calls)
				}
			}
			restore()
			fixture.config = successfulRuntimeRecoveryConfig(fixture)
			if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); err != nil {
				t.Fatalf("recovery retry = %v", err)
			}
			assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool { return state.Candidate == nil && state.Current != nil })
		})
	}
}

func TestRecoverSwitchedReleaseRuntimePreflightRejectsBeforeServiceAction(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*runtimeRecoveryFixture)
	}{
		{name: "tree", mutate: func(fixture *runtimeRecoveryFixture) {
			if err := os.WriteFile(filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, fixture.current.Revision, releaseGallerydPath), []byte("tampered\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "link", mutate: func(fixture *runtimeRecoveryFixture) {
			if err := os.Remove(fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/private/wrong-release", fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRuntimeRecoveryFixture(t, setup.CandidatePhaseSwitched)
			test.mutate(&fixture)
			if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); !errors.Is(err, ErrConflict) {
				t.Fatalf("preflight error = %v", err)
			}
			if len(*fixture.events) != 0 {
				t.Fatalf("preflight ran lifecycle action: %#v", *fixture.events)
			}
		})
	}
}

func TestRecoverSwitchedReleaseRuntimeRejectsFirstInstallBeforeServiceAction(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	if _, err := switchPreparedReleaseWithConfig(context.Background(), fixture.plan, fixture.operationID, fixture.config.transition); err != nil {
		t.Fatal(err)
	}
	config := releaseRecoveryConfig{
		transition: fixture.config.transition,
		lifecycle:  recoveryLifecycleFake{events: fixture.events, fail: make(map[string]error)},
		qualify: func(context.Context, InitialPlan) error {
			*fixture.events = append(*fixture.events, "media")
			return nil
		},
		readiness: func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
			*fixture.events = append(*fixture.events, "ready")
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		},
	}
	if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("first-install recovery error = %v", err)
	}
	if len(*fixture.events) != 0 {
		t.Fatalf("first-install recovery ran actions: %#v", *fixture.events)
	}
}

func successfulRuntimeRecoveryConfig(fixture runtimeRecoveryFixture) releaseRecoveryConfig {
	config := fixture.config
	*fixture.events = nil
	config.lifecycle = recoveryLifecycleFake{events: fixture.events, fail: make(map[string]error)}
	config.qualify = func(context.Context, InitialPlan) error {
		*fixture.events = append(*fixture.events, "media")
		return nil
	}
	config.readiness = func(_ context.Context, _ InitialPlan, revision string) (CandidateReadinessResult, error) {
		*fixture.events = append(*fixture.events, "ready")
		if revision != fixture.current.Revision {
			return CandidateReadinessResult{}, errors.New("private wrong recovery revision")
		}
		return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
	}
	return config
}

func TestPendingRecoveryConvergesSelectedCPUPayloadBeforeLifecycle(t *testing.T) {
	for _, phase := range []setup.CandidatePhase{setup.CandidatePhaseSwitched, setup.CandidatePhaseForward, setup.CandidatePhaseReady} {
		for _, enabled := range []bool{false, true} {
			t.Run(string(phase)+map[bool]string{false: "-disabled", true: "-enabled"}[enabled], func(t *testing.T) {
				plan, transition, current, candidate := newTransitionUpdateFixtureWithSchemas(t, 45, 45, 45, 57)
				var tokenPath string
				if enabled {
					tokenPath = enableLocalAIRecoveryPlan(t, &plan, transition.publisher)
				}
				writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3, Current: current, Candidate: candidateToPhase(t, candidate, phase)})
				if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
					t.Fatal(err)
				}
				manifest, err := readActivationManifest(plan, candidate.Revision)
				if err != nil {
					t.Fatal(err)
				}
				activation := newActivationFixture(t, plan, transition.publisher, manifest, candidate.OperationID)
				present := false
				installs, verifications := 0, 0
				config := releaseRecoveryConfig{transition: transition, lifecycle: activation.config.lifecycle, qualify: activation.config.qualify, readiness: activation.config.readiness, activation: &activation.config,
					initializer: releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
						if enabled && !present {
							t.Fatal("database mutation preceded CPU convergence")
						}
						return ReleaseDatabaseResult{SchemaVersion: 57}, nil
					}),
					probe: releaseDatabaseProbeFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
						return ReleaseDatabaseResult{SchemaVersion: 57}, nil
					}),
					installLocalAI: func(context.Context) (InitialApplyStageStatus, error) {
						installs++
						present = true
						return InitialApplyStageCompleted, nil
					},
					verifyLocalAI: func(context.Context) error {
						verifications++
						if !present {
							return ErrUnavailable
						}
						return nil
					},
				}
				var before os.FileInfo
				if enabled {
					before, err = os.Stat(tokenPath)
					if err != nil {
						t.Fatal(err)
					}
				}
				result, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), plan, config)
				if err != nil || result.State != ReleaseTransitionStatusUpdated {
					t.Fatalf("pending CPU recovery=%#v %v", result, err)
				}
				want := 0
				if enabled {
					want = 1
				}
				if installs != want || verifications != want {
					t.Fatal("optional convergence/verification calls differed")
				}
				if enabled {
					assertRecoveryTokenPreserved(t, tokenPath, before)
				}
			})
		}
	}
}

func TestPendingRecoveryCPUFailureAndInvalidAuthorityDoNotReachLifecycle(t *testing.T) {
	for _, phase := range []setup.CandidatePhase{setup.CandidatePhaseSwitched, setup.CandidatePhaseForward, setup.CandidatePhaseReady} {
		t.Run(string(phase), func(t *testing.T) {
			fixture := newRuntimeRecoveryFixture(t, phase)
			tokenPath := enableLocalAIRecoveryPlan(t, &fixture.plan, fixture.config.transition.publisher)
			before, err := os.Stat(tokenPath)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			fixture.config.installLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
				calls++
				return InitialApplyStageNotApplicable, ErrUnavailable
			}
			fixture.config.verifyLocalAI = func(context.Context) error { t.Fatal("failed install reached verification"); return nil }
			if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("CPU failure=%v", err)
			}
			if calls != 1 || len(*fixture.events) != 0 {
				t.Fatal("CPU failure reached lifecycle")
			}
			assertRecoveryTokenPreserved(t, tokenPath, before)
			calls = 0
			if err := os.WriteFile(filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, fixture.current.Revision, releaseGallerydPath), []byte("tampered\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := recoverSwitchedReleaseWithRuntimeConfig(context.Background(), fixture.plan, fixture.config); err == nil || calls != 0 {
				t.Fatal("invalid signed tree reached CPU install")
			}
		})
	}
}
