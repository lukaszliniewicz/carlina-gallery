//go:build linux

package setupapply

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
)

const (
	testBackupID       = "44444444-4444-4444-8444-444444444444"
	testInstallationID = "55555555-5555-4555-8555-555555555555"
)

type backupArchiverFake struct {
	facts BackupDatabaseFacts
	calls int
}

type backupDatabaseRestorerFake struct {
	manifest BackupManifest
	calls    int
	result   RestoreDatabaseResult
}

type backupDatabaseControllerFake struct {
	events *[]string
	facts  RestoreDatabaseFacts
}

func (fake backupDatabaseControllerFake) RestoreDatabase(_ context.Context, _ setup.InstallationDocument, _, _ *os.File,
	_ BackupManifest) (RestoreDatabaseResult, error) {
	*fake.events = append(*fake.events, "prepare")
	return RestoreDatabaseResult{Status: RestoreDatabasePrepared, Facts: fake.facts}, nil
}

func (fake backupDatabaseControllerFake) PromoteDatabase(_ context.Context, _ setup.InstallationDocument, _, _ *os.File,
	_ BackupManifest) (RestoreDatabasePromotionResult, error) {
	*fake.events = append(*fake.events, "promote")
	return RestoreDatabasePromotionResult{Status: RestoreDatabasePromoted, Facts: fake.facts}, nil
}

func (fake *backupDatabaseRestorerFake) RestoreDatabase(_ context.Context, document setup.InstallationDocument,
	executable, archive *os.File, manifest BackupManifest) (RestoreDatabaseResult, error) {
	fake.calls++
	if executable == nil || archive == nil || document.Digest != manifest.SetupDigest {
		return RestoreDatabaseResult{}, ErrRestoreConflict
	}
	contents := make([]byte, len("PGDMP-test\n"))
	if _, err := archive.ReadAt(contents, 0); err != nil || string(contents) != "PGDMP-test\n" {
		return RestoreDatabaseResult{}, ErrRestoreConflict
	}
	fake.manifest = manifest
	return fake.result, nil
}

func (fake *backupArchiverFake) ArchiveDatabase(_ context.Context, _ setup.InstallationDocument, _ *os.File, destination *os.File) (BackupDatabaseFacts, error) {
	fake.calls++
	if _, err := destination.Write([]byte("PGDMP-test\n")); err != nil {
		return BackupDatabaseFacts{}, err
	}
	return fake.facts, nil
}

