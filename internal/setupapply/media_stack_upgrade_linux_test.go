//go:build linux

package setupapply

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

func TestMediaStackUpgradeMarkerIsDeterministicAndBound(t *testing.T) {
	plan, publisher, _, manifest, _ := newReleasePublisherFixture(t)
	digest := mustPublishDigest(t, manifest)
	marker, err := prepareMediaStackUpgradeMarker(plan, transitionSecondOperation, manifest, digest, testMediaStackUpgradePredecessorEvidence())
	if err != nil {
		t.Fatal(err)
	}
	again, err := prepareMediaStackUpgradeMarker(plan, transitionSecondOperation, manifest, digest, testMediaStackUpgradePredecessorEvidence())
	if err != nil {
		t.Fatal(err)
	}
	if marker != again || marker.PredecessorIdentity != mediaStackPredecessorIdentity || marker.CurrentIdentity != runtimecontract.MediaStackIdentity ||
		marker.Phase != mediaStackUpgradePrepared || marker.PredecessorQuarantine == marker.FailedNewQuarantine {
		t.Fatalf("marker = %#v", marker)
	}
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, nil, marker, publisher); err != nil {
		t.Fatal(err)
	}
	loaded, exists, err := loadMediaStackUpgradeMarker(plan, publisher)
	if err != nil || !exists || loaded != marker {
		t.Fatalf("load = %#v/%v/%v", loaded, exists, err)
	}
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, nil, marker, publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate create error = %v", err)
	}
	next, err := mediaStackUpgradeNext(marker, mediaStackUpgradeServicesStopped)
	if err != nil {
		t.Fatal(err)
	}
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, &marker, next, publisher); err != nil {
		t.Fatal(err)
	}
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, &marker, next, publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale CAS error = %v", err)
	}
}

func TestMediaStackUpgradeMarkerRejectsAdversarialFieldsAndNoFollow(t *testing.T) {
	plan, publisher, _, manifest, _ := newReleasePublisherFixture(t)
	digest := mustPublishDigest(t, manifest)
	marker, err := prepareMediaStackUpgradeMarker(plan, transitionSecondOperation, manifest, digest, testMediaStackUpgradePredecessorEvidence())
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*mediaStackUpgradeMarker){
		func(value *mediaStackUpgradeMarker) { value.PredecessorIdentity = runtimecontract.MediaStackIdentity },
		func(value *mediaStackUpgradeMarker) { value.CurrentIdentity = mediaStackPredecessorIdentity },
		func(value *mediaStackUpgradeMarker) { value.PredecessorQuarantine = "../elsewhere" },
		func(value *mediaStackUpgradeMarker) { value.FailedNewQuarantine = value.PredecessorQuarantine },
		func(value *mediaStackUpgradeMarker) { value.Candidate.Digest = "not-a-digest" },
		func(value *mediaStackUpgradeMarker) { value.Phase = "unbounded" },
	} {
		bad := marker
		mutate(&bad)
		if err := validateMediaStackUpgradeMarker(plan, bad); !errors.Is(err, ErrConflict) {
			t.Fatalf("validate bad marker error = %v marker=%#v", err, bad)
		}
	}
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, nil, marker, publisher); err != nil {
		t.Fatal(err)
	}
	foreignOwner := publisher
	foreignOwner.root.uid++
	if _, _, err := loadMediaStackUpgradeMarker(plan, foreignOwner); !errors.Is(err, ErrConflict) && !errors.Is(err, ErrUnsafe) {
		t.Fatalf("wrong-owner marker error = %v", err)
	}
	if err := os.Chmod(mediaStackUpgradeMarkerPath(plan), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMediaStackUpgradeMarker(plan, publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong-mode marker error = %v", err)
	}
	if err := os.Chmod(mediaStackUpgradeMarkerPath(plan), publishStateMode); err != nil {
		t.Fatal(err)
	}
	encoded, err := marshalMediaStackUpgradeMarker(marker)
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded[:len(encoded)-1], []byte(`,"unexpected":true}`)...)
	if err := os.WriteFile(mediaStackUpgradeMarkerPath(plan), encoded, publishStateMode); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMediaStackUpgradeMarker(plan, publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("unknown-field marker error = %v", err)
	}
	if err := os.Remove(mediaStackUpgradeMarkerPath(plan)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Authority.Installation.RecoveryDirectory, "other"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", mediaStackUpgradeMarkerPath(plan)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadMediaStackUpgradeMarker(plan, publisher); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("symlink marker error = %v", err)
	}
}

func TestExactPredecessorPayloadValidatorCannotReplaceNormalAdmission(t *testing.T) {
	plan := releaseContractPlan(t)
	manifest := releaseContractManifest(t, plan)
	manifest.MediaStackIdentity = mediaStackPredecessorIdentity
	if err := validateExactMediaStackPredecessorPayload(plan, manifest); err != nil {
		t.Fatalf("exact predecessor validation error = %v", err)
	}
	if err := ValidateReleaseRuntimePayloadManifest(plan, manifest); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("normal admission accepted predecessor: %v", err)
	}
}

