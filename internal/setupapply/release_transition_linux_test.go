//go:build linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/releasetrust"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	transitionFirstOperation  = "22222222-2222-4222-8222-222222222222"
	transitionSecondOperation = "33333333-3333-4333-8333-333333333333"
)

func TestSwitchPreparedReleaseFirstInstallAndIdempotent(t *testing.T) {
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)

	result, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config)
	if err != nil {
		t.Fatalf("switch first install: %v", err)
	}
	if result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("first result = %#v", result)
	}
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, manifest.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched && state.Current == nil
	})

	result, err = switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config)
	if err != nil {
		t.Fatalf("switch rerun: %v", err)
	}
	if result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUnchanged}) {
		t.Fatalf("rerun result = %#v", result)
	}
}

func TestSwitchPreparedReleaseAcceptsAbsoluteOldLinkAndRecovers(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	if err := os.Symlink(filepath.Join(document.ReleaseRoot, current.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	state := readTransitionFixtureState(t, plan)
	if err := verifyTransitionStateTrees(context.Background(), plan, state, config); err != nil {
		t.Fatalf("fixture tree verification: %v", err)
	}
	oldTarget, candidateTarget, err := transitionTargets(document, state.Current, state.Candidate)
	if err != nil {
		t.Fatalf("fixture targets: %v", err)
	}
	parent, name, err := openTransitionLinkParent(document.CurrentReleaseLink, config)
	if err != nil {
		t.Fatalf("fixture link parent: %v", err)
	}
	link, err := observeTransitionLink(parent, name, config.publisher.root)
	_ = unix.Close(parent)
	if err != nil || !transitionTargetMatches(link.target, oldTarget, filepath.Join(document.ReleaseRoot, current.Revision), candidateTarget, filepath.Join(document.ReleaseRoot, candidate.Revision)) {
		t.Fatalf("fixture link: %#v %v old=%q candidate=%q", link, err, oldTarget, candidateTarget)
	}

	result, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionSecondOperation, config)
	if err != nil {
		t.Fatalf("switch update: %v", err)
	}
	if result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("switch result = %#v", result)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, candidate.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Current != nil && state.Current.Revision == current.Revision && state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched
	})

	result, err = recoverSwitchedReleaseWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("recover switched: %v", err)
	}
	if result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("recovery result = %#v", result)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, current.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Current != nil && state.Current.Revision == current.Revision && state.Candidate == nil
	})
}

func TestRecoverSwitchedReleaseAcceptsAlreadyRestoredLink(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseSwitched)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}

	result, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config)
	if err != nil {
		t.Fatalf("recover already restored: %v", err)
	}
	if result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("recovery result = %#v", result)
	}
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == current.Revision
	})
}

func TestRecoverSwitchedReleaseHandlesReadyCandidate(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseReady)})
	candidateTarget := transitionRelativeTarget(t, plan, candidate.Revision)
	if err := os.Symlink(candidateTarget, document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	result, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("recover ready = %#v, %v", result, err)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, current.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == current.Revision
	})
}

func TestRecoverSwitchedReleaseResumesAfterStateCASFailure(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseSwitched)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	originalRename := config.publisher.renameReplace
	config.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
		if newName == filepath.Base(document.ReleaseStateFile) {
			return unix.EIO
		}
		return originalRename(oldDirectory, oldName, newDirectory, newName)
	}
	if _, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("recovery state CAS failure = %v", err)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, current.Revision))
	config.publisher.renameReplace = originalRename
	result, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("recovery CAS resume = %#v, %v", result, err)
	}
}

func TestRecoverSwitchedReleaseResumesAfterLinkParentSyncFailure(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseSwitched)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	originalSync := config.publisher.syncDirectory
	failed := false
	linkParent := filepath.Dir(document.CurrentReleaseLink)
	config.publisher.syncDirectory = func(fd int) error {
		if target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && target == linkParent && !failed {
			failed = true
			return unix.EIO
		}
		return originalSync(fd)
	}
	if _, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("recovery link parent sync failure = %v", err)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, current.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched
	})
	config.publisher.syncDirectory = originalSync
	result, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("recovery link parent sync resume = %#v, %v", result, err)
	}
}