func TestBackupInstalledCreatesAuthenticatedProtectedBundleAndReceipt(t *testing.T) {
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); err != nil {
		t.Fatal(err)
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	acceptedAt := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
	current := &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin,
		SchemaMax: manifest.SchemaMax, AcceptedAt: acceptedAt, OperationID: testReleaseOperationID}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: current})
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}

	service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
	prepareBackupFixtureFiles(t, plan, service)
	interrupted := filepath.Join(plan.Authority.Installation.BackupRoot, ".backup-22222222-2222-4222-8222-222222222222.stage")
	if err := os.Mkdir(interrupted, backupDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(interrupted, "partial"), []byte("partial"), backupPayloadMode); err != nil {
		t.Fatal(err)
	}
	if _, err := identity.LoadCredentialKeyring(plan.Authority.Installation.ActiveKeyFile, plan.Authority.Installation.ActiveKeyID, plan.Authority.Installation.PreviousKeyManifestFile); err != nil {
		t.Fatalf("fixture keyring: %v", err)
	}
	if _, err := identity.LoadCredentialKeyReferences(plan.Authority.Installation.ActiveKeyFile, plan.Authority.Installation.ActiveKeyID, plan.Authority.Installation.PreviousKeyManifestFile); err != nil {
		t.Fatalf("fixture key references: %v", err)
	}
	receiptDirectory := filepath.Join(config.anchor, "receipts")
	if err := os.Mkdir(receiptDirectory, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(receiptDirectory, "recovery.json")
	events := make([]string, 0, 3)
	lifecycle := recoveryLifecycleFake{events: &events, fail: make(map[string]error)}
	backupConfig := backupLinuxConfig{
		publisher: config, lifecycle: lifecycle,
		observeReadiness: func(_ context.Context, _ InitialPlan, revision string) error {
			events = append(events, "ready")
			if revision != manifest.Revision {
				t.Fatalf("readiness revision = %q", revision)
			}
			return nil
		},
		now:         func() time.Time { return time.Date(2026, 8, 13, 8, 30, 0, 123000, time.UTC) },
		newID:       func() (string, error) { return testBackupID, nil },
		loadKeyring: identity.LoadCredentialKeyring, loadKeyReferences: identity.LoadCredentialKeyReferences,
		serviceIdentity: func() (userObservation, error) { return service, nil },
	}
	migrationDigest := sha256.Sum256([]byte("schema-1"))
	archiver := &backupArchiverFake{facts: BackupDatabaseFacts{InstallationID: testInstallationID, SchemaVersion: 1,
		MigrationDigest: hex.EncodeToString(migrationDigest[:]), CredentialGeneration: 1,
		ActiveKeyID: plan.Authority.Installation.ActiveKeyID,
		Extensions:  []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}}

	result, err := backupInstalledWithConfig(context.Background(), receiptPath, archiver, backupConfig)
	if err != nil {
		t.Fatalf("backup result=%#v error=%v events=%#v calls=%d", result, err, events, archiver.calls)
	}
	wantResult := BackupResult{BackupID: testBackupID, Database: BackupStageCompleted, Files: BackupStageCompleted,
		Manifest: BackupStageCompleted, Receipt: BackupStageCompleted, Lifecycle: BackupStageCompleted}
	if result != wantResult || archiver.calls != 1 {
		t.Fatalf("backup result=%#v calls=%d", result, archiver.calls)
	}
	if !reflect.DeepEqual(events, []string{"stop", "start", "ready"}) {
		t.Fatalf("lifecycle events = %#v", events)
	}

	backupRoot := filepath.Join(plan.Authority.Installation.BackupRoot, "backup-"+testBackupID)
	manifestBytes, err := os.ReadFile(filepath.Join(backupRoot, backupManifestName))
	if err != nil {
		t.Fatal(err)
	}
	sealBytes, err := os.ReadFile(filepath.Join(backupRoot, backupSealName))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.LoadCredentialKeyring(plan.Authority.Installation.ActiveKeyFile, plan.Authority.Installation.ActiveKeyID,
		plan.Authority.Installation.PreviousKeyManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenBackupManifest(keyring, manifestBytes, sealBytes)
	if err != nil {
		t.Fatal(err)
	}
	if opened.BackupID != testBackupID || opened.InstallationID != testInstallationID || opened.RestoreProtocol != backupRestoreProtocol || opened.DerivativesIncluded {
		t.Fatalf("opened backup manifest = %#v", opened)
	}
	assertBackupFixtureInventory(t, backupRoot, opened)
	if _, err := os.Stat(filepath.Join(backupRoot, "managed-originals", ".staging")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("transient managed-original staging was backed up: %v", err)
	}
	// Admission remains compatible with the first writer, which emitted this
	// exact empty transient container without manifesting any file below it.
	if err := os.Mkdir(filepath.Join(backupRoot, "managed-originals", ".staging"), backupDirectoryMode); err != nil {
		t.Fatal(err)
	}
	receiptBytes, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := ParseRecoveryReceipt(receiptBytes)
	if err != nil || receipt.BackupID != testBackupID {
		t.Fatalf("receipt=%#v err=%v", receipt, err)
	}
	expectedReceipt, err := RecoveryReceiptForManifest(opened, manifestBytes)
	if err != nil || receipt != expectedReceipt {
		t.Fatalf("receipt mismatch: got=%#v want=%#v err=%v", receipt, expectedReceipt, err)
	}
	if stages, err := filepath.Glob(filepath.Join(plan.Authority.Installation.BackupRoot, ".backup-*.stage")); err != nil || len(stages) != 0 {
		t.Fatalf("backup stages=%#v err=%v", stages, err)
	}
	inspection, err := inspectInstalledBackupWithConfig(context.Background(), backupRoot, receiptPath, backupInspectionConfig{
		publisher: config, loadKeyring: identity.LoadCredentialKeyring, loadReferences: identity.LoadCredentialKeyReferences,
		serviceIdentity: func() (userObservation, error) { return service, nil },
	})
	if err != nil || inspection != (BackupInspection{BackupID: testBackupID, SchemaVersion: 1, FileCount: len(opened.Files), TotalBytes: backupManifestTotalBytes(opened)}) {
		t.Fatalf("backup inspection=%#v err=%v", inspection, err)
	}
	restorer := &backupDatabaseRestorerFake{result: RestoreDatabaseResult{Status: RestoreDatabasePrepared, Facts: RestoreDatabaseFacts{
		InstallationID: opened.InstallationID, SchemaVersion: opened.SchemaVersion, MigrationDigest: opened.MigrationDigest,
		CredentialGeneration: opened.CredentialGeneration, ActiveKeyID: opened.ActiveKeyID,
		Extensions: append([]BackupExtension(nil), opened.Extensions...), VerifiedEnvelopeCount: 3,
	}}}
	prepared, err := prepareInstalledRestoreDatabaseWithConfig(context.Background(), backupRoot, receiptPath, restorePreparationConfig{
		inspection: backupInspectionConfig{
			publisher: config, loadKeyring: identity.LoadCredentialKeyring, loadReferences: identity.LoadCredentialKeyReferences,
			serviceIdentity: func() (userObservation, error) { return service, nil },
		},
		restorer: restorer,
	})
	if err != nil || prepared.Status != RestoreDatabasePrepared || restorer.calls != 1 || restorer.manifest.BackupID != testBackupID {
		t.Fatalf("restore preparation=%#v err=%v calls=%d manifest=%q", prepared, err, restorer.calls, restorer.manifest.BackupID)
	}
	restorer.result.Facts.InstallationID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	_, err = prepareInstalledRestoreDatabaseWithConfig(context.Background(), backupRoot, receiptPath, restorePreparationConfig{
		inspection: backupInspectionConfig{
			publisher: config, loadKeyring: identity.LoadCredentialKeyring, loadReferences: identity.LoadCredentialKeyReferences,
			serviceIdentity: func() (userObservation, error) { return service, nil },
		},
		restorer: restorer,
	})
	if !errors.Is(err, ErrRestorePending) {
		t.Fatalf("mismatched restore facts error=%v", err)
	}
	tamperedReceipt := receipt
	tamperedReceipt.ManifestSHA256 = strings.Repeat("0", sha256.Size*2)
	tamperedBytes, err := MarshalRecoveryReceipt(tamperedReceipt)
	if err != nil || os.WriteFile(receiptPath, tamperedBytes, backupPayloadMode) != nil {
		t.Fatalf("write tampered receipt: %v", err)
	}
	keyLoads := 0
	_, err = inspectInstalledBackupWithConfig(context.Background(), backupRoot, receiptPath, backupInspectionConfig{
		publisher: config,
		loadKeyring: func(string, string, string) (*identity.CredentialKeyring, error) {
			keyLoads++
			return nil, errors.New("must not load")
		},
		loadReferences: func(string, string, string) ([]identity.CredentialKeyReference, error) {
			keyLoads++
			return nil, errors.New("must not load")
		},
		serviceIdentity: func() (userObservation, error) { return service, nil },
	})
	if !errors.Is(err, ErrBackupConflict) || keyLoads != 0 {
		t.Fatalf("tampered receipt error=%v keyLoads=%d", err, keyLoads)
	}
}

func TestRestoreInstalledStopsPromotesAndRestarts(t *testing.T) {
	for _, test := range []struct {
		name             string
		managedOriginals bool
		failure          string
	}{
		{name: "database only"},
		{name: "managed originals", managedOriginals: true},
		{name: "partial stage retry", managedOriginals: true, failure: "partial"},
		{name: "exact stage retry", managedOriginals: true, failure: "exact-stage"},
		{name: "first rename ambiguity", managedOriginals: true, failure: "rename-first"},
		{name: "second rename ambiguity", managedOriginals: true, failure: "rename-second"},
		{name: "missing live tree", managedOriginals: true, failure: "missing-live"},
	} {
		t.Run(test.name, func(t *testing.T) {
			testRestoreInstalled(t, test.managedOriginals, test.failure, nil)
		})
	}
}

func TestRestoreInstalledReusesAuthenticationHeldLock(t *testing.T) {
	acquires := 0
	testRestoreInstalled(t, false, "", func(config *restoreLinuxConfig) {
		acquire := config.inspection.publisher.acquireLock
		config.inspection.publisher.acquireLock = func(ctx context.Context) (*os.File, error) {
			acquires++
			if acquires > 1 {
				return nil, errors.New("non-reentrant setup flock acquisition")
			}
			return acquire(ctx)
		}
	})
	if acquires != 1 {
		t.Fatalf("restore lock acquisitions = %d, want exactly one authentication-held flock", acquires)
	}
}

func testRestoreInstalled(t *testing.T, managedOriginals bool, failure string, configure func(*restoreLinuxConfig)) {
	t.Helper()
	plan, config, bundle, manifest, _ := newReleasePublisherFixture(t)
	if _, err := publishSignedReleaseWithConfig(context.Background(), plan, bundle, testReleaseOperationID, config); err != nil {
		t.Fatal(err)
	}
	digest, err := setup.ReleaseManifestDigest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	current := &setup.ReleaseRecord{Revision: manifest.Revision, ManifestSHA256: digest, SchemaMin: manifest.SchemaMin, SchemaMax: manifest.SchemaMax,
		AcceptedAt: time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC), OperationID: testReleaseOperationID}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 2, Current: current})
	if err := os.Symlink(transitionRelativeTarget(t, plan, current.Revision), plan.Authority.Installation.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
	prepareBackupFixtureFiles(t, plan, service)
	original := filepath.Join(plan.Authority.Installation.ManagedOriginalsRoot, "album", "photo.raw")
	if !managedOriginals {
		if err := os.Remove(original); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Dir(original)); err != nil {
			t.Fatal(err)
		}
	}
	receiptDirectory := filepath.Join(config.anchor, "restore-receipts")
	if err := os.Mkdir(receiptDirectory, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(receiptDirectory, "restore.json")
	backupEvents := []string{}
	backupConfig := backupLinuxConfig{publisher: config, lifecycle: recoveryLifecycleFake{events: &backupEvents, fail: make(map[string]error)},
		observeReadiness: func(context.Context, InitialPlan, string) error { return nil }, now: time.Now,
		newID: func() (string, error) { return testBackupID, nil }, loadKeyring: identity.LoadCredentialKeyring,
		loadKeyReferences: identity.LoadCredentialKeyReferences, serviceIdentity: func() (userObservation, error) { return service, nil }}
	migrationDigest := sha256.Sum256([]byte("schema-1"))
	archiver := &backupArchiverFake{facts: BackupDatabaseFacts{InstallationID: testInstallationID, SchemaVersion: 1,
		MigrationDigest: hex.EncodeToString(migrationDigest[:]), CredentialGeneration: 1, ActiveKeyID: plan.Authority.Installation.ActiveKeyID,
		Extensions: []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}}
	if _, err := backupInstalledWithConfig(context.Background(), receiptPath, archiver, backupConfig); err != nil {
		t.Fatal(err)
	}
	if managedOriginals {
		if err := os.WriteFile(original, []byte("newer-live-original\n"), backupPayloadMode); err != nil {
			t.Fatal(err)
		}
	}
	bundlePath := filepath.Join(plan.Authority.Installation.BackupRoot, "backup-"+testBackupID)
	restoreEvents := []string{}
	facts := RestoreDatabaseFacts{InstallationID: testInstallationID, SchemaVersion: 1, MigrationDigest: hex.EncodeToString(migrationDigest[:]),
		CredentialGeneration: 1, ActiveKeyID: plan.Authority.Installation.ActiveKeyID,
		Extensions: []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}, VerifiedEnvelopeCount: 0}
	controller := backupDatabaseControllerFake{events: &restoreEvents, facts: facts}
	restoreConfig := restoreLinuxConfig{
		inspection: backupInspectionConfig{publisher: config, loadKeyring: identity.LoadCredentialKeyring,
			loadReferences: identity.LoadCredentialKeyReferences, serviceIdentity: func() (userObservation, error) { return service, nil }},
		lifecycle: recoveryLifecycleFake{events: &restoreEvents, fail: make(map[string]error)},
		observeReadiness: func(context.Context, InitialPlan, string) error {
			restoreEvents = append(restoreEvents, "ready")
			return nil
		},
		convergeMedia: func(context.Context, InitialPlan, string) error { return nil },
		transition:    newTransitionConfig(config),
		now:           func() time.Time { return time.Date(2026, 8, 13, 10, 0, 0, 0, time.UTC) },
		controller:    controller,
	}
	if configure != nil {
		configure(&restoreConfig)
	}
	if failure == "missing-live" {
		if err := os.RemoveAll(plan.Authority.Installation.ManagedOriginalsRoot); err != nil {
			t.Fatal(err)
		}
		failedResult, failedErr := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
		if !errors.Is(failedErr, ErrRestoreConflict) || failedResult.Database != RestoreStageNotApplicable ||
			!reflect.DeepEqual(restoreEvents, []string{"prepare"}) {
			t.Fatalf("missing live result=%#v events=%#v err=%v", failedResult, restoreEvents, failedErr)
		}
		return
	}
	if failure == "partial" {
		originalSync := restoreConfig.inspection.publisher.syncFile
		failed := false
		restoreConfig.inspection.publisher.syncFile = func(fd int) error {
			if !failed {
				failed = true
				return unix.EIO
			}
			return originalSync(fd)
		}
	} else if failure == "exact-stage" {
		originalSync := restoreConfig.inspection.publisher.syncDirectory
		failed := false
		stageName := ".managed-originals.restore-" + strings.ReplaceAll(testBackupID, "-", "")
		restoreConfig.inspection.publisher.syncDirectory = func(fd int) error {
			target, _ := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
			stagedOriginal := filepath.Join(plan.Authority.Installation.DataRoot, stageName, "album", "photo.raw")
			if !failed && strings.Contains(target, stageName) {
				if _, err := os.Stat(stagedOriginal); err == nil {
					failed = true
					return unix.EIO
				}
			}
			return originalSync(fd)
		}
	} else if failure == "rename-first" || failure == "rename-second" {
		originalRename := restoreConfig.inspection.publisher.renameReplace
		wantCall := 1
		if failure == "rename-second" {
			wantCall = 2
		}
		calls := 0
		restoreConfig.inspection.publisher.renameReplace = func(oldDirectory int, oldName string, newDirectory int, newName string) error {
			calls++
			if err := originalRename(oldDirectory, oldName, newDirectory, newName); err != nil {
				return err
			}
			if calls == wantCall {
				return unix.EIO
			}
			return nil
		}
	}
	if failure != "" {
		failedResult, failedErr := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
		if !errors.Is(failedErr, ErrRestorePending) || failedResult.Lifecycle != RestoreStageNotApplicable {
			t.Fatalf("interrupted restore result=%#v err=%v", failedResult, failedErr)
		}
		if failure == "partial" {
			partial := filepath.Join(plan.Authority.Installation.DataRoot,
				".managed-originals.restore-"+strings.ReplaceAll(testBackupID, "-", ""), "album", "photo.raw")
			if err := os.WriteFile(partial, []byte("partial"), backupPayloadMode); err != nil {
				t.Fatal(err)
			}
		}
		restoreConfig.inspection.publisher = config
		restoreEvents = nil
	}
	result, err := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
	if err != nil || result.Database != RestoreStageCompleted || result.Lifecycle != RestoreStageCompleted || result.BackupID != testBackupID {
		t.Fatalf("restore result=%#v err=%v", result, err)
	}
	if !reflect.DeepEqual(restoreEvents, []string{"prepare", "stop", "promote", "reload", "enable", "start", "ready"}) {
		t.Fatalf("restore events=%#v", restoreEvents)
	}
	stagingEntries, err := os.ReadDir(filepath.Join(plan.Authority.Installation.ManagedOriginalsRoot, ".staging"))
	if err != nil || len(stagingEntries) != 0 {
		t.Fatalf("restored staging entries=%d err=%v", len(stagingEntries), err)
	}
	retainedRoot := filepath.Join(plan.Authority.Installation.DataRoot,
		"managed-originals.retained-"+strings.ReplaceAll(testBackupID, "-", ""))
	if managedOriginals {
		restored, readErr := os.ReadFile(original)
		retained, retainedErr := os.ReadFile(filepath.Join(retainedRoot, "album", "photo.raw"))
		if readErr != nil || retainedErr != nil || string(restored) != "managed-original\n" || string(retained) != "newer-live-original\n" {
			t.Fatalf("restored=%q retained=%q readErr=%v retainedErr=%v", restored, retained, readErr, retainedErr)
		}
		restoreEvents = nil
		rerun, rerunErr := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
		if rerunErr != nil || rerun.Files != RestoreStageCompleted || rerun.Lifecycle != RestoreStageCompleted {
			t.Fatalf("restore rerun=%#v err=%v", rerun, rerunErr)
		}
		after, afterErr := os.ReadFile(original)
		if afterErr != nil || string(after) != "managed-original\n" {
			t.Fatalf("restored rerun contents=%q err=%v", after, afterErr)
		}
	}
}