func TestMediaStackUpgradeTopologyUsesOnlyCanonicalSiblingRenames(t *testing.T) {
	plan, publisher, _, manifest, _ := newReleasePublisherFixture(t)
	digest := mustPublishDigest(t, manifest)
	marker, err := prepareMediaStackUpgradeMarker(plan, transitionSecondOperation, manifest, digest, testMediaStackUpgradePredecessorEvidence())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(plan.Authority.Installation.MediaStackRoot)
	if err := os.MkdirAll(parent, publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(plan.Authority.Installation.MediaStackRoot, publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	materializeMediaStackUpgradePredecessorReceipt(t, plan.Authority.Installation.MediaStackRoot)
	config := mediaStackUpgradeConfig{publisher: publisher}
	if err := verifyMediaStackUpgradeRootTopology(plan, config, plan.Authority.Installation.MediaStackRoot); err != nil {
		t.Fatalf("canonical topology = %v", err)
	}
	if err := renameMediaStackUpgradeRoot(plan, config, filepath.Base(plan.Authority.Installation.MediaStackRoot), marker.PredecessorQuarantine); err != nil {
		t.Fatal(err)
	}
	if err := verifyMediaStackUpgradeRootAbsent(plan, config); err != nil {
		t.Fatalf("canonical absent after quarantine = %v", err)
	}
	quarantine := mediaStackUpgradeSiblingPath(plan, marker.PredecessorQuarantine)
	if err := verifyMediaStackUpgradeRootTopology(plan, config, quarantine); err != nil {
		t.Fatalf("quarantine topology = %v", err)
	}
	if err := renameMediaStackUpgradeRoot(plan, config, marker.PredecessorQuarantine, filepath.Base(plan.Authority.Installation.MediaStackRoot)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", quarantine); err != nil {
		t.Fatal(err)
	}
	if err := verifyMediaStackUpgradeRootTopology(plan, config, quarantine); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("quarantine symlink error = %v", err)
	}
}

func TestIncompleteMediaStackUpgradeFencesIndependentMutation(t *testing.T) {
	plan, publisher, _, manifest, _ := newReleasePublisherFixture(t)
	marker, err := prepareMediaStackUpgradeMarker(plan, transitionSecondOperation, manifest, mustPublishDigest(t, manifest), testMediaStackUpgradePredecessorEvidence())
	if err != nil {
		t.Fatal(err)
	}
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, nil, marker, publisher); err != nil {
		t.Fatal(err)
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("prepared marker fence = %v", err)
	}
	retained, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeRetainedOld)
	if err := persistMediaStackUpgradeMarker(context.Background(), plan, &marker, retained, publisher); err != nil {
		t.Fatal(err)
	}
	if err := rejectIncompleteMediaStackUpgradeLocked(plan, publisher); err != nil {
		t.Fatalf("terminal marker fence = %v", err)
	}
}

func TestCandidateAwareMediaStackUpgradeQuarantinesAndResumesExactTopology(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	result, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if err != nil || result.Status != StatusCreated {
		t.Fatalf("first migration result/error = %#v/%v", result, err)
	}
	marker, exists, err := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if err != nil || !exists || marker.Phase != mediaStackUpgradeRuntimeConverged {
		t.Fatalf("marker after migration = %#v/%v/%v", marker, exists, err)
	}
	if _, err := os.Stat(mediaStackUpgradeSiblingPath(fixture.plan, marker.PredecessorQuarantine)); err != nil {
		t.Fatalf("predecessor was not retained: %v", err)
	}
	if _, err := os.Stat(fixture.plan.Authority.Installation.MediaStackRoot); err != nil {
		t.Fatalf("canonical candidate root missing: %v", err)
	}
	if got := *fixture.events; len(got) != 1 || got[0] != "stop" {
		t.Fatalf("lifecycle events = %#v, want [stop]", got)
	}
	if err := verifyMediaStackUpgradeRuntime(fixture.plan, fixture.config, false); err != nil {
		t.Fatalf("candidate runtime after migration: %v", err)
	}
	// A rerun before release activation does not invoke the builder again and
	// instead proves the sealed canonical runtime/root topology.
	result, err = convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if err != nil || result.Status != StatusUnchanged || fixture.runner.runCalls != 1 {
		t.Fatalf("resume result/error/builds = %#v/%v/%d", result, err, fixture.runner.runCalls)
	}
}

func TestCandidateAwareMediaStackUpgradeNeverRedirectsFixedRootPredecessorVerifier(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	fixture.runner.verifyFn = func(_ context.Context, request mediaStackRunRequest) {
		if request.Root != fixture.plan.Authority.Installation.MediaStackRoot {
			t.Fatalf("fixed-root verifier was redirected to %q", request.Root)
		}
	}
	result, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if err != nil || result.Status != StatusCreated {
		t.Fatalf("migration result/error = %#v/%v", result, err)
	}
	// A second convergence runs the predecessor proof from its quarantined
	// sibling. The fake models the signed builder's hard fixed-root refusal:
	// any accidental redirected verify would fail the test above.
	result, err = convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if err != nil || result.Status != StatusUnchanged {
		t.Fatalf("quarantine resume result/error = %#v/%v", result, err)
	}
}

