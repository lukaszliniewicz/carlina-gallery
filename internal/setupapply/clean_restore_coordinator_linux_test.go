//go:build linux

package setupapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

type cleanRestoreDatabaseFake struct {
	manifest BackupManifest
	events   *[]string
	ensure   error
	restore  error
	status   RestoreDatabaseStatus
	promote  error
	promoted RestoreDatabasePromotionStatus
}

func (fake cleanRestoreDatabaseFake) EnsureCleanRestoreRole(context.Context, setup.InstallationDocument) error {
	*fake.events = append(*fake.events, "role")
	return fake.ensure
}

func (fake cleanRestoreDatabaseFake) RestoreDatabase(_ context.Context, _ setup.InstallationDocument, executable, archive *os.File,
	_ BackupManifest,
) (RestoreDatabaseResult, error) {
	*fake.events = append(*fake.events, "restore")
	if executable == nil || archive == nil {
		return RestoreDatabaseResult{}, ErrRestoreConflict
	}
	if fake.restore != nil {
		return RestoreDatabaseResult{}, fake.restore
	}
	return RestoreDatabaseResult{Status: fake.status, Facts: restoreFactsForCleanCoordinatorTest(fake.manifest)}, nil
}

func (fake cleanRestoreDatabaseFake) PromoteCleanDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File,
	BackupManifest,
) (RestoreDatabasePromotionResult, error) {
	*fake.events = append(*fake.events, "promote-db")
	if fake.promote != nil {
		return RestoreDatabasePromotionResult{}, fake.promote
	}
	return RestoreDatabasePromotionResult{Status: fake.promoted, Facts: restoreFactsForCleanCoordinatorTest(fake.manifest)}, nil
}

func restoreFactsForCleanCoordinatorTest(manifest BackupManifest) RestoreDatabaseFacts {
	return RestoreDatabaseFacts{InstallationID: manifest.InstallationID, SchemaVersion: manifest.SchemaVersion,
		MigrationDigest: manifest.MigrationDigest, CredentialGeneration: manifest.CredentialGeneration,
		ActiveKeyID: manifest.ActiveKeyID, Extensions: append([]BackupExtension(nil), manifest.Extensions...)}
}

func TestPrepareCleanRestoreCoordinatorStagesOnlyAndResumesExactly(t *testing.T) {
	fixture := newCleanRestoreCoordinatorFixture(t)
	events := []string{}
	fake := cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared}
	config := cleanRestoreCoordinatorConfig{authority: fixture.config, controller: fake}
	locks := 0
	acquire := config.authority.admission.publisher.acquireLock
	config.authority.admission.publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
		locks++
		return acquire(ctx)
	}
	config.publish = func(ctx context.Context, backup authenticatedCleanRestore, stateBytes []byte, stateVersion unix.Stat_t,
		state setup.ReleaseState, publisher releasePublisherConfig,
	) (ReleasePublishResult, error) {
		events = append(events, "publish")
		return publishCleanRestorePreparedReleaseLocked(ctx, backup, stateBytes, stateVersion, state, publisher)
	}

	result, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config)
	if err != nil || result != (cleanRestorePreparationResult{Database: RestoreDatabasePrepared, Files: RestoreStageCompleted}) {
		t.Fatalf("first prepare result/error = %#v/%v", result, err)
	}
	if locks != 1 || !reflect.DeepEqual(events, []string{"role", "publish", "restore"}) {
		t.Fatalf("first lock/events = %d/%#v, want 1/[role publish restore]", locks, events)
	}
	assertCleanRestoreCoordinatorPrepared(t, fixture)

	events = nil
	fake.status = RestoreDatabaseUnchanged
	config.controller = fake
	result, err = prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config)
	if err != nil || result != (cleanRestorePreparationResult{Database: RestoreDatabaseUnchanged, Files: RestoreStageCompleted}) {
		t.Fatalf("rerun prepare result/error = %#v/%v", result, err)
	}
	if locks != 2 || !reflect.DeepEqual(events, []string{"role", "publish", "restore"}) {
		t.Fatalf("rerun lock/events = %d/%#v, want 2/[role publish restore]", locks, events)
	}
	assertCleanRestoreCoordinatorPrepared(t, fixture)
}