func TestRestoreInstalledHistoricalReleaseAcceptsAndReruns(t *testing.T) {
	fixture := newUpdateSelectionFixtureWithCandidateSchema(t, 2, 2)
	plan, publisher := fixture.plan, fixture.publisher
	document := plan.Authority.Installation
	if err := os.Symlink(transitionRelativeTarget(t, plan, fixture.current.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	service := userObservation{Exists: true, UID: os.Geteuid(), GID: os.Getegid()}
	prepareBackupFixtureFiles(t, plan, service)
	receiptDirectory := filepath.Join(publisher.anchor, "historical-restore-receipts")
	if err := os.Mkdir(receiptDirectory, privateDirectoryMode); err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(receiptDirectory, "restore.json")
	migrationDigest := sha256.Sum256([]byte("schema-1"))
	facts := BackupDatabaseFacts{InstallationID: testInstallationID, SchemaVersion: 1,
		MigrationDigest: hex.EncodeToString(migrationDigest[:]), CredentialGeneration: 1, ActiveKeyID: document.ActiveKeyID,
		Extensions: []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}
	backupConfig := backupLinuxConfig{publisher: publisher, lifecycle: recoveryLifecycleFake{events: &[]string{}, fail: make(map[string]error)},
		observeReadiness: func(context.Context, InitialPlan, string) error { return nil }, now: func() time.Time {
			return time.Date(2026, 8, 13, 9, 0, 0, 0, time.UTC)
		}, newID: func() (string, error) { return testBackupID, nil }, loadKeyring: identity.LoadCredentialKeyring,
		loadKeyReferences: identity.LoadCredentialKeyReferences, serviceIdentity: func() (userObservation, error) { return service, nil }}
	if _, err := backupInstalledWithConfig(context.Background(), receiptPath, &backupArchiverFake{facts: facts}, backupConfig); err != nil {
		t.Fatal(err)
	}

	// Advance to a different accepted signed release while retaining the backed
	// release tree. Historical restore must create a fresh candidate instead of
	// copying the backup's old AcceptedAt/OperationID metadata.
	prepared, err := preparePublishSignedRelease(context.Background(), plan, fixture.candidateBundle, publisher)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishSignedReleaseLocked(context.Background(), plan, transitionSecondOperation, publisher, prepared); err != nil {
		prepared.close()
		t.Fatal(err)
	}
	prepared.close()
	newer := &setup.ReleaseRecord{Revision: fixture.candidate.Revision, ManifestSHA256: mustPublishDigest(t, fixture.candidate),
		SchemaMin: fixture.candidate.SchemaMin, SchemaMax: fixture.candidate.SchemaMax,
		AcceptedAt: time.Date(2026, 8, 13, 10, 0, 0, 0, time.UTC), OperationID: transitionSecondOperation}
	writeTransitionFixtureState(t, plan, setup.ReleaseState{Version: setup.ReleaseStateVersion, Generation: 5, Current: newer, Previous: fixture.current})
	if err := os.Remove(document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(transitionRelativeTarget(t, plan, newer.Revision), document.CurrentReleaseLink); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(document.ManagedOriginalsRoot, "album", "photo.raw")
	if err := os.WriteFile(original, []byte("newer-live-original\n"), backupPayloadMode); err != nil {
		t.Fatal(err)
	}
	publisher.now = func() time.Time { return time.Date(2026, 8, 13, 10, 30, 0, 0, time.UTC) }

	restoreEvents := []string{}
	restoreFacts := RestoreDatabaseFacts{InstallationID: testInstallationID, SchemaVersion: 1,
		MigrationDigest: hex.EncodeToString(migrationDigest[:]), CredentialGeneration: 1, ActiveKeyID: document.ActiveKeyID,
		Extensions: []BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}
	failMedia := true
	restoreConfig := restoreLinuxConfig{
		inspection: backupInspectionConfig{publisher: publisher, loadKeyring: identity.LoadCredentialKeyring,
			loadReferences: identity.LoadCredentialKeyReferences, serviceIdentity: func() (userObservation, error) { return service, nil }},
		lifecycle: recoveryLifecycleFake{events: &restoreEvents, fail: make(map[string]error)},
		observeReadiness: func(_ context.Context, _ InitialPlan, revision string) error {
			restoreEvents = append(restoreEvents, "ready:"+revision)
			return nil
		},
		convergeMedia: func(context.Context, InitialPlan, string) error {
			restoreEvents = append(restoreEvents, "media")
			if failMedia {
				return ErrUnavailable
			}
			return nil
		},
		transition: newTransitionConfig(publisher),
		now:        func() time.Time { return time.Date(2026, 8, 13, 11, 0, 0, 0, time.UTC) },
		controller: backupDatabaseControllerFake{events: &restoreEvents, facts: restoreFacts},
	}
	bundlePath := filepath.Join(document.BackupRoot, "backup-"+testBackupID)
	failedResult, failedErr := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
	if !errors.Is(failedErr, ErrUnavailable) || failedResult.Database != RestoreStageNotApplicable ||
		!reflect.DeepEqual(restoreEvents, []string{"media"}) {
		t.Fatalf("historical media failure result=%#v events=%#v err=%v", failedResult, restoreEvents, failedErr)
	}
	failedState := readTransitionFixtureState(t, plan)
	if failedState.Candidate == nil || failedState.Candidate.Purpose != setup.CandidatePurposeRestore ||
		failedState.Candidate.Phase != setup.CandidatePhasePrepared || failedState.Current == nil || failedState.Current.Revision != newer.Revision {
		t.Fatalf("historical media failure state=%#v", failedState)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, newer.Revision))
	failMedia = false
	restoreEvents = nil
	result, err := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
	if err != nil || result != (RestoreResult{BackupID: testBackupID, Database: RestoreStageCompleted, Files: RestoreStageCompleted,
		Release: RestoreStageCompleted, Lifecycle: RestoreStageCompleted}) {
		t.Fatalf("historical restore result=%#v err=%v", result, err)
	}
	wantEvents := []string{"media", "prepare", "stop", "promote", "reload", "enable", "start", "ready:" + fixture.current.Revision}
	if !reflect.DeepEqual(restoreEvents, wantEvents) {
		t.Fatalf("historical restore events=%#v", restoreEvents)
	}
	state := readTransitionFixtureState(t, plan)
	if state.Candidate != nil || state.Current == nil || state.Previous == nil || state.Current.Revision != fixture.current.Revision ||
		state.Current.OperationID != testBackupID || state.Previous.Revision != newer.Revision ||
		state.Current.AcceptedAt != time.Date(2026, 8, 13, 11, 0, 0, 0, time.UTC) {
		t.Fatalf("historical accepted state=%#v", state)
	}
	assertTransitionLink(t, document.CurrentReleaseLink, transitionRelativeTarget(t, plan, fixture.current.Revision))
	restored, readErr := os.ReadFile(original)
	retained, retainedErr := os.ReadFile(filepath.Join(document.DataRoot,
		"managed-originals.retained-"+strings.ReplaceAll(testBackupID, "-", ""), "album", "photo.raw"))
	if readErr != nil || retainedErr != nil || string(restored) != "managed-original\n" || string(retained) != "newer-live-original\n" {
		t.Fatalf("historical restored=%q retained=%q errors=%v/%v", restored, retained, readErr, retainedErr)
	}

	restoreEvents = nil
	rerun, err := restoreInstalledWithConfig(context.Background(), bundlePath, receiptPath, restoreConfig)
	if err != nil || rerun.Release != RestoreStageCompleted || rerun.Lifecycle != RestoreStageCompleted ||
		!reflect.DeepEqual(restoreEvents, []string{"prepare", "stop", "promote", "reload", "enable", "start", "ready:" + fixture.current.Revision}) {
		t.Fatalf("historical rerun=%#v events=%#v err=%v", rerun, restoreEvents, err)
	}
	after := readTransitionFixtureState(t, plan)
	if after.Digest != state.Digest {
		t.Fatalf("historical rerun changed state: before=%#v after=%#v", state, after)
	}
}

func backupManifestTotalBytes(manifest BackupManifest) int64 {
	var result int64
	for _, entry := range manifest.Files {
		result += entry.Length
	}
	return result
}

func prepareBackupFixtureFiles(t *testing.T, plan InitialPlan, service userObservation) {
	t.Helper()
	document := plan.Authority.Installation
	if err := os.MkdirAll(filepath.Dir(document.ActiveKeyFile), configurationDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(document.ActiveKeyFile), configurationDirectoryMode); err != nil {
		t.Fatal(err)
	}
	if err := writeExistingKeyMaterial(document.ActiveKeyFile, bytes.Repeat([]byte{0x41}, keyMaterialBytes), service); err != nil {
		t.Fatal(err)
	}
	if err := writeExistingKeyMaterial(document.PreviousKeyManifestFile, []byte(emptyPreviousKeyManifest), service); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(document.DataRoot, dataRootMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(document.DataRoot, dataRootMode); err != nil {
		t.Fatal(err)
	}
	if err := makeOwnedDirectory(document.ManagedOriginalsRoot, dataChildMode, service.UID, service.GID); err != nil {
		t.Fatal(err)
	}
	if err := makeOwnedDirectory(filepath.Join(document.ManagedOriginalsRoot, ".staging"), dataChildMode, service.UID, service.GID); err != nil {
		t.Fatal(err)
	}
	if err := makeOwnedDirectory(filepath.Join(document.ManagedOriginalsRoot, "album"), dataChildMode, service.UID, service.GID); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(document.ManagedOriginalsRoot, "album", "photo.raw")
	if err := os.WriteFile(original, []byte("managed-original\n"), backupPayloadMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(original, service.UID, service.GID); err != nil {
		t.Fatal(err)
	}
	if err := makeOwnedDirectory(document.BackupRoot, backupDirectoryMode, os.Geteuid(), os.Getegid()); err != nil {
		t.Fatal(err)
	}
}

func assertBackupFixtureInventory(t *testing.T, root string, manifest BackupManifest) {
	t.Helper()
	classes := make(map[BackupFileClass]int)
	foundOriginal := false
	for _, entry := range manifest.Files {
		classes[entry.Class]++
		contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(entry.Path)))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Path, err)
		}
		digest := sha256.Sum256(contents)
		if int64(len(contents)) != entry.Length || hex.EncodeToString(digest[:]) != entry.SHA256 {
			t.Fatalf("inventory mismatch for %s", entry.Path)
		}
		if entry.Path == "managed-originals/album/photo.raw" && string(contents) == "managed-original\n" {
			foundOriginal = true
		}
		if filepath.Base(entry.RestorePath) == "derivatives" || filepath.Base(entry.Path) == "derivatives" {
			t.Fatalf("derivative included: %#v", entry)
		}
	}
	if !foundOriginal || classes[BackupFileDatabase] != 1 || classes[BackupFileSetupAuthority] != 1 || classes[BackupFileReleaseState] != 1 ||
		classes[BackupFileLocalRoots] != 1 || classes[BackupFileKeyManifest] != 1 || classes[BackupFileCredentialKey] != 1 || classes[BackupFileManagedOriginal] != 1 {
		t.Fatalf("backup inventory classes=%#v foundOriginal=%v", classes, foundOriginal)
	}
}