func TestQuarantinedPredecessorEvidenceBindsRootAndReceipt(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	marker := mustPrepareMediaStackUpgradeMarker(t, fixture)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, nil, marker, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot), marker.PredecessorQuarantine); err != nil {
		t.Fatal(err)
	}
	if err := verifyMediaStackUpgradeQuarantinedPredecessor(fixture.plan, marker, fixture.config); err != nil {
		t.Fatalf("exact quarantined evidence = %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaStackUpgradeSiblingPath(fixture.plan, marker.PredecessorQuarantine), "prefix", "unexpected"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyMediaStackUpgradeQuarantinedPredecessor(fixture.plan, marker, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed quarantined inventory error = %v", err)
	}
	if err := os.Remove(filepath.Join(mediaStackUpgradeSiblingPath(fixture.plan, marker.PredecessorQuarantine), "prefix", "unexpected")); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(mediaStackUpgradeSiblingPath(fixture.plan, marker.PredecessorQuarantine), mediaStackUpgradeReceiptName)
	if err := os.WriteFile(receipt, []byte(`{"tampered":true}`), publishStateMode); err != nil {
		t.Fatal(err)
	}
	if err := verifyMediaStackUpgradeQuarantinedPredecessor(fixture.plan, marker, fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("tampered quarantined receipt error = %v", err)
	}
}

func TestPinnedMediaStackBuilderRejectsAlternateExecutionRoot(t *testing.T) {
	// The release pack signs this repository builder verbatim. Its rejection
	// must stay observable here so migration code never grows a relocation
	// dependency that a signed production script refuses.
	command := exec.Command("bash", filepath.Join("..", "..", "scripts", "build-media-stack.sh"), "--verify")
	command.Env = append(os.Environ(), "CARLINA_MEDIA_STACK_EXEC_ROOT=/opt/carlina-media-stack-quarantine")
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "media-stack root differs from the supported fixed root") {
		t.Fatalf("alternate-root builder result/output = %v/%q", err, output)
	}
}

func TestCandidateAwareMediaStackUpgradeReconcilesCrashAfterPredecessorRename(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	marker := mustPrepareMediaStackUpgradeMarker(t, fixture)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, nil, marker, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	stopped, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeServicesStopped)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &marker, stopped, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	// This is the exact crash window after the no-replace rename plus parent
	// fsync, before its phase successor is written.
	if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot), stopped.PredecessorQuarantine); err != nil {
		t.Fatal(err)
	}
	result, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if err != nil || result.Status != StatusCreated || fixture.runner.runCalls != 1 {
		t.Fatalf("rename-crash resume result/error/builds = %#v/%v/%d", result, err, fixture.runner.runCalls)
	}
	loaded, exists, err := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if err != nil || !exists || loaded.Phase != mediaStackUpgradeRuntimeConverged {
		t.Fatalf("rename-crash marker = %#v/%v/%v", loaded, exists, err)
	}
}

func TestCandidateAwareMediaStackUpgradeReconcilesCrashAfterCandidatePublish(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	marker := mustPrepareMediaStackUpgradeMarker(t, fixture)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, nil, marker, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	stopped, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeServicesStopped)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &marker, stopped, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot), stopped.PredecessorQuarantine); err != nil {
		t.Fatal(err)
	}
	quarantined, _ := mediaStackUpgradeNext(stopped, mediaStackUpgradePredecessorQuarantined)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &stopped, quarantined, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	// This is the exact crash window after the candidate builder's root
	// publication and final verification, before the `new-verified` marker.
	if err := buildAndVerifyMediaStackUpgradeCandidate(context.Background(), fixture.plan, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config); err != nil {
		t.Fatal(err)
	}
	result, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if err != nil || result.Status != StatusCreated || fixture.runner.runCalls != 1 {
		t.Fatalf("publish-crash resume result/error/builds = %#v/%v/%d", result, err, fixture.runner.runCalls)
	}
	loaded, exists, err := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if err != nil || !exists || loaded.Phase != mediaStackUpgradeRuntimeConverged {
		t.Fatalf("publish-crash marker = %#v/%v/%v", loaded, exists, err)
	}
}

func TestCandidateAwareMediaStackUpgradeBuildFailureRestoresOldRootAndServices(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	fixture.runner.runFn = nil
	fixture.runner.runErr = errors.New("injected builder failure")
	_, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("migration error = %v", err)
	}
	marker, exists, markerErr := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if markerErr != nil || !exists || marker.Phase != mediaStackUpgradeOldRestored {
		t.Fatalf("rollback marker = %#v/%v/%v", marker, exists, markerErr)
	}
	if _, statErr := os.Stat(fixture.plan.Authority.Installation.MediaStackRoot); statErr != nil {
		t.Fatalf("old canonical root was not restored: %v", statErr)
	}
	if _, statErr := os.Stat(mediaStackUpgradeSiblingPath(fixture.plan, marker.PredecessorQuarantine)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("old quarantine retained after pre-publication rollback: %v", statErr)
	}
	if got := *fixture.events; len(got) != 4 || got[0] != "stop" || got[1] != "reload" || got[2] != "enable" || got[3] != "start" {
		t.Fatalf("rollback lifecycle = %#v", got)
	}
}

