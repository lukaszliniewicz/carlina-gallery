//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type uninstallLifecycleFake struct {
	events *[]string
	fail   map[string]error
	status map[string]InitialBaselineServiceLifecycleStatus
}

func (fake uninstallLifecycleFake) StopInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("stop")
}
func (fake uninstallLifecycleFake) DisableInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("disable")
}
func (fake uninstallLifecycleFake) DaemonReloadInitialBaseline(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error) {
	return fake.call("reload")
}
func (fake uninstallLifecycleFake) call(stage string) (InitialBaselineServiceLifecycleResult, error) {
	*fake.events = append(*fake.events, stage)
	if err := fake.fail[stage]; err != nil {
		return InitialBaselineServiceLifecycleResult{}, err
	}
	status := fake.status[stage]
	if status == "" {
		status = InitialBaselineServiceLifecycleStatusCompleted
	}
	return InitialBaselineServiceLifecycleResult{Status: status}, nil
}

type uninstallFixture struct {
	plan       InitialPlan
	config     uninstallLinuxConfig
	manifest   setup.ReleaseManifest
	events     *[]string
	lockCalls  *int
	retentions map[string][]byte
}

func newUninstallFixture(t *testing.T, localAI ...bool) uninstallFixture {
	t.Helper()
	plan, publisher, bundle, manifest, _ := newReleasePublisherFixture(t)
	if len(localAI) == 1 && localAI[0] {
		document := plan.Authority.Installation
		document.LocalAI = true
		var err error
		document, err = setup.SealInstallationDocument(document)
		if err != nil {
			t.Fatal(err)
		}
		plan.Authority.Installation = document
		encoded, err := setup.MarshalInstallationDocument(document)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(publisher.installation, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	publishFixtureRelease(t, plan, publisher, bundle, testReleaseOperationID)
	digest := mustPublishDigest(t, manifest)
	current := &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
		AcceptedAt: time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC), OperationID: transitionFirstOperation}
	writePublishState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: current})
	target, err := canonicalTransitionTarget(plan.Authority.Installation, current.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{filepath.Dir(plan.Authority.Installation.EnvironmentFile), plan.Authority.Installation.UnitDirectory} {
		if err := os.MkdirAll(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
	}
	runtime := runtimeFilesConfig{isRoot: func() bool { return true }, anchor: publisher.anchor, root: publisher.root,
		acquireLock: publisher.acquireLock, write: writeAll, syncFile: unix.Fsync, syncDirectory: unix.Fsync,
		renameNoReplace: renameNoReplace, renameReplace: unix.Renameat, temporaryName: func() (string, error) { return ".uninstall-runtime", nil }}
	if _, err := convergeRuntimeFilesLocked(context.Background(), plan, runtime); err != nil {
		t.Fatalf("runtime fixture: %v", err)
	}
	if err := os.MkdirAll(plan.Authority.Installation.MediaStackRoot, publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Authority.Installation.MediaStackRoot, "carlina-vips"), []byte("media\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mediaRunner := &fakeMediaStackRunner{observations: []mediaStackObservation{mediaStackExact, mediaStackExact}}
	media := mediaStackConfig{isRoot: func() bool { return true }, publisher: publisher, runner: mediaRunner, qualify: func(context.Context, InitialPlan) error { return nil }, timeout: time.Second}
	events := make([]string, 0, 4)
	locks := 0
	acquire := publisher.acquireLock
	publisher.acquireLock = func(ctx context.Context) (*os.File, error) { locks++; return acquire(ctx) }
	runtime.acquireLock = publisher.acquireLock
	media.publisher = publisher
	retentions := map[string][]byte{}
	for _, retained := range []string{publisher.installation, plan.Authority.Installation.ReleaseStateFile, plan.Authority.Installation.LocalRootManifestFile, plan.Authority.Installation.DataRoot} {
		if retained == plan.Authority.Installation.DataRoot {
			if err := os.MkdirAll(retained, privateDirectoryMode); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(retained, "keep"), []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			retained = filepath.Join(retained, "keep")
		}
		contents, err := os.ReadFile(retained)
		if err != nil {
			t.Fatal(err)
		}
		retentions[retained] = contents
	}
	return uninstallFixture{plan: plan, manifest: manifest, events: &events, lockCalls: &locks, retentions: retentions,
		config: uninstallLinuxConfig{publisher: publisher, runtime: runtime, media: media, lifecycle: uninstallLifecycleFake{events: &events, fail: map[string]error{}}}}
}

func TestUninstallDefaultHappyRerunAndRetainsState(t *testing.T) {
	fixture := newUninstallFixture(t)
	result, err := uninstallDefaultWithConfig(context.Background(), fixture.config)
	if err != nil || result != (UninstallResult{Status: UninstallStatusCompleted}) {
		_, markerErr := os.Stat(defaultUninstallMarkerPath(fixture.plan))
		_, linkErr := os.Lstat(fixture.plan.Authority.Installation.CurrentReleaseLink)
		releases, releaseErr := os.ReadDir(fixture.plan.Authority.Installation.ReleaseRoot)
		_, mediaErr := os.Stat(fixture.plan.Authority.Installation.MediaStackRoot)
		t.Fatalf("first uninstall = %#v, %v; events=%#v marker=%v link=%v releases=%d/%v media=%v", result, err, *fixture.events, markerErr, linkErr, len(releases), releaseErr, mediaErr)
	}
	if got, want := *fixture.events, []string{"stop", "disable", "reload"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %#v, want %#v", got, want)
	}
	if *fixture.lockCalls != 1 {
		t.Fatalf("lock calls = %d, want 1", *fixture.lockCalls)
	}
	assertUninstallTargetsAbsent(t, fixture.plan)
	for target, want := range fixture.retentions {
		got, err := os.ReadFile(target)
		if err != nil || string(got) != string(want) {
			t.Fatalf("retained %q = %q, %v", target, got, err)
		}
	}
	result, err = uninstallDefaultWithConfig(context.Background(), fixture.config)
	if err != nil || result != (UninstallResult{Status: UninstallStatusUnchanged}) {
		t.Fatalf("rerun = %#v, %v", result, err)
	}
	if *fixture.lockCalls != 2 {
		t.Fatalf("rerun locks = %d, want 2", *fixture.lockCalls)
	}
}

func TestUninstallDefaultPreflightConflictDoesNotMutate(t *testing.T) {
	fixture := newUninstallFixture(t)
	foreign := filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, "foreign")
	if err := os.Mkdir(foreign, publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if _, err := uninstallDefaultWithConfig(context.Background(), fixture.config); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign release = %v, want conflict", err)
	}
	if len(*fixture.events) != 0 {
		t.Fatalf("events after preflight conflict = %#v", *fixture.events)
	}
	if _, err := os.Lstat(fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatalf("current link mutated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.plan.Authority.Installation.UnitDirectory, runtimeAPIUnitName)); err != nil {
		t.Fatalf("unit mutated: %v", err)
	}
	if _, err := os.Stat(defaultUninstallMarkerPath(fixture.plan)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker created on preflight conflict: %v", err)
	}
}

func TestUninstallDefaultIncludesVerifiedHistoricalReleases(t *testing.T) {
	fixture := newUninstallFixture(t)
	revision := strings.Repeat("b", 40)
	addHistoricalUninstallRelease(t, &fixture, revision)

	result, err := uninstallDefaultWithConfig(context.Background(), fixture.config)
	if err != nil || result.Status != UninstallStatusCompleted {
		t.Fatalf("uninstall with history = %#v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, revision)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("historical release retained: %v", err)
	}
}

func addHistoricalUninstallRelease(t *testing.T, fixture *uninstallFixture, revision string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyID := fixture.plan.Authority.Installation.ReleaseTrustKeyID
	fixture.config.publisher.trustKeys[keyID] = public
	currentBytes, err := setup.MarshalReleaseManifest(fixture.manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, fixture.manifest.Revision, setup.ReleaseManifestSignatureFilename), ed25519.Sign(private, currentBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	historical := fixture.manifest
	historical.Revision = revision
	historical, err = setup.SealReleaseManifest(historical)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseManifest(historical)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, revision)
	if err := writeReleaseFixtureBundle(root, historical, encoded, ed25519.Sign(private, encoded)); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallDefaultRejectsIncompleteLifecycleOutcome(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.config.lifecycle = uninstallLifecycleFake{events: fixture.events, fail: map[string]error{}, status: map[string]InitialBaselineServiceLifecycleStatus{
		"disable": InitialBaselineServiceLifecycleStatus("incomplete"),
	}}
	if _, err := uninstallDefaultWithConfig(context.Background(), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("incomplete disable = %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.plan.Authority.Installation.UnitDirectory, runtimeAPIUnitName)); err != nil {
		t.Fatalf("unit changed after incomplete disable: %v", err)
	}
}

func TestUninstallDefaultResumesAfterLifecycleFailure(t *testing.T) {
	fixture := newUninstallFixture(t)
	failure := errors.New("injected stop failure")
	fixture.config.lifecycle = uninstallLifecycleFake{events: fixture.events, fail: map[string]error{"stop": failure}}
	if _, err := uninstallDefaultWithConfig(context.Background(), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stop failure = %v", err)
	}
	if _, err := os.Stat(defaultUninstallMarkerPath(fixture.plan)); err != nil {
		t.Fatalf("marker absent after stop failure: %v", err)
	}
	if _, err := os.Lstat(fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatalf("link changed after stop failure: %v", err)
	}
	fixture.config.lifecycle = uninstallLifecycleFake{events: fixture.events, fail: map[string]error{}}
	fixture.config.media.runner.(*fakeMediaStackRunner).observations = []mediaStackObservation{mediaStackExact, mediaStackExact}
	if result, err := uninstallDefaultWithConfig(context.Background(), fixture.config); err != nil || result.Status != UninstallStatusCompleted {
		t.Fatalf("resume = %#v, %v", result, err)
	}
}

func TestUninstallDefaultResumesAfterUnitsRemoved(t *testing.T) {
	fixture := newUninstallFixture(t)
	fixture.config.lifecycle = uninstallLifecycleFake{events: fixture.events, fail: map[string]error{"reload": errors.New("injected reload failure")}}
	if _, err := uninstallDefaultWithConfig(context.Background(), fixture.config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("reload failure = %v", err)
	}
	for _, name := range runtimeUnitNames {
		if _, err := os.Stat(filepath.Join(fixture.plan.Authority.Installation.UnitDirectory, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unit %s remains after reload failure: %v", name, err)
		}
	}
	fixture.config.lifecycle = uninstallLifecycleFake{events: fixture.events, fail: map[string]error{}}
	fixture.config.media.runner.(*fakeMediaStackRunner).observations = []mediaStackObservation{mediaStackExact, mediaStackExact}
	result, err := uninstallDefaultWithConfig(context.Background(), fixture.config)
	if err != nil || result.Status != UninstallStatusCompleted {
		t.Fatalf("resume after unit removal = %#v, %v", result, err)
	}
	if got, want := *fixture.events, []string{"stop", "disable", "reload", "reload"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("resume events = %#v, want %#v", got, want)
	}
}

func TestIncompleteDefaultUninstallFencesCompetingSetupMutations(t *testing.T) {
	for _, phase := range []string{"prepared", "services-disabled"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newUninstallFixture(t)
			_, _, state, err := readPublishState(fixture.plan.Authority.Installation.ReleaseStateFile, fixture.config.publisher)
			if err != nil {
				t.Fatal(err)
			}
			marker, err := prepareDefaultUninstallMarker(context.Background(), fixture.plan, state, fixture.config)
			if err != nil {
				t.Fatal(err)
			}
			marker.Phase = phase
			if err := persistDefaultUninstallMarker(context.Background(), fixture.plan, nil, marker, fixture.config.publisher); err != nil {
				t.Fatal(err)
			}

			update := updateLinuxConfig{publisher: fixture.config.publisher}
			if _, _, err := selectUpdateOperationLocked(context.Background(), fixture.plan, preparedUpdate{}, update); !errors.Is(err, ErrConflict) {
				t.Fatalf("update during %s marker = %v", phase, err)
			}
			recovery := releaseRecoveryConfig{transition: releaseTransitionConfig{publisher: fixture.config.publisher}}
			if _, err := recoverSwitchedReleaseRuntimeLocked(context.Background(), fixture.plan, recovery); !errors.Is(err, ErrConflict) {
				t.Fatalf("recovery during %s marker = %v", phase, err)
			}
			controller := newInitialBaselineServiceLifecycleForConfig(initialBaselineServiceLifecycle{
				isRoot: func() bool { return true }, run: func(context.Context, initialBaselineLifecycleAction) error { return nil },
			})
			repair := repairLinuxConfig{publisher: fixture.config.publisher, runtime: fixture.config.runtime, lifecycle: controller, observe: func(context.Context) (bool, error) { return true, nil }}
			if _, err := prepareInstalledRepair(context.Background(), repair); !errors.Is(err, ErrConflict) {
				t.Fatalf("repair during %s marker = %v", phase, err)
			}
		})
	}
}

func TestCompletedDefaultUninstallMarkerDoesNotFenceLaterSetup(t *testing.T) {
	fixture := newUninstallFixture(t)
	_, _, state, err := readPublishState(fixture.plan.Authority.Installation.ReleaseStateFile, fixture.config.publisher)
	if err != nil {
		t.Fatal(err)
	}
	marker, err := prepareDefaultUninstallMarker(context.Background(), fixture.plan, state, fixture.config)
	if err != nil {
		t.Fatal(err)
	}
	marker.Phase = "completed"
	if err := persistDefaultUninstallMarker(context.Background(), fixture.plan, nil, marker, fixture.config.publisher); err != nil {
		t.Fatal(err)
	}
	if err := rejectIncompleteDefaultUninstallLocked(fixture.plan, fixture.config.publisher); err != nil {
		t.Fatalf("completed marker fenced later setup: %v", err)
	}
}

func assertUninstallTargetsAbsent(t *testing.T, plan InitialPlan) {
	t.Helper()
	if _, err := os.Lstat(plan.Authority.Installation.CurrentReleaseLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current = %v", err)
	}
	entries, err := os.ReadDir(plan.Authority.Installation.ReleaseRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("release root = %#v, %v", entries, err)
	}
	if _, err := os.Stat(plan.Authority.Installation.MediaStackRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("media = %v", err)
	}
	for _, name := range runtimeUnitNames {
		if _, err := os.Stat(filepath.Join(plan.Authority.Installation.UnitDirectory, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unit %s = %v", name, err)
		}
	}
}

func TestDefaultUninstallOptionalCPUStopsSelectedUnitsAndRemovesOnlyOwnedPayload(t *testing.T) {
	fixture := newUninstallFixture(t, true)
	service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
	document := fixture.plan.Authority.Installation
	if err := os.MkdirAll(filepath.Dir(document.ActiveKeyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(document.ActiveKeyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	tokenPath := managedCPUKeyPath(document)
	if err := writeExistingKeyMaterial(tokenPath, []byte(strings.Repeat("x", 64)), service); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	assertTokenPreserved := func() {
		t.Helper()
		after, err := os.Stat(tokenPath)
		actual, readErr := os.ReadFile(tokenPath)
		if err != nil || readErr != nil || !os.SameFile(before, after) || !bytes.Equal(actual, []byte(strings.Repeat("x", 64))) {
			t.Fatal("retained CPU credential changed")
		}
		wipeKeyMaterial(actual)
	}
	removed := false
	fixture.config.removeLocalAI = func(context.Context) error {
		if !reflect.DeepEqual(*fixture.events, []string{"stop", "disable", "reload"}) {
			t.Fatal("CPU removed before selected lifecycle stopped")
		}
		removed = true
		return nil
	}
	fixture.config.localAIAbsent = func() error {
		if !removed {
			return ErrConflict
		}
		return nil
	}
	result, err := uninstallDefaultWithConfig(context.Background(), fixture.config)
	if err != nil || result.Status != UninstallStatusCompleted || !removed {
		t.Fatalf("optional uninstall=%#v %v", result, err)
	}
	for _, name := range []string{"carlina-openclip.service", "carlina-gallery-embedding-worker.service"} {
		if _, err := os.Stat(filepath.Join(document.UnitDirectory, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("optional unit retained")
		}
	}
	assertTokenPreserved()
	for path, want := range fixture.retentions {
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(actual, want) {
			t.Fatal("retained unrelated authority changed")
		}
	}
	result, err = uninstallDefaultWithConfig(context.Background(), fixture.config)
	if err != nil || result.Status != UninstallStatusUnchanged {
		t.Fatal("optional uninstall did not resume exactly")
	}
	assertTokenPreserved()
}