func TestRecoverSwitchedReleaseRepairsStateDurabilityAmbiguity(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
		Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseSwitched)})
	if err := os.Symlink(transitionRelativeTarget(t, plan, candidate.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	originalSync := config.publisher.syncDirectory
	stateSyncs := 0
	stateParent := filepath.Dir(document.ReleaseStateFile)
	config.publisher.syncDirectory = func(fd int) error {
		if target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && target == stateParent {
			stateSyncs++
			if stateSyncs == 1 {
				return unix.EIO
			}
		}
		return originalSync(fd)
	}
	result, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUnchanged}) {
		t.Fatalf("recovery state ambiguity repair = %#v, %v", result, err)
	}
	if stateSyncs < 2 {
		t.Fatalf("state durability retry syncs = %d, want at least 2", stateSyncs)
	}
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate == nil && state.Current != nil && state.Current.Revision == current.Revision
	})
}

func TestSwitchPreparedReleaseResumesAfterStateCASFailure(t *testing.T) {
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	originalRename := config.publisher.renameReplace
	config.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
		if newName == filepath.Base(plan.Authority.Installation.ReleaseStateFile) {
			return unix.EIO
		}
		return originalRename(oldDirectory, oldName, newDirectory, newName)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("switch CAS failure = %v", err)
	}
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, manifest.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhasePrepared
	})

	config.publisher.renameReplace = originalRename
	result, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config)
	if err != nil {
		t.Fatalf("switch CAS resume: %v", err)
	}
	if result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("resume result = %#v", result)
	}
}

func TestSwitchPreparedReleaseResumesAfterLinkParentSyncFailure(t *testing.T) {
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	originalSync := config.publisher.syncDirectory
	failed := false
	linkParent := filepath.Dir(plan.Authority.Installation.CurrentReleaseLink)
	config.publisher.syncDirectory = func(fd int) error {
		if target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && target == linkParent && !failed {
			failed = true
			return unix.EIO
		}
		return originalSync(fd)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("link parent sync failure = %v", err)
	}
	assertTransitionLink(t, plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, plan, manifest.Revision))
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhasePrepared
	})
	config.publisher.syncDirectory = originalSync
	result, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUnchanged, State: ReleaseTransitionStatusUpdated}) {
		t.Fatalf("link parent sync resume = %#v, %v", result, err)
	}
}

func TestSwitchPreparedReleaseRepairsStateDurabilityAmbiguity(t *testing.T) {
	plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	originalSync := config.publisher.syncDirectory
	failed := false
	stateParent := filepath.Dir(plan.Authority.Installation.ReleaseStateFile)
	config.publisher.syncDirectory = func(fd int) error {
		if target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && target == stateParent && !failed {
			failed = true
			return unix.EIO
		}
		return originalSync(fd)
	}
	result, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config)
	if err != nil || result != (ReleaseTransitionResult{Link: ReleaseTransitionStatusUpdated, State: ReleaseTransitionStatusUnchanged}) {
		t.Fatalf("state ambiguity repair = %#v, %v", result, err)
	}
	if !failed {
		t.Fatal("state-parent fsync was not exercised")
	}
	assertTransitionState(t, plan, func(state setup.ReleaseState) bool {
		return state.Candidate != nil && state.Candidate.Phase == setup.CandidatePhaseSwitched
	})
}