func TestCandidateAwareMediaStackUpgradeRetainsPublishedFailedNewRoot(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	// The runner creates the canonical root before reporting its injected
	// failure, modelling a child that published its root before a later error.
	fixture.runner.runErr = errors.New("injected post-publication failure")
	_, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("migration error = %v", err)
	}
	marker, exists, markerErr := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if markerErr != nil || !exists || marker.Phase != mediaStackUpgradeFailedNewRetained {
		t.Fatalf("rollback marker = %#v/%v/%v", marker, exists, markerErr)
	}
	if _, statErr := os.Stat(mediaStackUpgradeSiblingPath(fixture.plan, marker.FailedNewQuarantine)); statErr != nil {
		t.Fatalf("failed new root was not retained: %v", statErr)
	}
	if _, statErr := os.Stat(fixture.plan.Authority.Installation.MediaStackRoot); statErr != nil {
		t.Fatalf("old canonical root was not restored: %v", statErr)
	}
}

func TestCandidateAwareMediaStackUpgradeRestartsAfterFailureMarkerBeforeStart(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	fixture.runner.runErr = errors.New("injected post-publication builder failure")
	fixture.config.lifecycle = activationLifecycleFake{events: fixture.events, fail: map[string]error{"start": errors.New("crash before service start")}}
	if _, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("interrupted rollback error = %v", err)
	}
	marker, exists, err := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if err != nil || !exists || marker.Phase != mediaStackUpgradeFailedNewRetained {
		t.Fatalf("failure marker before restart = %#v/%v/%v", marker, exists, err)
	}
	if got := *fixture.events; len(got) != 4 || got[0] != "stop" || got[1] != "reload" || got[2] != "enable" || got[3] != "start" {
		t.Fatalf("interrupted rollback events = %#v", got)
	}
	fixture.config.lifecycle = activationLifecycleFake{events: fixture.events, fail: map[string]error{}}
	builds := fixture.runner.runCalls
	if _, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failed-new service-recovery rerun error = %v", err)
	}
	if fixture.runner.runCalls != builds {
		t.Fatalf("failed-new service-recovery rebuilt candidate: %d -> %d", builds, fixture.runner.runCalls)
	}
	if err := verifyMediaStackUpgradeRuntime(fixture.plan, fixture.config, true); err != nil {
		t.Fatalf("predecessor runtime after service recovery = %v", err)
	}
	if got := *fixture.events; len(got) != 7 || got[4] != "reload" || got[5] != "enable" || got[6] != "start" {
		t.Fatalf("failed-new service-recovery events = %#v", got)
	}
}

func TestCandidateAwareMediaStackUpgradeReconcilesRollbackRenameCrashes(t *testing.T) {
	for _, test := range []struct {
		name        string
		phase       mediaStackUpgradePhase
		failedNew   bool
		oldRestored bool
		wantPhase   mediaStackUpgradePhase
	}{
		{name: "build failure after candidate retained", phase: mediaStackUpgradePredecessorQuarantined, failedNew: true, wantPhase: mediaStackUpgradeFailedNewRetained},
		{name: "build failure after old restored", phase: mediaStackUpgradePredecessorQuarantined, oldRestored: true, wantPhase: mediaStackUpgradeOldRestored},
		{name: "runtime converged activation failure after candidate retained", phase: mediaStackUpgradeRuntimeConverged, failedNew: true, wantPhase: mediaStackUpgradeFailedNewRetained},
		{name: "runtime converged activation failure after old restored", phase: mediaStackUpgradeRuntimeConverged, oldRestored: true, wantPhase: mediaStackUpgradeFailedNewRetained},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMediaStackUpgradeFixture(t)
			marker := mustPrepareQuarantinedMediaStackUpgrade(t, fixture)
			if test.phase == mediaStackUpgradeRuntimeConverged {
				marker = mustAdvanceMediaStackUpgradeToRuntimeConverged(t, fixture, marker)
			}

			if test.failedNew {
				if test.phase == mediaStackUpgradePredecessorQuarantined {
					if err := buildAndVerifyMediaStackUpgradeCandidate(context.Background(), fixture.plan, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config); err != nil {
						t.Fatal(err)
					}
				}
				if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot), marker.FailedNewQuarantine); err != nil {
					t.Fatal(err)
				}
			}
			if test.oldRestored {
				if test.phase == mediaStackUpgradeRuntimeConverged {
					if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot), marker.FailedNewQuarantine); err != nil {
						t.Fatal(err)
					}
				}
				if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, marker.PredecessorQuarantine, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot)); err != nil {
					t.Fatal(err)
				}
			}

			// The marker remains at its pre-terminal phase, modelling a crash
			// immediately after the corresponding root rename and parent fsync.
			_, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config)
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("crash reconciliation error = %v", err)
			}
			loaded, exists, loadErr := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
			if loadErr != nil || !exists || loaded.Phase != test.wantPhase {
				t.Fatalf("reconciled marker = %#v/%v/%v", loaded, exists, loadErr)
			}
			if err := verifyMediaStackUpgradePredecessor(context.Background(), fixture.plan, readTransitionFixtureState(t, fixture.plan).Current, fixture.config, fixture.plan.Authority.Installation.MediaStackRoot); err != nil {
				t.Fatalf("canonical predecessor after reconciliation = %v", err)
			}
			if _, statErr := os.Stat(mediaStackUpgradeSiblingPath(fixture.plan, loaded.PredecessorQuarantine)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("predecessor sibling after reconciliation = %v", statErr)
			}
			if test.wantPhase == mediaStackUpgradeFailedNewRetained {
				if _, statErr := os.Stat(mediaStackUpgradeSiblingPath(fixture.plan, loaded.FailedNewQuarantine)); statErr != nil {
					t.Fatalf("failed candidate not retained: %v", statErr)
				}
				builds := fixture.runner.runCalls
				if _, err := convergeCandidateAwareMediaStackUpgradeLocked(context.Background(), fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config); !errors.Is(err, ErrUnavailable) || fixture.runner.runCalls != builds {
					t.Fatalf("failed-new rerun error/builds = %v/%d, want unavailable/%d", err, fixture.runner.runCalls, builds)
				}
			}
			if test.phase == mediaStackUpgradeRuntimeConverged || test.failedNew {
				if fixture.runner.runCalls != 1 {
					t.Fatalf("unexpected rebuild after rollback crash: %d", fixture.runner.runCalls)
				}
			} else if fixture.runner.runCalls != 0 {
				t.Fatalf("unexpected build after old restoration: %d", fixture.runner.runCalls)
			}
		})
	}
}