func TestPrepareCleanRestoreCoordinatorRejectsExistingCurrentBeforeDatabaseMutation(t *testing.T) {
	fixture := newCleanRestoreCoordinatorFixture(t)
	if err := os.MkdirAll(filepath.Dir(fixture.plan.Authority.Installation.CurrentReleaseLink), publishDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/not-this-backup", fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	events := []string{}
	result, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		cleanRestoreCoordinatorConfig{authority: fixture.config, controller: cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared}})
	if result != (cleanRestorePreparationResult{}) || !errors.Is(err, ErrConflict) || len(events) != 0 {
		t.Fatalf("current conflict result/error/events = %#v/%v/%#v", result, err, events)
	}
	if _, err := os.Lstat(cleanRestoreAuthorityMarkerPath(t, fixture)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current preflight wrote authority marker: %v", err)
	}
	if _, err := os.Lstat(fixture.plan.Authority.Installation.ReleaseStateFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("current preflight wrote release state: %v", err)
	}
}

func TestPrepareCleanRestoreCoordinatorRoleFailureLeavesNoReleaseStateCandidateOrTree(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{name: "conflict", err: ErrConflict, want: ErrConflict},
		{name: "unavailable", err: errors.New("injected role transport failure"), want: ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreCoordinatorFixture(t)
			events := []string{}
			_, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
				cleanRestoreCoordinatorConfig{authority: fixture.config, controller: cleanRestoreDatabaseFake{
					manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared, ensure: test.err,
				}})
			if !errors.Is(err, test.want) || !reflect.DeepEqual(events, []string{"role"}) {
				t.Fatalf("role failure/error events = %v/%#v, want %v/[role]", err, events, test.want)
			}
			if _, statErr := os.Lstat(fixture.plan.Authority.Installation.ReleaseStateFile); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("role failure persisted a release state: %v", statErr)
			}
			if _, statErr := os.Lstat(filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, fixture.manifest.ReleaseRevision)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("role failure published a release tree: %v", statErr)
			}
			stage := filepath.Join(fixture.plan.Authority.Installation.DataRoot,
				".managed-originals.restore-"+strings.ReplaceAll(fixture.manifest.BackupID, "-", ""))
			if _, statErr := os.Lstat(stage); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("role failure staged managed originals: %v", statErr)
			}
		})
	}
}

func TestPrepareCleanRestoreCoordinatorResumesMarkerPartialBeforeState(t *testing.T) {
	fixture := newCleanRestoreCoordinatorFixture(t)
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		fixture.config.admission)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := bootstrapCleanRestoreAuthorityLocked(context.Background(), backup, fixture.config); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fixture.plan.Authority.Installation.ActiveKeyFile); err != nil {
		t.Fatal(err)
	}
	events := []string{}
	if _, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		cleanRestoreCoordinatorConfig{authority: fixture.config, controller: cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared}}); err != nil {
		t.Fatalf("partial authority resume error = %v", err)
	}
	assertCleanRestoreCoordinatorPrepared(t, fixture)
}

func TestPrepareCleanRestoreCoordinatorRejectsDifferentPreparedCandidate(t *testing.T) {
	fixture := newCleanRestoreCoordinatorFixture(t)
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		fixture.config.admission)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := bootstrapCleanRestoreAuthorityLocked(context.Background(), backup, fixture.config); err != nil {
		t.Fatal(err)
	}
	different, err := setup.SealReleaseState(setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 1,
		Candidate: &setup.CandidateRelease{Revision: fixture.manifest.ReleaseRevision, ManifestSHA256: strings.Repeat("0", 64),
			SchemaMin: fixture.manifest.SchemaVersion, SchemaMax: fixture.manifest.SchemaVersion,
			PreparedAt: time.Date(2026, 8, 13, 11, 0, 0, 0, time.UTC), OperationID: "7f4b173b-31f1-432e-a0b4-45892a04cc75",
			Purpose: setup.CandidatePurposeRestore, Phase: setup.CandidatePhasePrepared}})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(different)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.plan.Authority.Installation.ReleaseStateFile, encoded, authorityFileMode); err != nil {
		t.Fatalf("write conflicting candidate: %v", err)
	}
	events := []string{}
	if _, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		cleanRestoreCoordinatorConfig{authority: fixture.config, controller: cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("different candidate error = %v, want conflict", err)
	}
	if len(events) != 0 {
		t.Fatalf("different candidate events = %#v, want no database mutation on state preflight", events)
	}
	actual := readTransitionFixtureState(t, fixture.plan)
	if actual.Digest != different.Digest || actual.Candidate == nil || actual.Candidate.ManifestSHA256 != different.Candidate.ManifestSHA256 {
		t.Fatalf("different candidate was changed: %#v", actual)
	}
}

