//go:build linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

var activationTestNow = time.Date(2026, time.August, 12, 14, 0, 0, 0, time.UTC)

type activationLifecycleFake struct {
	events *[]string
	fail   map[string]error
}

func (fake activationLifecycleFake) StopInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("stop")
}

func (fake activationLifecycleFake) DaemonReloadInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("reload")
}

func (fake activationLifecycleFake) EnableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("enable")
}

func (fake activationLifecycleFake) StartInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("start")
}

func (fake activationLifecycleFake) call(stage string) (InitialBaselineServiceLifecycleResult, error) {
	*fake.events = append(*fake.events, stage)
	if err := fake.fail[stage]; err != nil {
		return InitialBaselineServiceLifecycleResult{}, err
	}
	return InitialBaselineServiceLifecycleResult{Status: InitialBaselineServiceLifecycleStatusCompleted}, nil
}

type activationFixture struct {
	plan        InitialPlan
	config      releaseActivationConfig
	manifest    setup.ReleaseManifest
	operationID string
	events      *[]string
	locks       *int
}

func newFirstActivationFixture(t *testing.T) activationFixture {
	t.Helper()
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	return newActivationFixture(t, plan, publisher, manifest, transitionFirstOperation)
}

func newActivationFixture(t *testing.T, plan InitialPlan, publisher releasePublisherConfig, manifest setup.ReleaseManifest, operationID string) activationFixture {
	t.Helper()
	events := make([]string, 0, 16)
	locks := 0
	acquire := publisher.acquireLock
	publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
		locks++
		return acquire(ctx)
	}
	config := releaseActivationConfig{
		publisher:  publisher,
		transition: newTransitionConfig(publisher),
		database:   releaseDatabaseConfig{publisher: publisher},
		lifecycle:  activationLifecycleFake{events: &events, fail: make(map[string]error)},
		qualify: func(context.Context, InitialPlan) error {
			events = append(events, "media")
			return nil
		},
		readiness: func(_ context.Context, _ InitialPlan, revision string) (CandidateReadinessResult, error) {
			events = append(events, "ready")
			if revision != manifest.Revision {
				t.Fatalf("readiness revision = %q", revision)
			}
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		},
		now: func() time.Time { return activationTestNow },
	}
	return activationFixture{plan: plan, config: config, manifest: manifest, operationID: operationID, events: &events, locks: &locks}
}

func activationInitializer(t *testing.T, fixture activationFixture, calls *int, fail error) ReleaseDatabaseInitializer {
	t.Helper()
	return releaseDatabaseInitializerFunc(func(_ context.Context, _ setup.InstallationDocument, candidate *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		*calls = *calls + 1
		*fixture.events = append(*fixture.events, "database")
		if candidate == nil || !policy.Valid() {
			t.Fatal("initializer did not receive the verified candidate and closed policy")
		}
		if fail != nil {
			return ReleaseDatabaseResult{}, fail
		}
		return ReleaseDatabaseResult{SchemaVersion: fixture.manifest.SchemaMin}, nil
	})
}

func TestActivateInitialCandidateFirstInstallOrdersOneLockAndAccepts(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	calls := 0
	result, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config)
	if err != nil {
		t.Fatalf("ActivateInitialCandidate() error = %v", err)
	}
	wantResult := CandidateActivationResult{
		Link: ReleaseTransitionStatusUpdated, Database: CandidateActivationStageCompleted, Media: CandidateActivationStageCompleted,
		Lifecycle: CandidateActivationStageCompleted, Readiness: CandidateActivationStageCompleted,
		ReadyState: ReleaseTransitionStatusUpdated, AcceptedState: ReleaseTransitionStatusUpdated,
	}
	if result != wantResult || calls != 1 || *fixture.locks != 1 {
		t.Fatalf("result=%#v calls=%d locks=%d", result, calls, *fixture.locks)
	}
	wantEvents := []string{"stop", "database", "media", "reload", "enable", "start", "ready", "media", "ready"}
	if !reflect.DeepEqual(*fixture.events, wantEvents) {
		t.Fatalf("events=%#v want=%#v", *fixture.events, wantEvents)
	}
	assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.manifest.Revision))
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Previous == nil && state.Current.Revision == fixture.manifest.Revision &&
			state.Current.OperationID == fixture.operationID && state.Current.AcceptedAt.Equal(activationTestNow)
	})
}