func mustPrepareQuarantinedMediaStackUpgrade(t *testing.T, fixture mediaStackUpgradeFixture) mediaStackUpgradeMarker {
	t.Helper()
	marker := mustPrepareMediaStackUpgradeMarker(t, fixture)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, nil, marker, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	stopped, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeServicesStopped)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &marker, stopped, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	if err := renameMediaStackUpgradeRoot(fixture.plan, fixture.config, filepath.Base(fixture.plan.Authority.Installation.MediaStackRoot), stopped.PredecessorQuarantine); err != nil {
		t.Fatal(err)
	}
	quarantined, _ := mediaStackUpgradeNext(stopped, mediaStackUpgradePredecessorQuarantined)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &stopped, quarantined, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	return quarantined
}

func mustAdvanceMediaStackUpgradeToRuntimeConverged(t *testing.T, fixture mediaStackUpgradeFixture, marker mediaStackUpgradeMarker) mediaStackUpgradeMarker {
	t.Helper()
	if marker.Phase != mediaStackUpgradePredecessorQuarantined {
		t.Fatalf("advance source phase = %q", marker.Phase)
	}
	if err := buildAndVerifyMediaStackUpgradeCandidate(context.Background(), fixture.plan, fixture.candidate, mustPublishDigest(t, fixture.candidate), fixture.config); err != nil {
		t.Fatal(err)
	}
	newVerified, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeNewVerified)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &marker, newVerified, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	if err := convergeMediaStackUpgradeRuntime(context.Background(), fixture.plan, fixture.config, false); err != nil {
		t.Fatal(err)
	}
	runtimeConverged, _ := mediaStackUpgradeNext(newVerified, mediaStackUpgradeRuntimeConverged)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &newVerified, runtimeConverged, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	return runtimeConverged
}

func TestFailedMediaStackUpgradeActivationRecoveryResumesAfterRootRollback(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	marker := mustPrepareQuarantinedMediaStackUpgrade(t, fixture)
	marker = mustAdvanceMediaStackUpgradeToRuntimeConverged(t, fixture, marker)
	state := readTransitionFixtureState(t, fixture.plan)
	state.Candidate = candidateToPhase(t, state.Candidate, setup.CandidatePhaseSwitched)
	writeTransitionFixtureState(t, fixture.plan, state)
	if err := os.Symlink(transitionRelativeTarget(t, fixture.plan, state.Candidate.Revision), fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	// This is the exact crash point under test: media rollback has durably
	// restored old root/runtime and its failure marker, but release link/state
	// recovery has not run yet.
	if err := restoreMediaStackUpgradeRoots(context.Background(), fixture.plan, state.Current, marker, fixture.candidate, fixture.config, true); err != nil {
		t.Fatal(err)
	}
	activation := releaseActivationConfig{
		transition: newTransitionConfig(fixture.publisher),
		readiness: func(_ context.Context, _ InitialPlan, revision string) (CandidateReadinessResult, error) {
			if revision != state.Current.Revision {
				t.Fatalf("recovery readiness revision = %q", revision)
			}
			*fixture.events = append(*fixture.events, "ready")
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		},
	}
	probe := releaseDatabaseProbeFunc(func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
		return ReleaseDatabaseResult{SchemaVersion: state.Current.SchemaMax}, nil
	})
	result, handled, err := recoverFailedMediaStackUpgradeActivationLocked(context.Background(), fixture.plan, activation, fixture.config, probe)
	if err != nil || !handled || result.State != ReleaseTransitionStatusUpdated {
		t.Fatalf("rollback activation recovery = %#v/%v/%v", result, handled, err)
	}
	assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, state.Current.Revision))
	after := readTransitionFixtureState(t, fixture.plan)
	if after.Candidate != nil || after.Current == nil || after.Current.Revision != state.Current.Revision {
		t.Fatalf("recovered release state = %#v", after)
	}
	if got := *fixture.events; len(got) != 5 || got[0] != "stop" || got[1] != "reload" || got[2] != "enable" || got[3] != "start" || got[4] != "ready" {
		t.Fatalf("activation rollback recovery events = %#v", got)
	}
}