func TestPrepareCleanRestoreCoordinatorResumesAfterPublishedCandidateDatabaseFailure(t *testing.T) {
	fixture := newCleanRestoreCoordinatorFixture(t)
	events := []string{}
	failing := cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared, restore: errors.New("injected database staging failure")}
	if _, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		cleanRestoreCoordinatorConfig{authority: fixture.config, controller: failing}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("database staging failure = %v, want unavailable", err)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Generation != 1 || state.Candidate == nil || state.Candidate.Purpose != setup.CandidatePurposeRestore || state.Candidate.Phase != setup.CandidatePhasePrepared {
		t.Fatalf("failed staging did not retain the exact prepared candidate: %#v", state)
	}
	if _, err := os.Lstat(filepath.Join(fixture.plan.Authority.Installation.ReleaseRoot, fixture.manifest.ReleaseRevision)); err != nil {
		t.Fatalf("failed staging removed immutable release tree: %v", err)
	}
	events = nil
	if _, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
		cleanRestoreCoordinatorConfig{authority: fixture.config, controller: cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabaseUnchanged}}); err != nil {
		t.Fatalf("database staging resume error = %v", err)
	}
	if !reflect.DeepEqual(events, []string{"role", "restore"}) {
		t.Fatalf("database staging resume events = %#v", events)
	}
	assertCleanRestoreCoordinatorPrepared(t, fixture)
}

func TestRestoreCleanHostCompletesAndRerunsAcceptedState(t *testing.T) {
	fixture, config, events := newCleanRestoreFullFixture(t)
	locks := 0
	acquire := config.prepare.authority.admission.publisher.acquireLock
	config.prepare.authority.admission.publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
		locks++
		return acquire(ctx)
	}
	result, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config)
	if err != nil || result != (RestoreResult{BackupID: fixture.manifest.BackupID, Database: RestoreStageCompleted, Files: RestoreStageCompleted,
		Release: RestoreStageCompleted, Lifecycle: RestoreStageCompleted}) {
		t.Fatalf("full clean restore result/error = %#v/%v", result, err)
	}
	wantEvents := []string{"role", "restore", "media", "stop", "media", "promote-db", "reload", "enable", "start", "ready", "media", "ready"}
	if locks != 1 || !reflect.DeepEqual(*events, wantEvents) {
		t.Fatalf("full clean restore locks/events = %d/%#v", locks, *events)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Current == nil || state.Previous != nil || state.Candidate != nil || state.Current.OperationID != fixture.manifest.BackupID ||
		!publishRecordMatches(state.Current, fixture.manifestToReleaseManifest(t), fixture.manifest.ReleaseManifestSHA256) {
		t.Fatalf("accepted clean restore state = %#v", state)
	}
	if _, err := os.Lstat(fixture.plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatalf("accepted clean restore did not publish current link: %v", err)
	}
	retained := filepath.Join(fixture.plan.Authority.Installation.DataRoot,
		"managed-originals.retained-"+strings.ReplaceAll(fixture.manifest.BackupID, "-", ""))
	if _, err := os.Lstat(retained); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean restore retained managed originals: %v", err)
	}

	*events = nil
	result, err = restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config)
	if err != nil || result != (RestoreResult{BackupID: fixture.manifest.BackupID, Database: RestoreStageCompleted, Files: RestoreStageCompleted,
		Release: RestoreStageCompleted, Lifecycle: RestoreStageCompleted}) || len(*events) != 0 || locks != 2 {
		t.Fatalf("accepted rerun result/error/locks/events = %#v/%v/%d/%#v", result, err, locks, *events)
	}
}

func TestRestoreCleanHostRejectsLaterGenerationAsCleanAcceptance(t *testing.T) {
	fixture, config, events := newCleanRestoreFullFixture(t)
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
		t.Fatalf("initial clean restore = %v", err)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	state.Generation++
	state, err := setup.SealReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.plan.Authority.Installation.ReleaseStateFile, encoded, authorityFileMode); err != nil {
		t.Fatal(err)
	}
	*events = nil
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("later generation clean restore = %v, want conflict", err)
	}
	if len(*events) != 0 {
		t.Fatalf("later generation clean restore events = %#v, want none", *events)
	}
}