func TestSwitchPreparedReleasePreflightFailureDoesNotChangeLink(t *testing.T) {
	plan, config, current, candidate := newTransitionUpdateFixture(t)
	document := plan.Authority.Installation
	oldTarget := transitionRelativeTarget(t, plan, current.Revision)
	if err := os.Symlink(oldTarget, document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(document.ReleaseRoot, candidate.Revision, releaseGallerydPath), []byte("tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionSecondOperation, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("tampered switch error = %v", err)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, oldTarget)
}

func TestSwitchPreparedReleaseRejectsWrongOperationAndUnsafeLinkParent(t *testing.T) {
	t.Run("operation", func(t *testing.T) {
		plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
		config := newTransitionConfig(publisher)
		publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
		before := readTransitionFixtureState(t, plan)
		if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionSecondOperation, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("wrong operation error = %v", err)
		}
		after := readTransitionFixtureState(t, plan)
		if after.Digest != before.Digest || after.Generation != before.Generation {
			t.Fatal("wrong operation mutated state")
		}
	})
	t.Run("link parent", func(t *testing.T) {
		plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
		config := newTransitionConfig(publisher)
		publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
		parent := filepath.Dir(plan.Authority.Installation.CurrentReleaseLink)
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("unsafe parent error = %v", err)
		}
	})
}

func TestSwitchPreparedReleaseRejectsBadSignatureAndUnknownTrustWithoutMutation(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(t *testing.T, plan InitialPlan, config *releaseTransitionConfig)
	}{
		{name: "signature", adjust: func(t *testing.T, plan InitialPlan, _ *releaseTransitionConfig) {
			t.Helper()
			state := readTransitionFixtureState(t, plan)
			if err := os.WriteFile(filepath.Join(plan.Authority.Installation.ReleaseRoot, state.Candidate.Revision, setup.ReleaseManifestSignatureFilename), make([]byte, ed25519.SignatureSize), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unknown trust", adjust: func(_ *testing.T, _ InitialPlan, config *releaseTransitionConfig) {
			config.publisher.trustKeys = map[string]ed25519.PublicKey{}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
			config := newTransitionConfig(publisher)
			publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
			before := readTransitionFixtureState(t, plan)
			test.adjust(t, plan, &config)
			if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrConflict) {
				t.Fatalf("preflight error = %v", err)
			}
			if after := readTransitionFixtureState(t, plan); after.Digest != before.Digest || after.Generation != before.Generation {
				t.Fatalf("preflight changed state: %#v", after)
			}
			if _, err := os.Lstat(plan.Authority.Installation.CurrentReleaseLink); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preflight created current link: %v", err)
			}
		})
	}
}

func TestReleaseTransitionRejectsUnexpectedLinkAndRecoveryWithoutCurrent(t *testing.T) {
	t.Run("regular current", func(t *testing.T) {
		plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
		config := newTransitionConfig(publisher)
		publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
		if err := os.WriteFile(plan.Authority.Installation.CurrentReleaseLink, []byte("not a link"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("regular current error = %v", err)
		}
	})
	t.Run("unexpected symlink", func(t *testing.T) {
		plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
		config := newTransitionConfig(publisher)
		publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
		if err := os.Symlink("unexpected", plan.Authority.Installation.CurrentReleaseLink); err != nil {
			t.Fatal(err)
		}
		if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("unexpected symlink error = %v", err)
		}
	})
	t.Run("first install recovery", func(t *testing.T) {
		plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
		config := newTransitionConfig(publisher)
		publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
		state := readTransitionFixtureState(t, plan)
		writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: state.Generation + 1,
			Candidate: candidateToPhase(t, state.Candidate, setup.CandidatePhaseSwitched)})
		if _, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("first install recovery error = %v", err)
		}
	})
}