func TestActiveRuntimeConvergedMarkerAdmitsReadyCandidateOnlyWhenExact(t *testing.T) {
	candidate := &setup.CandidateRelease{Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ManifestSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", OperationID: transitionSecondOperation, Phase: setup.CandidatePhaseReady}
	marker := mediaStackUpgradeMarker{Phase: mediaStackUpgradeRuntimeConverged, OperationID: candidate.OperationID, Candidate: mediaStackUpgradeReleaseBinding{Revision: candidate.Revision, Digest: candidate.ManifestSHA256}}
	if !activeRuntimeConvergedCandidateMatches(marker, candidate) {
		t.Fatal("ready candidate was not admitted for exact runtime-converged marker recovery")
	}
	candidate.Purpose = setup.CandidatePurposeRestore
	if activeRuntimeConvergedCandidateMatches(marker, candidate) {
		t.Fatal("restore candidate was admitted for ordinary runtime marker recovery")
	}
}

func TestRecoverRuntimeConvergedMediaReadyCandidateAcceptsCandidateWithPredecessorSafeLedger(t *testing.T) {
	fixture := newMediaStackUpgradeFixtureWithSchemas(t, 45, 45, 45, 57)
	marker := mustPrepareQuarantinedMediaStackUpgrade(t, fixture)
	mustAdvanceMediaStackUpgradeToRuntimeConverged(t, fixture, marker)
	state := readTransitionFixtureState(t, fixture.plan)
	state.Candidate = candidateToPhase(t, state.Candidate, setup.CandidatePhaseReady)
	state.Generation++
	writeTransitionFixtureState(t, fixture.plan, state)
	if err := os.Symlink(transitionRelativeTarget(t, fixture.plan, state.Candidate.Revision), fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}

	qualified := 0
	readied := 0
	activation := releaseActivationConfig{
		publisher:  fixture.publisher,
		transition: newTransitionConfig(fixture.publisher),
		database:   releaseDatabaseConfig{publisher: fixture.publisher},
		lifecycle:  activationLifecycleFake{events: fixture.events, fail: map[string]error{}},
		qualify: func(ctx context.Context, plan InitialPlan) error {
			qualified++
			return qualifyCandidateMedia(ctx, plan, fixture.config.mediaProbe)
		},
		readiness: func(_ context.Context, _ InitialPlan, revision string) (CandidateReadinessResult, error) {
			readied++
			if revision != state.Candidate.Revision {
				t.Fatalf("candidate-bound recovery readiness revision = %q, want %q", revision, state.Candidate.Revision)
			}
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		},
		now: fixture.publisher.now,
	}
	update := updateLinuxConfig{publisher: fixture.publisher, activation: activation, upgrade: fixture.config}
	runner := &mediaStackUpgradeRecoveryDatabaseRunner{
		initialize: func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			t.Fatal("ready candidate recovery unexpectedly initialized the database")
			return ReleaseDatabaseResult{}, ErrUnavailable
		},
		probe: func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
			return ReleaseDatabaseResult{SchemaVersion: state.Current.SchemaMax}, nil
		},
	}
	result, err := recoverRuntimeConvergedMediaCandidate(context.Background(), fixture.plan, update, runner, runner)
	if err != nil || result.State != ReleaseTransitionStatusUpdated {
		t.Fatalf("runtime-converged ready recovery = %#v/%v events=%#v qualify/readiness=%d/%d", result, err, *fixture.events, qualified, readied)
	}
	if runner.probeCalls != 0 {
		t.Fatalf("ready candidate recovery probed predecessor-safe ledger %d times", runner.probeCalls)
	}
	if qualified != 2 || readied != 2 {
		t.Fatalf("candidate qualification/readiness = %d/%d, want 2/2", qualified, readied)
	}
	assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink, transitionRelativeTarget(t, fixture.plan, fixture.candidate.Revision))
	after := readTransitionFixtureState(t, fixture.plan)
	if after.Candidate != nil || after.Current == nil || after.Current.Revision != fixture.candidate.Revision || after.Previous == nil || after.Previous.Revision != state.Current.Revision {
		t.Fatalf("candidate-only runtime recovery state = %#v", after)
	}
	loaded, exists, err := loadMediaStackUpgradeMarker(fixture.plan, fixture.publisher)
	if err != nil || !exists || loaded.Phase != mediaStackUpgradeRetainedOld {
		t.Fatalf("finalized runtime marker = %#v/%v/%v", loaded, exists, err)
	}
}