func TestCleanRestoreProgressRejectsNoncanonicalCandidateGenerations(t *testing.T) {
	for _, test := range []struct {
		name       string
		phase      setup.CandidatePhase
		generation uint64
	}{
		{name: "prepared", phase: setup.CandidatePhasePrepared, generation: 2},
		{name: "switched", phase: setup.CandidatePhaseSwitched, generation: 3},
		{name: "ready", phase: setup.CandidatePhaseReady, generation: 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCleanRestoreCoordinatorFixture(t)
			events := []string{}
			if _, err := prepareCleanRestoreCoordinatorWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory,
				cleanRestoreCoordinatorConfig{authority: fixture.config, controller: cleanRestoreDatabaseFake{
					manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared,
				}}); err != nil {
				t.Fatal(err)
			}
			state := readTransitionFixtureState(t, fixture.plan)
			state.Generation = test.generation
			state.Candidate.Phase = test.phase
			writeCleanRestoreState(t, fixture, state)
			backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath,
				fixture.releaseDirectory, fixture.config.admission)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if _, _, err := cleanRestoreProgressLocked(backup, fixture.publisher); !errors.Is(err, ErrConflict) {
				t.Fatalf("noncanonical %s generation = %v, want conflict", test.name, err)
			}
		})
	}
}

func TestRestoreCleanHostRejectsFreshPreexistingRuntimeUnit(t *testing.T) {
	fixture, config, events := newCleanRestoreFullFixture(t)
	path := filepath.Join(fixture.plan.Authority.Installation.UnitDirectory, runtimeAPIUnitName)
	want := []byte("[Unit]\nDescription=not the admitted unit\n")
	if err := os.WriteFile(path, want, runtimeUnitMode); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("fresh preexisting unit = %v, want conflict", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
		t.Fatalf("fresh preexisting unit changed = %q/%v", got, err)
	}
	if len(*events) != 0 {
		t.Fatalf("fresh preexisting unit events = %#v, want none", *events)
	}
	if _, err := os.Lstat(cleanRestoreAuthorityMarkerPath(t, fixture)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh preexisting unit wrote marker: %v", err)
	}
}

func TestRestoreCleanHostRejectsRuntimeArtifactsBeforePreparedCandidate(t *testing.T) {
	fixture, config, events := newCleanRestoreFullFixture(t)
	backup, cleanup, err := authenticateCleanRestoreBundleWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath,
		fixture.releaseDirectory, fixture.config.admission)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := bootstrapCleanRestoreAuthorityLocked(context.Background(), backup, fixture.config); err != nil {
		t.Fatal(err)
	}
	if err := persistCleanRestoreGenesisState(context.Background(), backup, fixture.config); err != nil {
		t.Fatal(err)
	}
	if _, err := convergeRuntimeFilesLocked(context.Background(), fixture.plan, config.runtime); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrConflict) {
		t.Fatalf("out-of-order runtime artifacts = %v, want conflict", err)
	}
	if len(*events) != 0 {
		t.Fatalf("out-of-order runtime events = %#v, want none", *events)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Generation != 0 || state.Candidate != nil || state.Current != nil || state.Previous != nil {
		t.Fatalf("out-of-order runtime changed genesis state: %#v", state)
	}
}

func TestRestoreCleanHostResumesPromotionAndProofPending(t *testing.T) {
	fixture, config, events := newCleanRestoreFullFixture(t)
	controller := config.prepare.controller.(cleanRestoreDatabaseFake)
	controller.promote = errors.New("injected clean database promotion failure")
	config.prepare.controller = controller
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("promotion failure = %v, want unavailable", err)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseSwitched || state.Current != nil {
		t.Fatalf("promotion failure state = %#v", state)
	}
	controller.promote = nil
	controller.promoted = RestoreDatabasePromoted
	config.prepare.controller = controller
	*events = nil
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
		t.Fatalf("promotion resume = %v", err)
	}
	state = readTransitionFixtureState(t, fixture.plan)
	if state.Current == nil || state.Candidate != nil {
		t.Fatalf("promotion resume not accepted: %#v", state)
	}

	fixture, config, _ = newCleanRestoreFullFixture(t)
	config.issuer = bootstrapProofIssuerFunc(func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
		return BootstrapProofIssueResult{Status: BootstrapProofIssueStatusPending}, nil
	})
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrBootstrapPending) {
		t.Fatalf("proof pending = %v, want bootstrap pending", err)
	}
	state = readTransitionFixtureState(t, fixture.plan)
	if state.Current == nil || state.Candidate != nil {
		t.Fatalf("proof pending changed accepted state: %#v", state)
	}
}