func TestActivateInitialCandidateUpdatePreservesPriorAcceptedRecord(t *testing.T) {
	plan, transition, current, candidate := newTransitionUpdateFixture(t)
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	manifest, err := readActivationManifest(plan, candidate.Revision)
	if err != nil {
		t.Fatal(err)
	}
	fixture := newActivationFixture(t, plan, transition.publisher, manifest, transitionSecondOperation)
	calls := 0
	if _, err := activateInitialCandidateWithConfig(context.Background(), plan, transitionSecondOperation, activationInitializer(t, fixture, &calls, nil), fixture.config); err != nil || calls != 1 {
		t.Fatalf("update activation err=%v calls=%d", err, calls)
	}
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Previous != nil && state.Current.Revision == candidate.Revision &&
			state.Previous.Revision == current.Revision && state.Previous.OperationID == current.OperationID
	})
}

func TestActivateInitialCandidatePersistsForwardBeforeQualificationFailure(t *testing.T) {
	plan, transition, current, candidate := newTransitionUpdateFixtureWithSchemas(t, 45, 45, 45, 57)
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	manifest, err := readActivationManifest(plan, candidate.Revision)
	if err != nil {
		t.Fatal(err)
	}
	fixture := newActivationFixture(t, plan, transition.publisher, manifest, candidate.OperationID)
	fixture.config.qualify = func(context.Context, InitialPlan) error {
		*fixture.events = append(*fixture.events, "media")
		return errors.New("private qualification failure")
	}
	initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		*fixture.events = append(*fixture.events, "database")
		return ReleaseDatabaseResult{SchemaVersion: 57}, nil
	})
	if _, err := activateInitialCandidateWithConfig(context.Background(), plan, candidate.OperationID, initializer, fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("forward qualification failure = %v", err)
	}
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseForward && state.Current != nil && state.Current.Revision == current.Revision
	})
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, candidate.Revision))
}

func TestActivateInitialCandidateReadyResumeSkipsStopAndDatabase(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	if _, err := switchPreparedReleaseWithConfig(context.Background(), fixture.plan, fixture.operationID, fixture.config.transition); err != nil {
		t.Fatal(err)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	ready, _, err := readyTransitionSuccessor(state)
	if err != nil {
		t.Fatal(err)
	}
	writeTransitionFixtureState(t, fixture.plan, ready)
	calls := 0
	result, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, errors.New("database must not run")), fixture.config)
	if err != nil || calls != 0 || result.Database != CandidateActivationStageNotApplicable || result.Link != ReleaseTransitionStatusUnchanged || result.ReadyState != ReleaseTransitionStatusUnchanged {
		t.Fatalf("ready resume result=%#v err=%v calls=%d", result, err, calls)
	}
	wantEvents := []string{"media", "reload", "enable", "start", "ready", "media", "ready"}
	if !reflect.DeepEqual(*fixture.events, wantEvents) {
		t.Fatalf("ready resume events=%#v want=%#v", *fixture.events, wantEvents)
	}
}

func TestActivateInitialCandidateFailuresRemainResumableWithoutRecovery(t *testing.T) {
	for _, test := range []struct {
		name       string
		fail       func(*activationFixture, *int)
		wantPhase  setup.CandidatePhase
		wantDBRuns int
	}{
		{name: "stop", fail: func(fixture *activationFixture, _ *int) {
			fixture.config.lifecycle = activationLifecycleFake{events: fixture.events, fail: map[string]error{"stop": errors.New("private stop")}}
		}, wantPhase: setup.CandidatePhaseSwitched, wantDBRuns: 0},
		{name: "database", fail: func(_ *activationFixture, fail *int) { *fail = 1 }, wantPhase: setup.CandidatePhaseSwitched, wantDBRuns: 1},
		{name: "media before lifecycle", fail: func(fixture *activationFixture, _ *int) {
			fixture.config.qualify = func(context.Context, InitialPlan) error {
				*fixture.events = append(*fixture.events, "media")
				return errors.New("private media")
			}
		}, wantPhase: setup.CandidatePhaseSwitched, wantDBRuns: 1},
		{name: "reload", fail: func(fixture *activationFixture, _ *int) {
			fixture.config.lifecycle = activationLifecycleFake{events: fixture.events, fail: map[string]error{"reload": errors.New("private reload")}}
		}, wantPhase: setup.CandidatePhaseSwitched, wantDBRuns: 1},
		{name: "readiness before ready", fail: func(fixture *activationFixture, _ *int) {
			fixture.config.readiness = func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
				*fixture.events = append(*fixture.events, "ready")
				return CandidateReadinessResult{}, errors.New("private readiness")
			}
		}, wantPhase: setup.CandidatePhaseSwitched, wantDBRuns: 1},
		{name: "second media gate", fail: func(fixture *activationFixture, _ *int) {
			count := 0
			fixture.config.qualify = func(context.Context, InitialPlan) error {
				count++
				*fixture.events = append(*fixture.events, "media")
				if count == 2 {
					return errors.New("private media")
				}
				return nil
			}
		}, wantPhase: setup.CandidatePhaseReady, wantDBRuns: 1},
		{name: "second readiness gate", fail: func(fixture *activationFixture, _ *int) {
			count := 0
			fixture.config.readiness = func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
				count++
				*fixture.events = append(*fixture.events, "ready")
				if count == 2 {
					return CandidateReadinessResult{}, errors.New("private readiness")
				}
				return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
			}
		}, wantPhase: setup.CandidatePhaseReady, wantDBRuns: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFirstActivationFixture(t)
			fail := 0
			test.fail(&fixture, &fail)
			calls := 0
			if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, failureFromCount(&fail)), fixture.config); err == nil {
				t.Fatal("activation unexpectedly succeeded")
			}
			assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
				return state.Candidate != nil && state.Candidate.Phase == test.wantPhase
			})
			if test.wantPhase == setup.CandidatePhaseSwitched {
				assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.manifest.Revision))
			}
			if calls != test.wantDBRuns {
				t.Fatalf("failed activation DB calls=%d want=%d", calls, test.wantDBRuns)
			}
			fixture.config = successfulActivationConfig(fixture)
			if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); err != nil {
				t.Fatalf("activation retry error = %v", err)
			}
			assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool { return state.Candidate == nil && state.Current != nil })
		})
	}
}