func TestMigrationUpdateFSMResumesBoundFailurePhaseThroughActivationRecovery(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	marker := mustPrepareMediaStackUpgradeMarker(t, fixture)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, nil, marker, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	failed, _ := mediaStackUpgradeNext(marker, mediaStackUpgradeOldRestored)
	if err := persistMediaStackUpgradeMarker(context.Background(), fixture.plan, &marker, failed, fixture.publisher); err != nil {
		t.Fatal(err)
	}
	base := readTransitionFixtureState(t, fixture.plan)
	state := base
	state.Candidate = candidateToPhase(t, state.Candidate, setup.CandidatePhaseSwitched)
	writeTransitionFixtureState(t, fixture.plan, state)
	bundle, err := preparePublishSignedRelease(context.Background(), fixture.plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	operation, progress, err := selectUpdateOperationLocked(context.Background(), fixture.plan, preparedUpdate{bundle: bundle, baseState: base}, updateSelectionConfig(fixture.publisher))
	if err != nil || operation != state.Candidate.OperationID || progress != updateNeedsActivation {
		t.Fatalf("failure-marker update selection = %q/%d/%v", operation, progress, err)
	}
}

type mediaStackUpgradeFixture struct {
	plan            InitialPlan
	publisher       releasePublisherConfig
	candidate       setup.ReleaseManifest
	candidateBundle string
	config          mediaStackUpgradeConfig
	runner          *fakeMediaStackRunner
	events          *[]string
}

type mediaStackUpgradeRecoveryDatabaseRunner struct {
	initialize func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error)
	probe      func(context.Context, setup.InstallationDocument, *os.File, ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error)
	probeCalls int
}

func (runner *mediaStackUpgradeRecoveryDatabaseRunner) InitializeReleaseDatabase(ctx context.Context, document setup.InstallationDocument, candidate *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
	return runner.initialize(ctx, document, candidate, policy)
}

func (runner *mediaStackUpgradeRecoveryDatabaseRunner) ProbeReleaseDatabase(ctx context.Context, document setup.InstallationDocument, candidate *os.File, policy ReleaseDatabaseSchemaPolicy) (ReleaseDatabaseResult, error) {
	runner.probeCalls++
	return runner.probe(ctx, document, candidate, policy)
}

func mustPrepareMediaStackUpgradeMarker(t *testing.T, fixture mediaStackUpgradeFixture) mediaStackUpgradeMarker {
	t.Helper()
	evidence, err := readMediaStackUpgradePredecessorEvidence(fixture.plan, fixture.config, fixture.plan.Authority.Installation.MediaStackRoot)
	if err != nil {
		t.Fatal(err)
	}
	marker, err := prepareMediaStackUpgradeMarker(fixture.plan, transitionSecondOperation, fixture.candidate, mustPublishDigest(t, fixture.candidate), evidence)
	if err != nil {
		t.Fatal(err)
	}
	return marker
}