func TestRestoreCleanHostRuntimeConflictDoesNotSwitchOrPromote(t *testing.T) {
	fixture, config, events := newCleanRestoreFullFixture(t)
	config.runtime.write = func(*os.File, []byte) error { return errors.New("injected runtime write failure") }
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("runtime failure = %v, want unavailable", err)
	}
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhasePrepared || state.Current != nil {
		t.Fatalf("runtime failure state = %#v", state)
	}
	for _, event := range *events {
		if event == "stop" || event == "promote-db" {
			t.Fatalf("runtime failure performed later stage %q: %#v", event, *events)
		}
	}
}

func TestRestoreCleanHostResumesAfterLinkAndStateDurabilityAmbiguities(t *testing.T) {
	for _, test := range []struct {
		name        string
		failAt      int
		assertState func(*testing.T, setup.ReleaseState)
	}{
		{name: "link then switched state", failAt: 1, assertState: func(t *testing.T, state setup.ReleaseState) {
			t.Helper()
			if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseSwitched || state.Current != nil {
				t.Fatalf("switched ambiguity state = %#v", state)
			}
		}},
		{name: "ready state", failAt: 2, assertState: func(t *testing.T, state setup.ReleaseState) {
			t.Helper()
			if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseReady || state.Current != nil {
				t.Fatalf("ready ambiguity state = %#v", state)
			}
		}},
		{name: "accepted state", failAt: 3, assertState: func(t *testing.T, state setup.ReleaseState) {
			t.Helper()
			if state.Current == nil || state.Candidate != nil || state.Previous != nil {
				t.Fatalf("accepted ambiguity state = %#v", state)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, config, _ := newCleanRestoreFullFixture(t)
			originalSync := config.transition.publisher.syncDirectory
			stateParent := filepath.Dir(fixture.plan.Authority.Installation.ReleaseStateFile)
			stateSyncs := 0
			failed := false
			config.transition.publisher.syncDirectory = func(fd int) error {
				if target, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil && target == stateParent {
					stateSyncs++
					if stateSyncs >= test.failAt {
						failed = true
						return unix.EIO
					}
				}
				return originalSync(fd)
			}

			if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("durability ambiguity = %v, want unavailable", err)
			}
			if !failed {
				t.Fatal("state-parent durability boundary was not exercised")
			}
			test.assertState(t, readTransitionFixtureState(t, fixture.plan))
			if test.failAt == 1 {
				assertTransitionLink(t, fixture.plan.Authority.Installation.CurrentReleaseLink,
					transitionRelativeTarget(t, fixture.plan, fixture.manifest.ReleaseRevision))
			}

			config.transition.publisher.syncDirectory = originalSync
			result, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config)
			if err != nil || result != (RestoreResult{BackupID: fixture.manifest.BackupID, Database: RestoreStageCompleted, Files: RestoreStageCompleted,
				Release: RestoreStageCompleted, Lifecycle: RestoreStageCompleted}) {
				t.Fatalf("durability ambiguity resume = %#v/%v", result, err)
			}
			state := readTransitionFixtureState(t, fixture.plan)
			if state.Current == nil || state.Candidate != nil || state.Previous != nil {
				t.Fatalf("durability ambiguity resume did not accept: %#v", state)
			}
		})
	}
}

func TestRestoreCleanHostResumesServiceAndReadinessFailures(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		fixture, config, _ := newCleanRestoreFullFixture(t)
		lifecycle := config.lifecycle.(recoveryLifecycleFake)
		lifecycle.fail["start"] = errors.New("injected service start failure")
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrRestorePending) {
			t.Fatalf("start failure = %v, want restore pending", err)
		}
		assertCleanRestoreSwitched(t, fixture)
		delete(lifecycle.fail, "start")
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
			t.Fatalf("start resume = %v", err)
		}
		assertCleanRestoreAccepted(t, fixture)
	})

	t.Run("readiness", func(t *testing.T) {
		fixture, config, _ := newCleanRestoreFullFixture(t)
		failReadiness := true
		config.readiness = func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
			if failReadiness {
				return CandidateReadinessResult{}, errors.New("injected readiness failure")
			}
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		}
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("readiness failure = %v, want unavailable", err)
		}
		assertCleanRestoreSwitched(t, fixture)
		failReadiness = false
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
			t.Fatalf("readiness resume = %v", err)
		}
		assertCleanRestoreAccepted(t, fixture)
	})
}