func TestRecoverSwitchedReleaseRejectsPreparedAndTamperedAcceptedTree(t *testing.T) {
	t.Run("prepared", func(t *testing.T) {
		plan, config, current, _ := newTransitionUpdateFixture(t)
		document := plan.Authority.Installation
		if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), document.CurrentReleaseLink); err != nil {
			t.Fatal(err)
		}
		if _, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("prepared recovery error = %v", err)
		}
	})
	t.Run("accepted tree", func(t *testing.T) {
		plan, config, current, candidate := newTransitionUpdateFixture(t)
		document := plan.Authority.Installation
		writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 3,
			Current: current, Candidate: candidateToPhase(t, candidate, setup.CandidatePhaseSwitched)})
		candidateTarget := transitionRelativeTarget(t, plan, candidate.Revision)
		if err := os.Symlink(candidateTarget, document.CurrentReleaseLink); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(document.ReleaseRoot, current.Revision, releaseGallerydPath), []byte("bad current\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := recoverSwitchedReleaseWithConfig(context.Background(), plan, config); !errors.Is(err, ErrConflict) {
			t.Fatalf("tampered current recovery error = %v", err)
		}
		assertTransitionLink(t, document.CurrentReleaseLink, candidateTarget)
	})
}

func TestReleaseTransitionCleansOnlyExactOperationTemps(t *testing.T) {
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	parent := filepath.Dir(plan.Authority.Installation.CurrentReleaseLink)
	expected := transitionRelativeTarget(t, plan, manifest.Revision)
	known := transitionTempPrefix(transitionFirstOperation) + "crashed"
	foreign := transitionTempPrefix(transitionSecondOperation) + "foreign"
	if err := os.Symlink(expected, filepath.Join(parent, known)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(expected, filepath.Join(parent, foreign)); err != nil {
		t.Fatal(err)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); err != nil {
		t.Fatalf("switch after known temp: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(parent, known)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("known temporary remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(parent, foreign)); err != nil {
		t.Fatalf("foreign temporary changed: %v", err)
	}
}

func TestReleaseTransitionRejectsUnsafeOperationTemp(t *testing.T) {
	plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	temporary := filepath.Join(filepath.Dir(plan.Authority.Installation.CurrentReleaseLink), transitionTempPrefix(transitionFirstOperation)+"unsafe")
	if err := os.WriteFile(temporary, []byte("not a link"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unsafe temporary error = %v", err)
	}
	if _, err := os.Lstat(temporary); err != nil {
		t.Fatalf("unsafe temporary was deleted: %v", err)
	}
}

func TestReleaseTransitionRejectsWrongTargetOperationTemp(t *testing.T) {
	plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
	config := newTransitionConfig(publisher)
	publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
	temporary := filepath.Join(filepath.Dir(plan.Authority.Installation.CurrentReleaseLink), transitionTempPrefix(transitionFirstOperation)+"wrong-target")
	if err := os.Symlink("wrong-target", temporary); err != nil {
		t.Fatal(err)
	}
	if _, err := switchPreparedReleaseWithConfig(context.Background(), plan, transitionFirstOperation, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong target temporary error = %v", err)
	}
	if _, err := os.Lstat(temporary); err != nil {
		t.Fatalf("wrong target temporary was deleted: %v", err)
	}
}

func TestReleaseTransitionGuardsRootAndContext(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*releaseTransitionConfig) context.Context
	}{
		{name: "root", adjust: func(config *releaseTransitionConfig) context.Context {
			config.publisher.requireRoot = true
			config.publisher.isRoot = func() bool { return false }
			return context.Background()
		}},
		{name: "context", adjust: func(_ *releaseTransitionConfig) context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, publisher, bundle, _, _ := newReleasePublisherFixture(t)
			config := newTransitionConfig(publisher)
			publishFixtureRelease(t, plan, publisher, bundle, transitionFirstOperation)
			before, err := setup.MarshalReleaseState(readTransitionFixtureState(t, plan))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := switchPreparedReleaseWithConfig(test.adjust(&config), plan, transitionFirstOperation, config); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("gate error = %v", err)
			}
			after, err := setup.MarshalReleaseState(readTransitionFixtureState(t, plan))
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatalf("gate mutated state")
			}
		})
	}
}