func TestActivateInitialCandidateRejectsWrongOperationAndAcceptedStateWithoutActions(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	calls := 0
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, transitionSecondOperation, activationInitializer(t, fixture, &calls, nil), fixture.config); !errors.Is(err, ErrConflict) || calls != 0 || len(*fixture.events) != 0 {
		t.Fatalf("wrong operation err=%v calls=%d events=%#v", err, calls, *fixture.events)
	}
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); err != nil {
		t.Fatal(err)
	}
	*fixture.events = nil
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); !errors.Is(err, ErrConflict) || len(*fixture.events) != 0 {
		t.Fatalf("accepted state err=%v events=%#v", err, *fixture.events)
	}
}

func TestActivateInitialCandidateRootGatePrecedesLockAndActions(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	fixture.config.publisher.requireRoot = true
	fixture.config.publisher.isRoot = func() bool { return false }
	calls := 0
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("non-root activation error = %v", err)
	}
	if *fixture.locks != 0 || calls != 0 || len(*fixture.events) != 0 {
		t.Fatalf("root gate acquired lock or ran actions: locks=%d calls=%d events=%#v", *fixture.locks, calls, *fixture.events)
	}
	assertCurrentLinkUntouched(t, fixture.plan)
}

func TestActivateInitialCandidateRejectsTreeAndTrustBeforeLinkOrServiceMutation(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*activationFixture)
	}{
		{name: "tree", mutate: func(fixture *activationFixture) {
			fixture.config.publisher.verifyTree = func(context.Context, string, []byte, []byte, setup.ReleaseManifest) bool { return false }
		}},
		{name: "empty injected trust", mutate: func(fixture *activationFixture) {
			fixture.config.publisher.trustKeys = map[string]ed25519.PublicKey{}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFirstActivationFixture(t)
			test.mutate(&fixture)
			calls := 0
			if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); !errors.Is(err, ErrConflict) {
				t.Fatalf("activation error = %v, want conflict", err)
			}
			if calls != 0 || len(*fixture.events) != 0 {
				t.Fatalf("preflight ran actions: calls=%d events=%#v", calls, *fixture.events)
			}
			assertCurrentLinkUntouched(t, fixture.plan)
			assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
				return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhasePrepared
			})
		})
	}
}

func TestActivateInitialCandidateRejectsSwitchedWrongLinkBeforeServiceActions(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	if _, err := switchPreparedReleaseWithConfig(context.Background(), fixture.plan, fixture.operationID, fixture.config.transition); err != nil {
		t.Fatal(err)
	}
	link := fixture.plan.Authority.Installation.CurrentReleaseLink
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/private/wrong-release", link); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong-link activation error = %v", err)
	}
	if calls != 0 || len(*fixture.events) != 0 {
		t.Fatalf("wrong link ran actions: calls=%d events=%#v", calls, *fixture.events)
	}
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched
	})
}

func TestActivateInitialCandidateRejectsIncompatibleDatabaseResult(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	initializer := releaseDatabaseInitializerFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		*fixture.events = append(*fixture.events, "database")
		return ReleaseDatabaseResult{SchemaVersion: fixture.manifest.SchemaMax + 1}, nil
	})
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, initializer, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("incompatible database result error = %v", err)
	}
	if !reflect.DeepEqual(*fixture.events, []string{"stop", "database"}) {
		t.Fatalf("incompatible database events=%#v", *fixture.events)
	}
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched
	})
}