func TestRestoreCleanHostRepeatsMediaAndReadinessImmediatelyBeforeAcceptance(t *testing.T) {
	t.Run("media", func(t *testing.T) {
		fixture, config, _ := newCleanRestoreFullFixture(t)
		qualifications := 0
		failFinal := true
		config.media.qualify = func(context.Context, InitialPlan) error {
			qualifications++
			if failFinal && qualifications == 3 {
				return errors.New("injected final media failure")
			}
			return nil
		}
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("final media failure = %v, want unavailable", err)
		}
		state := readTransitionFixtureState(t, fixture.plan)
		if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseReady || state.Current != nil {
			t.Fatalf("final media failure state = %#v", state)
		}
		failFinal = false
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
			t.Fatalf("final media retry = %v", err)
		}
		assertCleanRestoreAccepted(t, fixture)
	})

	t.Run("readiness", func(t *testing.T) {
		fixture, config, _ := newCleanRestoreFullFixture(t)
		checks := 0
		failFinal := true
		config.readiness = func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
			checks++
			if failFinal && checks == 2 {
				return CandidateReadinessResult{}, errors.New("injected final readiness failure")
			}
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		}
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("final readiness failure = %v, want unavailable", err)
		}
		state := readTransitionFixtureState(t, fixture.plan)
		if state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseReady || state.Current != nil {
			t.Fatalf("final readiness failure state = %#v", state)
		}
		failFinal = false
		if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
			t.Fatalf("final readiness retry = %v", err)
		}
		assertCleanRestoreAccepted(t, fixture)
	})
}

func TestRestoreCleanHostResumesExactPendingBootstrapProofTemporary(t *testing.T) {
	fixture, config, _ := newCleanRestoreFullFixture(t)
	issues := 0
	config.issuer = bootstrapProofIssuerFunc(func(_ context.Context, _ setup.InstallationDocument, _ *os.File, sink *os.File) (BootstrapProofIssueResult, error) {
		issues++
		if _, err := sink.Write([]byte(bootstrapProofFixtureToken)); err != nil {
			t.Fatal(err)
		}
		if err := sink.Sync(); err != nil {
			t.Fatal(err)
		}
		return BootstrapProofIssueResult{}, errors.New("injected issuer acknowledgement loss")
	})
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrBootstrapPending) {
		t.Fatalf("proof issue ambiguity = %v, want bootstrap pending", err)
	}
	if issues != 1 {
		t.Fatalf("proof issue calls = %d, want 1", issues)
	}
	assertCleanRestoreAccepted(t, fixture)
	temporary := filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofTemporaryName(fixture.manifest.BackupID))
	assertBootstrapProofArtifact(t, temporary, fixture.publisher.root, bootstrapProofFixtureToken)

	config.issuer = bootstrapProofIssuerFunc(func(context.Context, setup.InstallationDocument, *os.File, *os.File) (BootstrapProofIssueResult, error) {
		t.Fatal("exact pending bootstrap proof must be recovered, not issued again")
		return BootstrapProofIssueResult{}, nil
	})
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
		t.Fatalf("proof temporary resume = %v", err)
	}
	assertBootstrapProofArtifact(t, filepath.Join(fixture.plan.Authority.Installation.RecoveryDirectory, bootstrapProofFilename), fixture.publisher.root, bootstrapProofFixtureToken)
	if _, err := os.Lstat(temporary); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered proof temporary remains: %v", err)
	}
}

func assertCleanRestoreSwitched(t *testing.T, fixture cleanRestoreAuthorityFixture) {
	t.Helper()
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Current != nil || state.Candidate == nil || state.Candidate.Phase != setup.CandidatePhaseSwitched {
		t.Fatalf("clean restore switched state = %#v", state)
	}
}

func assertCleanRestoreAccepted(t *testing.T, fixture cleanRestoreAuthorityFixture) {
	t.Helper()
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Current == nil || state.Previous != nil || state.Candidate != nil || state.Current.OperationID != fixture.manifest.BackupID {
		t.Fatalf("clean restore accepted state = %#v", state)
	}
}