func TestProductionReleaseTransitionUsesFixedOfficialTrustMap(t *testing.T) {
	config := productionReleaseTransitionConfig()
	if !config.publisher.production || !config.publisher.requireRoot || !reflect.DeepEqual(config.publisher.trustKeys, releasetrust.OfficialPublicKeys()) {
		t.Fatalf("production transition trust/root boundary is not closed")
	}
}

func newTransitionUpdateFixture(t *testing.T) (InitialPlan, releaseTransitionConfig, *setup.ReleaseRecord, *setup.CandidateRelease) {
	return newTransitionUpdateFixtureWithSchemas(t, 1, 1, 1, 1)
}

func newTransitionUpdateFixtureWithSchemas(t *testing.T, currentMinimum, currentMaximum, candidateMinimum, candidateMaximum uint32) (InitialPlan, releaseTransitionConfig, *setup.ReleaseRecord, *setup.CandidateRelease) {
	t.Helper()
	plan, publisher, _, _, _ := newReleasePublisherFixture(t)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publisher.trustKeys = map[string]ed25519.PublicKey{plan.Authority.Installation.ReleaseTrustKeyID: public}
	currentManifest, currentBundle := transitionBundleWithSchema(t, plan, private, strings.Repeat("b", 40), currentMinimum, currentMaximum)
	candidateManifest, candidateBundle := transitionBundleWithSchema(t, plan, private, strings.Repeat("c", 40), candidateMinimum, candidateMaximum)
	publishFixtureRelease(t, plan, publisher, currentBundle, transitionFirstOperation)
	currentDigest, err := setup.ReleaseManifestDigest(currentManifest)
	if err != nil {
		t.Fatal(err)
	}
	current := &setup.ReleaseRecord{Revision: currentManifest.Revision, ManifestSHA256: currentDigest, SchemaMin: currentManifest.SchemaMin, SchemaMax: currentManifest.SchemaMax,
		AcceptedAt: time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC), OperationID: transitionFirstOperation}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1, Current: current})
	publishFixtureRelease(t, plan, publisher, candidateBundle, transitionSecondOperation)
	state := readTransitionFixtureState(t, plan)
	if state.Candidate == nil || state.Candidate.Revision != candidateManifest.Revision {
		t.Fatalf("candidate fixture state = %#v", state)
	}
	return plan, newTransitionConfig(publisher), current, state.Candidate
}

func newTransitionConfig(publisher releasePublisherConfig) releaseTransitionConfig {
	serial := 0
	return releaseTransitionConfig{
		publisher: publisher,
		temporaryName: func(operation string) (string, error) {
			serial++
			return transitionTempPrefix(operation) + "test-" + hex.EncodeToString([]byte{byte(serial)}), nil
		},
		createSymlink: unix.Symlinkat,
	}
}

func transitionBundle(t *testing.T, plan InitialPlan, private ed25519.PrivateKey, revision string) (setup.ReleaseManifest, string) {
	return transitionBundleWithSchema(t, plan, private, revision, 1, 1)
}

func transitionBundleWithSchema(t *testing.T, plan InitialPlan, private ed25519.PrivateKey, revision string, schemaMin, schemaMax uint32) (setup.ReleaseManifest, string) {
	return transitionBundleWithSchemaAndIdentity(t, plan, private, revision, schemaMin, schemaMax, runtimecontract.MediaStackIdentity)
}