func testMediaStackUpgradePredecessorEvidence() mediaStackUpgradePredecessorEvidence {
	return mediaStackUpgradePredecessorEvidence{
		RootInode: 1, RootMountID: 1,
		ReceiptSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
}

func newMediaStackUpgradeFixture(t *testing.T) mediaStackUpgradeFixture {
	return newMediaStackUpgradeFixtureWithSchemas(t, 1, 1, 1, 1)
}

func newMediaStackUpgradeFixtureWithSchemas(t *testing.T, currentMinimum, currentMaximum, candidateMinimum, candidateMaximum uint32) mediaStackUpgradeFixture {
	t.Helper()
	plan, publisher, _, _, _ := newReleasePublisherFixture(t)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publisher.trustKeys = map[string]ed25519.PublicKey{plan.Authority.Installation.ReleaseTrustKeyID: public}
	publisher.now = func() time.Time { return time.Date(2026, 8, 12, 14, 0, 0, 0, time.UTC) }
	old, oldBundle := transitionBundleWithSchemaAndIdentity(t, plan, private, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", currentMinimum, currentMaximum, mediaStackPredecessorIdentity)
	candidate, candidateBundle := transitionBundleWithSchemaAndIdentity(t, plan, private, "cccccccccccccccccccccccccccccccccccccccc", candidateMinimum, candidateMaximum, runtimecontract.MediaStackIdentity)
	// Normal publication correctly rejects the historical identity. The
	// installed fixture therefore materializes its already signed immutable
	// predecessor tree directly, exactly as the real pre-deepzoom host has it.
	if err := os.MkdirAll(plan.Authority.Installation.ReleaseRoot, publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldBundle, filepath.Join(plan.Authority.Installation.ReleaseRoot, old.Revision)); err != nil {
		t.Fatal(err)
	}
	oldRecord := &setup.ReleaseRecord{Revision: old.Revision, ManifestSHA256: mustPublishDigest(t, old), SchemaMin: old.SchemaMin, SchemaMax: old.SchemaMax,
		AcceptedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: transitionFirstOperation}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: oldRecord})
	candidateBundlePrepared, err := preparePublishSignedRelease(context.Background(), plan, candidateBundle, publisher)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishSignedReleaseLocked(context.Background(), plan, transitionSecondOperation, publisher, candidateBundlePrepared); err != nil {
		candidateBundlePrepared.close()
		t.Fatal(err)
	}
	candidateBundlePrepared.close()
	if err := os.MkdirAll(filepath.Dir(plan.Authority.Installation.MediaStackRoot), publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(plan.Authority.Installation.MediaStackRoot, publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	materializeMediaStackUpgradePredecessorReceipt(t, plan.Authority.Installation.MediaStackRoot)
	for _, parent := range []string{filepath.Dir(plan.Authority.Installation.EnvironmentFile), plan.Authority.Installation.UnitDirectory} {
		if err := os.MkdirAll(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
	}

	serial := 0
	runtime := runtimeFilesConfig{
		isRoot: func() bool { return true }, anchor: publisher.anchor, root: publisher.root,
		acquireLock: publisher.acquireLock, write: writeAll, syncFile: unix.Fsync, syncDirectory: unix.Fsync,
		renameNoReplace: renameNoReplace, renameReplace: unix.Renameat,
		temporaryName: func() (string, error) { serial++; return ".upgrade-runtime-" + string(rune('a'+serial)), nil },
	}
	events := make([]string, 0, 8)
	mediaConfig := mediaStackConfig{
		isRoot: func() bool { return true }, publisher: publisher, timeout: time.Second,
		qualify: func(context.Context, InitialPlan) error { return nil },
	}
	runner := &fakeMediaStackRunner{observations: []mediaStackObservation{mediaStackExact, mediaStackExact, mediaStackExact, mediaStackExact, mediaStackExact, mediaStackExact}, builds: []mediaStackBuildObservation{mediaStackBuildCreated}}
	runner.runFn = func(_ context.Context, request mediaStackRunRequest) {
		if request.Root != plan.Authority.Installation.MediaStackRoot {
			t.Fatalf("builder root = %q", request.Root)
		}
		if err := os.Mkdir(request.Root, publishDirectoryMode); err != nil && !errors.Is(err, os.ErrExist) {
			t.Fatal(err)
		}
	}
	mediaConfig.runner = runner
	config := mediaStackUpgradeConfig{
		publisher: publisher, media: mediaConfig, runtime: runtime,
		lifecycle: activationLifecycleFake{events: &events, fail: map[string]error{}},
		mediaProbe: releaseMediaConfig{
			timeout: time.Second, headerProbe: func(context.Context, string) bool { return true },
			probe: func(context.Context, media.DoctorOptions) media.DoctorReport {
				return media.DoctorReport{Status: "ok", LibRaw: media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract}}
			},
		},
	}
	if err := convergeMediaStackUpgradeRuntime(context.Background(), plan, config, true); err != nil {
		t.Fatalf("predecessor runtime: %v", err)
	}
	return mediaStackUpgradeFixture{plan: plan, publisher: publisher, candidate: candidate, candidateBundle: candidateBundle, config: config, runner: runner, events: &events}
}

func materializeMediaStackUpgradePredecessorReceipt(t *testing.T, root string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(root, "prefix"), publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	receipt := `{"version":1,"architecture":"amd64","identity":"` + mediaStackPredecessorIdentity + `","vips":{"version":"8.18.5","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},"libjxl":{"version":"0.12.0","sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},"libraw":{"version":"0.22.2","sha256":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},"build":{"jobs":2,"modules":"disabled","raw":"libraw_r","rpath":"final-prefix"},"output_inventory_sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}`
	if err := os.WriteFile(filepath.Join(root, mediaStackUpgradeReceiptName), []byte(receipt), publishStateMode); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateSelectionAdmitsOnlyTheExactSealedPredecessorForDeepZoomCandidate(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	bundle, err := preparePublishSignedRelease(context.Background(), fixture.plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	_, _, state, err := readPublishState(fixture.plan.Authority.Installation.ReleaseStateFile, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	prepared := preparedUpdate{bundle: bundle, baseState: state}
	operation, progress, err := selectUpdateOperationLocked(context.Background(), fixture.plan, prepared, updateSelectionConfig(fixture.publisher))
	if err != nil || operation != transitionSecondOperation || progress != updateNeedsPublish {
		t.Fatalf("predecessor update selection = %q/%d/%v", operation, progress, err)
	}
	wrong := fixture.candidate
	wrong.MediaStackIdentity = "other-stack"
	if err := verifyUpdateCurrentRelease(context.Background(), fixture.plan, state.Current, wrong, fixture.publisher); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-deepzoom candidate accepted predecessor: %v", err)
	}
}

func TestUpdateSelectionRejectsSwitchedPredecessorCandidateWithoutMigrationMarker(t *testing.T) {
	fixture := newMediaStackUpgradeFixture(t)
	bundle, err := preparePublishSignedRelease(context.Background(), fixture.plan, fixture.candidateBundle, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.close()
	_, _, state, err := readPublishState(fixture.plan.Authority.Installation.ReleaseStateFile, fixture.publisher)
	if err != nil {
		t.Fatal(err)
	}
	base := state
	state.Candidate.Phase = setup.CandidatePhaseSwitched
	state.Generation++
	writeTransitionFixtureState(t, fixture.plan, state)
	prepared := preparedUpdate{bundle: bundle, baseState: base, mediaStackUpgrade: true}
	if _, _, err := selectUpdateOperationLocked(context.Background(), fixture.plan, prepared, updateSelectionConfig(fixture.publisher)); !errors.Is(err, ErrConflict) {
		t.Fatalf("switched predecessor candidate without marker error = %v", err)
	}
}