func newCleanRestoreFullFixture(t *testing.T) (cleanRestoreAuthorityFixture, cleanRestoreFullConfig, *[]string) {
	t.Helper()
	fixture := newCleanRestoreCoordinatorFixture(t)
	document := fixture.plan.Authority.Installation
	for _, parent := range []string{filepath.Dir(document.EnvironmentFile), document.UnitDirectory} {
		if err := os.MkdirAll(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, configurationDirectoryMode); err != nil {
			t.Fatal(err)
		}
	}
	events := []string{}
	temporary := 0
	runtime := runtimeFilesConfig{
		isRoot: func() bool { return true }, anchor: fixture.publisher.anchor, root: fixture.publisher.root,
		acquireLock: fixture.publisher.acquireLock, write: writeAll, syncFile: unix.Fsync, syncDirectory: unix.Fsync,
		renameNoReplace: renameNoReplace, renameReplace: unix.Renameat,
		temporaryName: func() (string, error) { temporary++; return ".clean-runtime-" + strconv.Itoa(temporary), nil },
	}
	runner := &fakeMediaStackRunner{observations: []mediaStackObservation{
		mediaStackExact, mediaStackExact, mediaStackExact, mediaStackExact,
		mediaStackExact, mediaStackExact, mediaStackExact, mediaStackExact,
		mediaStackExact, mediaStackExact, mediaStackExact, mediaStackExact,
	}}
	runner.verifyFn = func(context.Context, mediaStackRunRequest) { events = append(events, "media") }
	media := mediaStackConfig{isRoot: func() bool { return true }, publisher: fixture.publisher, runner: runner,
		qualify: func(context.Context, InitialPlan) error { return nil }, timeout: time.Second}
	transition := releaseTransitionConfig{publisher: fixture.publisher,
		temporaryName: func(operationID string) (string, error) { return transitionTemporaryName(operationID) }, createSymlink: unix.Symlinkat}
	controller := cleanRestoreDatabaseFake{manifest: fixture.manifest, events: &events, status: RestoreDatabasePrepared,
		promoted: RestoreDatabasePromoted}
	config := cleanRestoreFullConfig{
		prepare: cleanRestoreCoordinatorConfig{authority: fixture.config, controller: controller,
			verifyAuthority: func(ctx context.Context, backup authenticatedCleanRestore, authority cleanRestoreAuthorityConfig) (userObservation, error) {
				return verifyCleanRestoreAuthorityForRuntimeResume(ctx, backup, authority, runtime)
			}},
		lifecycle: recoveryLifecycleFake{events: &events, fail: map[string]error{}}, media: media, runtime: runtime, transition: transition,
		readiness: func(context.Context, InitialPlan, string) (CandidateReadinessResult, error) {
			events = append(events, "ready")
			return CandidateReadinessResult{Status: CandidateReadinessStatusReady}, nil
		},
		now: func() time.Time { return time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC) },
		bootstrap: bootstrapProofConfig{publisher: fixture.publisher, openSink: openBootstrapProofSink,
			unlink: func(parent int, name string) error { return unix.Unlinkat(parent, name, 0) }},
	}
	return fixture, config, &events
}

func newCleanRestoreCoordinatorFixture(t *testing.T) cleanRestoreAuthorityFixture {
	t.Helper()
	fixture := newCleanRestoreAuthorityFixture(t, false)
	for _, path := range []string{fixture.plan.Authority.Installation.CurrentReleaseLink, fixture.plan.Authority.Installation.ReleaseRoot} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	return fixture
}

func assertCleanRestoreCoordinatorPrepared(t *testing.T, fixture cleanRestoreAuthorityFixture) {
	t.Helper()
	state := readTransitionFixtureState(t, fixture.plan)
	if state.Generation != 1 || state.Current != nil || state.Previous != nil || state.Candidate == nil ||
		!publishCandidateMatches(state.Candidate, fixture.manifestToReleaseManifest(t), fixture.manifest.ReleaseManifestSHA256, fixture.manifest.BackupID, setup.CandidatePurposeRestore) ||
		state.Candidate.Phase != setup.CandidatePhasePrepared {
		t.Fatalf("prepared clean release state = %#v", state)
	}
	if _, err := os.Lstat(fixture.plan.Authority.Installation.CurrentReleaseLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preparation created current link: %v", err)
	}
	if err := verifyPublishTarget(context.Background(), fixture.plan.Authority.Installation.ReleaseRoot, fixture.manifest.ReleaseRevision,
		mustReadCleanReleaseManifest(t, fixture), mustReadCleanReleaseSignature(t, fixture), fixture.manifestToReleaseManifest(t), fixture.publisher); !err {
		t.Fatal("prepared release tree was not exact")
	}
	stage := filepath.Join(fixture.plan.Authority.Installation.DataRoot,
		".managed-originals.restore-"+strings.ReplaceAll(fixture.manifest.BackupID, "-", ""))
	if info, err := os.Stat(stage); err != nil || !info.IsDir() {
		t.Fatalf("managed-originals stage stat = %#v/%v", info, err)
	}
}