func TestActivateInitialCandidateStatePersistenceFailureResumesFromReadyWithoutDatabase(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	originalRename := fixture.config.publisher.renameReplace
	stateRenames := 0
	fixture.config.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
		if newName == filepath.Base(fixture.plan.Authority.Installation.ReleaseStateFile) {
			stateRenames++
			if stateRenames == 3 { // prepared→switched, switched→ready, then ready→accepted.
				return unix.EIO
			}
		}
		return originalRename(oldDirectory, oldName, newDirectory, newName)
	}
	calls := 0
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("accepted-state persistence failure = %v", err)
	}
	if calls != 1 {
		t.Fatalf("database calls after failed acceptance = %d, want 1", calls)
	}
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseReady
	})
	assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.manifest.Revision))

	fixture.config.publisher.renameReplace = originalRename
	fixture.config = successfulActivationConfig(fixture)
	if _, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, errors.New("must not run")), fixture.config); err != nil {
		t.Fatalf("ready acceptance retry = %v", err)
	}
	if calls != 1 {
		t.Fatalf("database reran after ready resume: %d", calls)
	}
	for _, event := range *fixture.events {
		if event == "stop" || event == "database" {
			t.Fatalf("ready retry ran forbidden event %q: %#v", event, *fixture.events)
		}
	}
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool { return state.Candidate == nil && state.Current != nil })
}

func TestActivateInitialCandidateRepairsReadyStateDurabilityAmbiguity(t *testing.T) {
	fixture := newFirstActivationFixture(t)
	originalSync := fixture.config.publisher.syncDirectory
	stateParent := filepath.Dir(fixture.plan.Authority.Installation.ReleaseStateFile)
	stateSyncs := 0
	fixture.config.publisher.syncDirectory = func(fd int) error {
		if target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && target == stateParent {
			stateSyncs++
			if stateSyncs == 2 { // The switched→ready state parent fsync.
				return unix.EIO
			}
		}
		return originalSync(fd)
	}
	calls := 0
	result, err := activateInitialCandidateWithConfig(context.Background(), fixture.plan, fixture.operationID, activationInitializer(t, fixture, &calls, nil), fixture.config)
	if err != nil || result.ReadyState != ReleaseTransitionStatusUnchanged || result.AcceptedState != ReleaseTransitionStatusUpdated {
		t.Fatalf("durability-ambiguity result=%#v err=%v", result, err)
	}
	if stateSyncs < 4 { // includes the re-sync plus the later acceptance fsync.
		t.Fatalf("state parent fsync count = %d, want re-sync and acceptance", stateSyncs)
	}
	assertTransitionState(t, fixture.plan, func(state setup.ReleaseState) bool { return state.Candidate == nil && state.Current != nil })
}

func TestAcceptedCandidateTimeAndSuccessorsFailClosed(t *testing.T) {
	if _, ok := acceptedCandidateTime(nil); ok {
		t.Fatal("nil clock accepted")
	}
	if _, ok := acceptedCandidateTime(func() time.Time { return time.Time{} }); ok {
		t.Fatal("zero clock accepted")
	}
	if _, ok := acceptedCandidateTime(func() time.Time { return activationTestNow.In(time.FixedZone("other", 3600)) }); ok {
		t.Fatal("non-UTC clock accepted")
	}
	if got, ok := acceptedCandidateTime(func() time.Time { return activationTestNow }); !ok || !got.Equal(activationTestNow) {
		t.Fatalf("UTC clock = %v, %v", got, ok)
	}
	fixture := newFirstActivationFixture(t)
	state := readTransitionFixtureState(t, fixture.plan)
	if _, _, err := readyTransitionSuccessor(state); !errors.Is(err, ErrConflict) {
		t.Fatalf("prepared -> ready error=%v", err)
	}
	if _, _, err := acceptedTransitionSuccessor(state, activationTestNow); !errors.Is(err, ErrConflict) {
		t.Fatalf("prepared accept error=%v", err)
	}
}

func successfulActivationConfig(fixture activationFixture) releaseActivationConfig {
	config := fixture.config
	*fixture.events = nil
	config.lifecycle = activationLifecycleFake{events: fixture.events, fail: make(map[string]error)}
	config.qualify = func(context.Context, InitialPlan) error {
		*fixture.events = append(*fixture.events, "media")
		return nil
	}
	config.readiness = func(_ context.Context, _ InitialPlan, _ string) (CandidateReadinessResult, error) {
		*fixture.events = append(*fixture.events, "ready")
		return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
	}
	return config
}

func failureFromCount(count *int) error {
	if count != nil && *count != 0 {
		return errors.New("private database")
	}
	return nil
}

func readActivationManifest(plan InitialPlan, revision string) (setup.ReleaseManifest, error) {
	bytes, err := os.ReadFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, revision, setup.ReleaseManifestFilename))
	if err != nil {
		return setup.ReleaseManifest{}, err
	}
	return setup.ParseReleaseManifest(bytes)
}