func transitionBundleWithSchemaAndIdentity(t *testing.T, plan InitialPlan, private ed25519.PrivateKey, revision string, schemaMin, schemaMax uint32, identity string) (setup.ReleaseManifest, string) {
	t.Helper()
	galleryd := []byte("gallery " + revision + "\n")
	index := []byte("<!doctype html>" + revision + "\n")
	files := []struct {
		path string
		data []byte
		mode uint32
	}{
		{releaseGallerydPath, galleryd, 0o755},
		{"scripts/build-media-stack.sh", []byte("#!/bin/bash\nexit 0\n"), 0o755},
		{"scripts/carlina-vips", []byte("#!/bin/bash\nexit 0\n"), 0o755},
		{"scripts/carlina-vipsheader", []byte("#!/bin/bash\nexit 0\n"), 0o755},
		{"scripts/libraw-capabilities.cpp", []byte("int main() { return 0; }\n"), 0o644},
		{"scripts/vipsheader-fields.c", []byte("int main() { return 0; }\n"), 0o644},
		{releaseWebIndexPath, index, 0o644},
	}
	entries := make([]setup.ReleaseFileEntry, 0, len(files))
	for _, file := range files {
		entries = append(entries, setup.ReleaseFileEntry{Path: file.path, Mode: file.mode, Length: int64(len(file.data)), SHA256: transitionDigest(file.data)})
	}
	sort.Slice(entries, func(first, second int) bool { return entries[first].Path < entries[second].Path })
	manifest, err := setup.SealReleaseManifest(setup.ReleaseManifest{Version: setup.ReleaseManifestVersion, KeyID: plan.Authority.Installation.ReleaseTrustKeyID,
		Revision: revision, SchemaMin: schemaMin, SchemaMax: schemaMax, MediaStackIdentity: identity, RuntimeContract: setup.ReleaseRuntimeContractV5,
		Files: entries})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(filepath.Dir(plan.Authority.Installation.ReleaseRoot), "bundle-"+revision)
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range append([]struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{setup.ReleaseManifestFilename, encoded, 0o644},
		{setup.ReleaseManifestSignatureFilename, ed25519.Sign(private, encoded), 0o644},
	}, transitionBundleFiles(files)...) {
		path := filepath.Join(bundle, filepath.FromSlash(file.path))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, file.data, file.mode); err != nil {
			t.Fatal(err)
		}
	}
	return manifest, bundle
}

func transitionBundleFiles(files []struct {
	path string
	data []byte
	mode uint32
}) []struct {
	path string
	data []byte
	mode os.FileMode
} {
	result := make([]struct {
		path string
		data []byte
		mode os.FileMode
	}, 0, len(files))
	for _, file := range files {
		result = append(result, struct {
			path string
			data []byte
			mode os.FileMode
		}{path: file.path, data: file.data, mode: os.FileMode(file.mode)})
	}
	return result
}

func transitionDigest(contents []byte) string {
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:])
}

func candidateToPhase(t *testing.T, candidate *setup.CandidateRelease, phase setup.CandidatePhase) *setup.CandidateRelease {
	t.Helper()
	if candidate == nil {
		t.Fatal("nil candidate")
	}
	copy := *candidate
	copy.Phase = phase
	return &copy
}

func writeTransitionFixtureState(t *testing.T, plan InitialPlan, state setup.ReleaseState) {
	t.Helper()
	sealed, err := setup.SealReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan.Authority.Installation.ReleaseStateFile, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readTransitionFixtureState(t *testing.T, plan InitialPlan) setup.ReleaseState {
	t.Helper()
	encoded, err := os.ReadFile(plan.Authority.Installation.ReleaseStateFile)
	if err != nil {
		t.Fatal(err)
	}
	state, err := setup.ParseReleaseState(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func assertTransitionState(t *testing.T, plan InitialPlan, predicate func(setup.ReleaseState) bool) {
	t.Helper()
	if state := readTransitionFixtureState(t, plan); !predicate(state) {
		t.Fatalf("unexpected state %#v", state)
	}
}

func transitionRelativeTarget(t *testing.T, plan InitialPlan, revision string) string {
	t.Helper()
	target, err := canonicalTransitionTarget(plan.Authority.Installation, revision)
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func assertTransitionLink(t *testing.T, link, want string) {
	t.Helper()
	got, err := os.Readlink(link)
	if err != nil || got != want {
		t.Fatalf("current link target=%q err=%v want=%q", got, err, want)
	}
}