func writeCleanRestoreState(t *testing.T, fixture cleanRestoreAuthorityFixture, state setup.ReleaseState) {
	t.Helper()
	sealed, err := setup.SealReleaseState(state)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := setup.MarshalReleaseState(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.plan.Authority.Installation.ReleaseStateFile, encoded, authorityFileMode); err != nil {
		t.Fatal(err)
	}
}

func (fixture cleanRestoreAuthorityFixture) manifestToReleaseManifest(t *testing.T) setup.ReleaseManifest {
	t.Helper()
	manifest, err := setup.ParseReleaseManifest(mustReadCleanReleaseManifest(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func mustReadCleanReleaseManifest(t *testing.T, fixture cleanRestoreAuthorityFixture) []byte {
	t.Helper()
	value, err := os.ReadFile(filepath.Join(fixture.releaseDirectory, setup.ReleaseManifestFilename))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func mustReadCleanReleaseSignature(t *testing.T, fixture cleanRestoreAuthorityFixture) []byte {
	t.Helper()
	value, err := os.ReadFile(filepath.Join(fixture.releaseDirectory, setup.ReleaseManifestSignatureFilename))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestCleanRestorePendingCPUConvergesBeforePromotionAndKeepsToken(t *testing.T) {
	for _, phase := range []setup.CandidatePhase{setup.CandidatePhaseSwitched, setup.CandidatePhaseReady} {
		t.Run(string(phase), func(t *testing.T) {
			fixture, config, events := newCleanRestoreFullFixture(t)
			enableCleanRestoreLocalAI(t, &fixture)
			present := false
			installs := 0
			config.installLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
				installs++
				present = true
				return InitialApplyStageCompleted, nil
			}
			config.verifyLocalAI = func(context.Context) error {
				if !present {
					t.Fatal("verification preceded payload reconstruction")
				}
				return nil
			}
			lifecycle := config.lifecycle.(recoveryLifecycleFake)
			lifecycle.fail["start"] = ErrUnavailable
			if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrRestorePending) {
				t.Fatalf("initial interruption=%v", err)
			}
			assertCleanRestoreSwitched(t, fixture)
			delete(lifecycle.fail, "start")
			if phase == setup.CandidatePhaseReady {
				state := readTransitionFixtureState(t, fixture.plan)
				state.Generation++
				state.Candidate = candidateToPhase(t, state.Candidate, phase)
				writeCleanRestoreState(t, fixture, state)
			}
			tokenPath := managedCPUKeyPath(fixture.plan.Authority.Installation)
			before, err := os.Stat(tokenPath)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate loss of only the regenerable payload between invocations.
			present = false
			installs = 0
			*events = nil
			config.installLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
				installs++
				return InitialApplyStageNotApplicable, ErrUnavailable
			}
			if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("install failure=%v", err)
			}
			if installs != 1 {
				t.Fatal("pending restore did not attempt CPU convergence")
			}
			for _, event := range *events {
				if event == "promote-db" || event == "reload" || event == "enable" || event == "start" {
					t.Fatal("CPU install failure reached promotion or lifecycle")
				}
			}
			assertRecoveryTokenPreserved(t, tokenPath, before)
			installs = 0
			*events = nil
			config.installLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
				installs++
				present = true
				return InitialApplyStageCompleted, nil
			}
			if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
				t.Fatalf("pending CPU resume=%v", err)
			}
			if installs != 1 || !present {
				t.Fatal("pending restore omitted CPU convergence")
			}
			assertCleanRestoreAccepted(t, fixture)
			assertRecoveryTokenPreserved(t, tokenPath, before)
		})
	}
}

func TestCleanRestoreWithoutCPUDoesNotInvokePayloadConvergence(t *testing.T) {
	fixture, config, _ := newCleanRestoreFullFixture(t)
	config.installLocalAI = func(context.Context) (InitialApplyStageStatus, error) {
		t.Fatal("disabled restore invoked CPU install")
		return InitialApplyStageNotApplicable, ErrUnavailable
	}
	config.verifyLocalAI = func(context.Context) error {
		t.Fatal("disabled restore invoked CPU verification")
		return ErrUnavailable
	}
	if _, err := restoreCleanHostWithConfig(context.Background(), fixture.bundlePath, fixture.receiptPath, fixture.releaseDirectory, config); err != nil {
		t.Fatal(err)
	}
}
